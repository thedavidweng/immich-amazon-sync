package syncer

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
)

// statusStmtCache reuses prepared statements per database handle. Status
// queries are large and run on every report, dashboard view and scrape, so
// parsing and planning them once per store instead of once per call removes
// the dominant fixed cost of a status read. Entries are never invalidated:
// a store is closed only when the process or test end of life makes its
// cached statements unreachable.
var statusStmtCache sync.Map

func statusStmt(db *sql.DB, query string) (*sql.Stmt, error) {
	queries, _ := statusStmtCache.LoadOrStore(db, &sync.Map{})
	byQuery := queries.(*sync.Map)
	if stmt, ok := byQuery.Load(query); ok {
		return stmt.(*sql.Stmt), nil
	}
	stmt, err := db.Prepare(query)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	cached, loaded := byQuery.LoadOrStore(query, stmt)
	if loaded {
		// A concurrent first read won the race; the loser must not leak.
		_ = stmt.Close()
	}
	return cached.(*sql.Stmt), nil
}

func statusQueryRow(ctx context.Context, db *sql.DB, query string, args []any, dest ...any) error {
	stmt, err := statusStmt(db, query)
	if err != nil {
		return err
	}
	if err := stmt.QueryRowContext(ctx, args...).Scan(dest...); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func statusQueryRows(ctx context.Context, db *sql.DB, query string, args ...any) (*sql.Rows, error) {
	stmt, err := statusStmt(db, query)
	if err != nil {
		return nil, err
	}
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return rows, nil
}

// statusCoreRow is the single-row invariant part of an account status: the
// account row itself plus the at-most-one-row usage, workflow and incremental
// tables, read as scalar subqueries in one round trip.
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

func statusQueryCore(ctx context.Context, db *sql.DB, account string) (statusCoreRow, error) {
	row := statusCoreRow{}
	var pause, accountCode, workflow, workflowCode, watermark sql.NullString
	var observed, calculated, categories, usageCode sql.NullString
	var hold, incremental sql.NullBool
	err := statusQueryRow(ctx, db, `SELECT
		(SELECT pause_reason FROM accounts WHERE id=?),
		(SELECT last_success FROM accounts WHERE id=?),
		(SELECT error_code FROM accounts WHERE id=?),
		(SELECT observed_at FROM usage WHERE account_id=?),
		(SELECT last_calculated FROM usage WHERE account_id=?),
		(SELECT categories FROM usage WHERE account_id=?),
		(SELECT error_code FROM usage WHERE account_id=?),
		(SELECT hold FROM usage WHERE account_id=?),
		(SELECT state FROM workflows WHERE account_id=?),
		(SELECT error_code FROM workflows WHERE account_id=?),
		(SELECT active FROM incremental WHERE account_id=?),
		(SELECT watermark FROM incremental WHERE account_id=?)`,
		[]any{account, account, account, account, account, account, account, account, account, account, account, account},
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

func statusQueryAssets(ctx context.Context, db *sql.DB, account string) ([]statusAssetRow, error) {
	rows, err := statusQueryRows(ctx, db, `SELECT state,error_code,'' AS exclusion,count(*) FROM assets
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

func statusQueryFavorites(ctx context.Context, db *sql.DB, account string, dest ...any) error {
	return statusQueryRow(ctx, db, `SELECT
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

// statusQueryCounts reads every independent scalar count in one round trip.
// Disabled optional features contribute no SQL at all, so their tables are
// never scanned for accounts that do not use them.
func statusQueryCounts(ctx context.Context, db *sql.DB, e *Engine) ([]int, error) {
	columns := []string{
		`(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0)`,
		`(SELECT count(*) FROM hints WHERE account_id=?)`,
		`(SELECT coalesce(sum(error_code!=''),0) FROM hints WHERE account_id=?)`,
	}
	args := []any{e.opts.AccountID, e.opts.AccountID, e.opts.AccountID}
	if e.pairsOn() {
		columns = append(columns,
			`(SELECT coalesce(sum(state='complete'),0) FROM live_pairs WHERE account_id=?)`,
			`(SELECT coalesce(sum(state='incomplete'),0) FROM live_pairs WHERE account_id=?)`)
		args = append(args, e.opts.AccountID, e.opts.AccountID)
	}
	if e.mirrorsAlbums() {
		columns = append(columns,
			`(SELECT coalesce(sum(a.target_id IS NULL OR a.target_id='' OR a.complete_generation!=r.generation OR a.applied_name!=r.name),0)
				FROM rules r LEFT JOIN albums a ON r.account_id=a.account_id AND r.scope=a.scope
				WHERE r.account_id=? AND r.active=1 AND r.album_id!='')`,
			`(SELECT coalesce(sum(a.state IN ('creating','unconfirmed')),0)
				FROM rules r LEFT JOIN albums a ON r.account_id=a.account_id AND r.scope=a.scope
				WHERE r.account_id=? AND r.active=1 AND r.album_id!='')`,
			`(SELECT coalesce(sum(a.error_code!=''),0)
				FROM rules r LEFT JOIN albums a ON r.account_id=a.account_id AND r.scope=a.scope
				WHERE r.account_id=? AND r.active=1 AND r.album_id!='')`,
			`(SELECT coalesce(sum(m.state NOT IN ('present','absent')),0)
				FROM memberships m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
				WHERE m.account_id=? AND r.active=1)`,
			`(SELECT coalesce(sum(m.state IN ('unconfirmed_add','unconfirmed_remove')),0)
				FROM memberships m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
				WHERE m.account_id=? AND r.active=1)`,
			`(SELECT coalesce(sum(m.error_code!=''),0)
				FROM memberships m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
				WHERE m.account_id=? AND r.active=1)`,
			`(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND album_id!='')`,
			`(SELECT count(*) FROM rules WHERE account_id=? AND album_id!='' AND discovered=0)`)
		args = append(args, e.opts.AccountID, e.opts.AccountID, e.opts.AccountID,
			e.opts.AccountID, e.opts.AccountID, e.opts.AccountID, e.opts.AccountID, e.opts.AccountID)
	}
	columns = append(columns, `(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND error_code='')`)
	args = append(args, e.opts.AccountID)
	query := "SELECT\n\t\t" + strings.Join(columns, ",\n\t\t")
	values := make([]int, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := statusQueryRow(ctx, db, query, args, dest...); err != nil {
		return nil, err
	}
	return values, nil
}

// statusErrorCodes reads the finite recorded error codes across every durable
// work table in one scan, matching the union of per-table rows exactly.
func statusQueryErrorCodes(ctx context.Context, db *sql.DB, e *Engine) ([]statusAssetRow, error) {
	rows, err := statusQueryRows(ctx, db, `SELECT error_code,'','',count(*) FROM (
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
func statusQueryDue(ctx context.Context, db *sql.DB, e *Engine, videoHold bool, nowMillis int64, eligible bool) (uploadDue, reconcileDue, otherDue int, err error) {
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
		err = statusQueryRow(ctx, db, query, args, &uploadDue, &reconcileDue, &otherDue)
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
	err = statusQueryRow(ctx, db, query, args, &uploadDue, &reconcileDue, &otherDue)
	return uploadDue, reconcileDue, otherDue, err
}

// statusQueryNextAttempt reads the earliest durable retry timestamp across
// every work table in one union scan.
func statusQueryNextAttempt(ctx context.Context, db *sql.DB, e *Engine, videoHold bool, nowMillis int64, eligible bool) (*int64, error) {
	var next *int64
	if !eligible {
		err := statusQueryRow(ctx, db, `SELECT min(next_at) FROM (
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
	err := statusQueryRow(ctx, db, `SELECT min(next_at) FROM (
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
