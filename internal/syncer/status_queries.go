package syncer

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func statusStmt(ctx context.Context, store *Store, query string) (*sql.Stmt, error) {
	stmt, err := store.prepare(ctx, query)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return stmt, nil
}

func statusQueryRow(ctx context.Context, store *Store, query string, args []any, dest ...any) error {
	stmt, err := statusStmt(ctx, store, query)
	if err != nil {
		return err
	}
	if err := stmt.QueryRowContext(ctx, args...).Scan(dest...); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func statusQueryRows(ctx context.Context, store *Store, query string, args ...any) (*sql.Rows, error) {
	stmt, err := statusStmt(ctx, store, query)
	if err != nil {
		return nil, err
	}
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return rows, nil
}

// statusCoreRow is the single-row invariant part of an account status.
type statusCoreRow struct {
	PauseReason  string
	LastSuccess  sql.NullString
	AccountCode  string
	ObservedAt   string
	Calculated   string
	Categories   string
	UsageCode    string
	UsageHold    bool
	Workflow     string
	WorkflowCode string
	Incremental  bool
	Watermark    string
}

func statusQueryCore(ctx context.Context, store *Store, account string) (statusCoreRow, error) {
	row := statusCoreRow{}
	var pause, accountCode, workflow, workflowCode, watermark sql.NullString
	var observed, calculated, categories, usageCode sql.NullString
	var hold, incremental sql.NullBool
	err := statusQueryRow(ctx, store, `SELECT
		a.pause_reason,a.last_success,a.error_code,
		u.observed_at,u.last_calculated,u.categories,u.error_code,u.hold,
		w.state,w.error_code,
		i.active,i.watermark
		FROM (SELECT ? AS id) wanted
		LEFT JOIN accounts a ON a.id=wanted.id
		LEFT JOIN usage u ON u.account_id=wanted.id
		LEFT JOIN workflows w ON w.account_id=wanted.id
		LEFT JOIN incremental i ON i.account_id=wanted.id`,
		[]any{account},
		&pause, &row.LastSuccess, &accountCode, &observed, &calculated, &categories, &usageCode,
		&hold, &workflow, &workflowCode, &incremental, &watermark)
	if err != nil {
		return row, err
	}
	row.PauseReason = pause.String
	row.AccountCode = accountCode.String
	row.ObservedAt = observed.String
	row.Calculated = calculated.String
	row.Categories = categories.String
	row.UsageCode = usageCode.String
	row.UsageHold = hold.Valid && hold.Bool
	row.Workflow = workflow.String
	row.WorkflowCode = workflowCode.String
	row.Incremental = incremental.Valid && incremental.Bool
	row.Watermark = watermark.String
	return row, nil
}

// statusQueryAssets reads the durable per-asset counts in one grouped scan.
// The state and error-code half scans the covering (account,state,error)
// index in order; the exclusion half scans the covering (account,state,
// exclusion) index restricted to skipped rows, where exclusion order is
// already grouped. One statement, no row lookups and no temporary b-tree.
type statusAssetRow struct {
	State     string
	Code      string
	Exclusion string
	Count     int
}

func statusQueryAssets(ctx context.Context, store *Store, account string) ([]statusAssetRow, error) {
	rows, err := statusQueryRows(ctx, store, `SELECT state,error_code,'' AS exclusion,count(*) FROM assets
		WHERE account_id=? GROUP BY state,error_code
		UNION ALL
		SELECT 'skipped','',exclusion,count(*) FROM assets
		WHERE account_id=? AND state='skipped' AND exclusion!='' GROUP BY exclusion`, account, account)
	if err != nil {
		return nil, err
	}
	var out []statusAssetRow
	for rows.Next() {
		var row statusAssetRow
		if err = rows.Scan(&row.State, &row.Code, &row.Exclusion, &row.Count); err != nil {
			break
		}
		out = append(out, row)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return out, nil
}

func statusQueryFavorites(ctx context.Context, store *Store, account string, dest ...any) error {
	return statusQueryRow(ctx, store, `SELECT
		coalesce(sum(desired=1),0),
		coalesce(sum(observed=1),0),
		coalesce(sum(state='pending' AND `+favoriteEligibleSQL+`),0),
		coalesce(sum(state='applied'),0),
		coalesce(sum(state='preserved'),0),
		coalesce(sum(state='failed' AND `+favoriteEligibleSQL+`),0),
		coalesce(sum(state='uncertain' AND `+favoriteEligibleSQL+`),0),
		coalesce(sum(state='unknown'),0),
		coalesce(sum(state='conflict'),0)
		FROM favorites WHERE account_id=?`, []any{account}, dest...)
}

// statusQueryCounts reads independent counts in one round trip. Disabled
// optional features contribute no SQL at all.
func statusQueryCounts(ctx context.Context, store *Store, e *Engine) ([]int, error) {
	account := e.opts.AccountID
	ruleColumns := []string{
		`coalesce(sum(r.active=1 AND r.complete=0),0) AS scanning`,
		`coalesce(sum(r.active=1 AND r.error_code=''),0) AS eligible_rules`,
	}
	joinAlbums := ""
	if e.mirrorsAlbums() {
		joinAlbums = ` LEFT JOIN albums a ON r.account_id=a.account_id AND r.scope=a.scope`
		ruleColumns = append(ruleColumns,
			`coalesce(sum(r.active=1 AND r.album_id!='' AND (a.target_id IS NULL OR a.target_id='' OR
				a.complete_generation!=r.generation OR a.applied_name!=r.name)),0) AS albums_pending`,
			`coalesce(sum(r.active=1 AND r.album_id!='' AND a.state IN ('creating','unconfirmed')),0) AS albums_unconfirmed`,
			`coalesce(sum(r.active=1 AND r.album_id!='' AND a.error_code!=''),0) AS albums_failed`,
			`coalesce(sum(r.active=1 AND r.album_id!=''),0) AS albums_active`,
			`coalesce(sum(r.album_id!='' AND r.discovered=0),0) AS albums_inaccessible`)
	}
	ctes := []string{
		`rule_counts AS (SELECT ` + strings.Join(ruleColumns, ",") + ` FROM rules r` + joinAlbums + ` WHERE r.account_id=?)`,
		`hint_counts AS (SELECT count(*) AS events_pending,coalesce(sum(error_code!=''),0) AS events_failed
			FROM hints WHERE account_id=?)`,
	}
	args := []any{account, account}
	columns := []string{"rule_counts.scanning", "hint_counts.events_pending", "hint_counts.events_failed"}
	tables := []string{"rule_counts", "hint_counts"}
	if e.pairsOn() {
		ctes = append(ctes, `pair_counts AS (SELECT coalesce(sum(state='complete'),0) AS pairs_complete,
			coalesce(sum(state='incomplete'),0) AS pairs_incomplete FROM live_pairs WHERE account_id=?)`)
		args = append(args, account)
		columns = append(columns, "pair_counts.pairs_complete", "pair_counts.pairs_incomplete")
		tables = append(tables, "pair_counts")
	}
	if e.mirrorsAlbums() {
		ctes = append(ctes, `member_counts AS (SELECT
			coalesce(sum(m.state NOT IN ('present','absent')),0) AS assoc_pending,
			coalesce(sum(m.state IN ('unconfirmed_add','unconfirmed_remove')),0) AS assoc_unconfirmed,
			coalesce(sum(m.error_code!=''),0) AS assoc_failed
			FROM memberships m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
			WHERE m.account_id=? AND r.active=1)`)
		args = append(args, account)
		columns = append(columns,
			"rule_counts.albums_pending", "rule_counts.albums_unconfirmed", "rule_counts.albums_failed",
			"member_counts.assoc_pending", "member_counts.assoc_unconfirmed", "member_counts.assoc_failed",
			"rule_counts.albums_active", "rule_counts.albums_inaccessible")
		tables = append(tables, "member_counts")
	}
	columns = append(columns, "rule_counts.eligible_rules")
	query := `WITH ` + strings.Join(ctes, ",") + `
		SELECT ` + strings.Join(columns, ",") + `
		FROM ` + strings.Join(tables, " CROSS JOIN ")
	values := make([]int, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := statusQueryRow(ctx, store, query, args, dest...); err != nil {
		return nil, err
	}
	return values, nil
}

// statusErrorCodes reads the finite recorded error codes across every durable
// work table in one scan, matching the union of per-table rows exactly.
func statusQueryErrorCodes(ctx context.Context, store *Store, e *Engine) ([]statusAssetRow, error) {
	rows, err := statusQueryRows(ctx, store, `SELECT error_code,'','',count(*) FROM (
		SELECT error_code FROM rules WHERE account_id=? AND active=1
		UNION ALL SELECT error_code FROM hints WHERE account_id=?
		UNION ALL SELECT error_code FROM incremental WHERE account_id=? AND ?
		UNION ALL SELECT a.error_code FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
			WHERE a.account_id=? AND r.active=1 AND ?
		UNION ALL SELECT m.error_code FROM memberships m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
			WHERE m.account_id=? AND r.active=1 AND ?
		UNION ALL SELECT error_code FROM rules WHERE account_id=? AND album_id!='' AND discovered=0
		UNION ALL SELECT error_code FROM favorites WHERE account_id=?) WHERE error_code!='' GROUP BY error_code`,
		e.opts.AccountID, e.opts.AccountID, e.opts.AccountID, e.opts.Library,
		e.opts.AccountID, e.mirrorsAlbums(), e.opts.AccountID, e.mirrorsAlbums(), e.opts.AccountID,
		e.opts.AccountID)
	if err != nil {
		return nil, err
	}
	var out []statusAssetRow
	for rows.Next() {
		var row statusAssetRow
		if err = rows.Scan(&row.State, &row.Code, &row.Exclusion, &row.Count); err != nil {
			break
		}
		row.Code, row.State = row.State, ""
		out = append(out, row)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return out, nil
}

// statusQueryDue counts runnable and deferred work in one round trip. The
// asset half scans only rows whose state can contribute to either sum, which
// is exact parity: every other state adds zero to both. Upload eligibility
// probes run only for those rows instead of for the whole ledger.
func statusQueryDue(ctx context.Context, store *Store, e *Engine, videoHold bool, nowMillis int64, eligible bool) (uploadDue, reconcileDue, otherDue int, err error) {
	if !eligible {
		// With no active error-free rule the scope predicate is false for
		// every asset, so both upload sums are exactly zero and only the
		// independent scalar counts need reading.
		query := `SELECT 0,0,
		(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0 AND (error_code='' OR (` + e.attemptLimit("") + ` AND next_at<=?)))+
		(SELECT count(*) FROM hints WHERE account_id=? AND ` + e.attemptLimit("") + ` AND next_at<=?)+
		(SELECT count(*) FROM incremental WHERE account_id=? AND active=1 AND error_code='')+
		(SELECT count(*) FROM assets WHERE account_id=? AND state='delete_pending' AND next_at<=?)+
		(SELECT count(*) FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
		 WHERE a.account_id=? AND ? AND r.active=1 AND r.complete=1 AND a.state NOT IN ('creating','unconfirmed')
		 AND a.error_code!='' AND ` + e.attemptLimit("a.") + ` AND a.next_at<=?)+
		(SELECT count(*) FROM favorites WHERE account_id=? AND ? AND state IN ('pending','failed','uncertain')
		 AND ` + e.attemptLimit("") + ` AND next_at<=? AND ` + favoriteEligibleSQL + `)`
		args := []any{e.opts.AccountID, nowMillis, e.opts.AccountID, nowMillis, e.opts.AccountID,
			e.opts.AccountID, nowMillis,
			e.opts.AccountID, e.mirrorsAlbums(), nowMillis,
			e.opts.AccountID, e.favoritesOn(), nowMillis}
		err = statusQueryRow(ctx, store, query, args, &uploadDue, &reconcileDue, &otherDue)
		return uploadDue, reconcileDue, otherDue, err
	}
	query := `SELECT
		coalesce(sum(state IN ('pending','staged','failed')
			AND ` + videoHoldSQL + `),0),
		coalesce(sum(state='unconfirmed'),0),
		(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0 AND (error_code='' OR (` + e.attemptLimit("") + ` AND next_at<=?)))+
		(SELECT count(*) FROM hints WHERE account_id=? AND ` + e.attemptLimit("") + ` AND next_at<=?)+
		(SELECT count(*) FROM incremental WHERE account_id=? AND active=1 AND error_code='')+
		(SELECT count(*) FROM assets WHERE account_id=? AND state='delete_pending' AND next_at<=?)+
		(SELECT count(*) FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
		 WHERE a.account_id=? AND ? AND r.active=1 AND r.complete=1 AND a.state NOT IN ('creating','unconfirmed')
		 AND a.error_code!='' AND ` + e.attemptLimit("a.") + ` AND a.next_at<=?)+
		(SELECT count(*) FROM favorites WHERE account_id=? AND ? AND state IN ('pending','failed','uncertain')
		 AND ` + e.attemptLimit("") + ` AND next_at<=? AND ` + favoriteEligibleSQL + `)
		FROM assets a WHERE account_id=? AND state IN ('pending','staged','failed','unconfirmed')
		AND ` + e.attemptLimit("") + ` AND next_at<=?
		AND error_code!='source_changed' AND ` + e.eligibleSQL()
	args := []any{videoHold, e.opts.AccountID, nowMillis, e.opts.AccountID, nowMillis, e.opts.AccountID,
		e.opts.AccountID, nowMillis,
		e.opts.AccountID, e.mirrorsAlbums(), nowMillis,
		e.opts.AccountID, e.favoritesOn(), nowMillis,
		e.opts.AccountID, nowMillis}
	err = statusQueryRow(ctx, store, query, args, &uploadDue, &reconcileDue, &otherDue)
	return uploadDue, reconcileDue, otherDue, err
}

// statusQueryNextAttempt reads the earliest durable retry timestamp across
// every work table in one union scan.
func statusQueryNextAttempt(ctx context.Context, store *Store, e *Engine, videoHold bool, nowMillis int64, eligible bool) (*int64, error) {
	var next *int64
	if !eligible {
		err := statusQueryRow(ctx, store, `SELECT min(next_at) FROM (
		SELECT next_at FROM hints WHERE account_id=? AND `+e.attemptLimit("")+`
		UNION ALL SELECT next_at FROM assets WHERE account_id=? AND state='delete_pending'
		UNION ALL SELECT next_at FROM rules WHERE account_id=? AND active=1 AND complete=0 AND `+e.attemptLimit("")+`
		UNION ALL SELECT a.next_at FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
			WHERE a.account_id=? AND ? AND r.active=1 AND `+e.attemptLimit("a.")+` AND a.error_code!=''
			AND a.state NOT IN ('creating','unconfirmed')
		UNION ALL SELECT next_at FROM favorites WHERE account_id=? AND ? AND state IN ('pending','failed','uncertain')
			AND `+e.attemptLimit("")+` AND `+favoriteEligibleSQL+`) WHERE next_at>?`,
			[]any{e.opts.AccountID, e.opts.AccountID, e.opts.AccountID,
				e.opts.AccountID, e.mirrorsAlbums(), e.opts.AccountID, e.favoritesOn(), nowMillis}, &next)
		if err != nil {
			return nil, err
		}
		return next, nil
	}
	err := statusQueryRow(ctx, store, `SELECT min(next_at) FROM (
		SELECT next_at FROM assets a WHERE account_id=? AND state IN ('failed','unconfirmed')
			AND `+e.attemptLimit("")+` AND error_code!='source_changed'
			AND (state='unconfirmed' OR `+videoHoldSQL+`) AND `+e.eligibleSQL()+`
		UNION ALL SELECT next_at FROM hints WHERE account_id=? AND `+e.attemptLimit("")+`
		UNION ALL SELECT next_at FROM assets WHERE account_id=? AND state='delete_pending'
		UNION ALL SELECT next_at FROM rules WHERE account_id=? AND active=1 AND complete=0 AND `+e.attemptLimit("")+`
		UNION ALL SELECT a.next_at FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
			WHERE a.account_id=? AND ? AND r.active=1 AND `+e.attemptLimit("a.")+` AND a.error_code!=''
			AND a.state NOT IN ('creating','unconfirmed')
		UNION ALL SELECT next_at FROM favorites WHERE account_id=? AND ? AND state IN ('pending','failed','uncertain')
			AND `+e.attemptLimit("")+` AND `+favoriteEligibleSQL+`) WHERE next_at>?`,
		[]any{e.opts.AccountID, videoHold, e.opts.AccountID, e.opts.AccountID, e.opts.AccountID,
			e.opts.AccountID, e.mirrorsAlbums(), e.opts.AccountID, e.favoritesOn(), nowMillis}, &next)
	if err != nil {
		return nil, err
	}
	return next, nil
}
