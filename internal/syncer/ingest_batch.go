package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

const ingestChunk = 500

const (
	ingestAssetsSelect = `SELECT id,metadata,md5,sha1,size,state,node_id,prior_state,error_code,attempts,next_at,stage_name,exclusion,favorite
		FROM assets WHERE account_id=? AND id IN (SELECT value FROM json_each(?))`
	ingestCompanionsSelect = `SELECT companion_id FROM live_pairs WHERE account_id=? AND companion_id IN (SELECT value FROM json_each(?))`
	ingestScopeSelect      = `SELECT asset_id,generation FROM scope_assets WHERE account_id=? AND scope=? AND asset_id IN (SELECT value FROM json_each(?))`
	ingestScopeUpsert      = `INSERT INTO scope_assets(account_id,scope,asset_id,generation)
		SELECT ?,?,value,? FROM json_each(?) WHERE true
		ON CONFLICT(account_id,scope,asset_id) DO UPDATE SET generation=excluded.generation
		WHERE scope_assets.generation!=excluded.generation`
	ingestSeenSelect = `SELECT asset_id FROM incremental_seen WHERE account_id=? AND asset_id IN (SELECT value FROM json_each(?))`
	ingestSeenInsert = `INSERT OR IGNORE INTO incremental_seen(account_id,asset_id)
		SELECT ?,value FROM json_each(?)`
	ingestSignalUpsert = `INSERT INTO signals(account_id,scope,asset_id,generation)
		SELECT ?,?,value,? FROM json_each(?) WHERE true
		ON CONFLICT(account_id,scope,asset_id) DO UPDATE SET generation=excluded.generation`
	ingestPriorityUpdate = `UPDATE assets SET priority=max(priority,?) WHERE account_id=?
		AND priority<? AND id IN (SELECT value FROM json_each(?))`
	ingestAssetsInsert = `INSERT INTO assets(account_id,id,metadata,state,exclusion,favorite)
		SELECT ?,json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),
			json_extract(value,'$[3]'),json_extract(value,'$[4]') FROM json_each(?)`
	ingestRulesUpdate = `UPDATE rules SET cursor=?,expected=?,complete=?,name=?,
		completed_at=CASE WHEN ? THEN ? ELSE completed_at END WHERE account_id=? AND scope=?`
)

type ingestAssetRecord struct {
	metadata  string
	md5       string
	sha1      string
	size      int64
	state     string
	nodeID    string
	prior     string
	code      string
	attempts  int
	nextAt    int64
	stage     string
	exclusion string
	favorite  int
}

func ingestChunks[T any](ids []T, n int, fn func([]T) error) error {
	for start := 0; start < len(ids); start += n {
		end := start + n
		if end > len(ids) {
			end = len(ids)
		}
		if err := fn(ids[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func ingestTxStmt(ctx context.Context, tx *sql.Tx, e *Engine, query string) (*sql.Stmt, error) {
	if cached, ok := e.store.prep.Load(query); ok {
		return tx.StmtContext(ctx, cached.(*sql.Stmt)), nil
	}
	return tx.PrepareContext(ctx, query)
}

func ingestQueryRows(ctx context.Context, tx *sql.Tx, e *Engine, query string, args ...any) (*sql.Rows, error) {
	stmt, err := ingestTxStmt(ctx, tx, e, query)
	if err != nil {
		return nil, err
	}
	return stmt.QueryContext(ctx, args...)
}

func ingestExec(ctx context.Context, tx *sql.Tx, e *Engine, query string, args ...any) error {
	stmt, err := ingestTxStmt(ctx, tx, e, query)
	if err != nil {
		return err
	}
	_, err = stmt.ExecContext(ctx, args...)
	return err
}

func (e *Engine) ingestPrewarm(ctx context.Context) error {
	queries := []string{ingestAssetsSelect, ingestCompanionsSelect, ingestScopeSelect, ingestScopeUpsert,
		ingestSeenSelect, ingestSeenInsert, ingestSignalUpsert, ingestPriorityUpdate, ingestAssetsInsert, ingestRulesUpdate}
	for _, query := range queries {
		if _, ok := e.store.prep.Load(query); ok {
			continue
		}
		stmt, err := e.store.db.PrepareContext(ctx, query)
		if err != nil {
			return err
		}
		if actual, loaded := e.store.prep.LoadOrStore(query, stmt); loaded {
			_ = stmt.Close()
			_ = actual
		}
	}
	return nil
}

func ingestIDJSON(ids []string) (string, error) {
	data, err := json.Marshal(ids)
	return string(data), err
}

func ingestIDs(assets []bridge.Asset) []string {
	ids := make([]string, len(assets))
	for i, a := range assets {
		ids[i] = a.ID
	}
	return ids
}

func (e *Engine) ingestLoadAssets(ctx context.Context, tx *sql.Tx, assets []bridge.Asset) (map[string]*ingestAssetRecord, error) {
	loaded := make(map[string]*ingestAssetRecord, len(assets))
	ids := ingestIDs(assets)
	err := ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		rows, err := ingestQueryRows(ctx, tx, e, ingestAssetsSelect, e.opts.AccountID, idJSON)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			r := &ingestAssetRecord{}
			if err := rows.Scan(&id, &r.metadata, &r.md5, &r.sha1, &r.size, &r.state, &r.nodeID,
				&r.prior, &r.code, &r.attempts, &r.nextAt, &r.stage, &r.exclusion, &r.favorite); err != nil {
				return err
			}
			loaded[id] = r
		}
		return rows.Err()
	})
	return loaded, err
}

func (e *Engine) ingestLoadCompanions(ctx context.Context, tx *sql.Tx, assets []bridge.Asset) (map[string]bool, error) {
	companions := make(map[string]bool, len(assets))
	if !e.pairsOn() {
		return companions, nil
	}
	ids := ingestIDs(assets)
	err := ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		rows, err := ingestQueryRows(ctx, tx, e, ingestCompanionsSelect, e.opts.AccountID, idJSON)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			companions[id] = true
		}
		return rows.Err()
	})
	return companions, err
}

func ingestValidate(assets []bridge.Asset) error {
	for _, a := range assets {
		if a.ID == "" || a.Name == "" || a.Size < -1 {
			return errors.New(bridge.Protocol)
		}
	}
	return nil
}

func ingestFavorite(a bridge.Asset) int {
	if a.Favorite == nil {
		return -1
	}
	if *a.Favorite {
		return 1
	}
	return 0
}

func (e *Engine) ingestDiscoverLoaded(ctx context.Context, tx *sql.Tx, a bridge.Asset, metadata string,
	old *ingestAssetRecord, companion bool) error {
	favorite := ingestFavorite(a)
	retire := e.opts.Deletions && a.ExcludedReason == "trashed"
	if old == nil {
		exclusion := e.exclusion(a, companion)
		target := "pending"
		if exclusion != "" {
			target = "skipped"
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO assets(account_id,id,metadata,state,exclusion,favorite) VALUES(?,?,?,?,?,?)",
			e.opts.AccountID, a.ID, metadata, target, exclusion, favorite); err != nil {
			return err
		}
		return e.discoverPair(ctx, tx, a, exclusion, retire)
	}
	if e.opts.Deletions {
		trashed := a.ExcludedReason == "trashed"
		switch {
		case trashed && old.nodeID != "" && (old.state == "confirmed" || old.state == "existing"):
			if _, err := tx.ExecContext(ctx, `UPDATE assets SET prior_state=?,state='delete_pending',error_code='',
				attempts=0,next_at=0 WHERE account_id=? AND id=?`, old.state, e.opts.AccountID, a.ID); err != nil {
				return err
			}
			old.prior, old.state = old.state, "delete_pending"
		case !trashed && old.state == "delete_pending":
			if _, err := tx.ExecContext(ctx, `UPDATE assets SET state=?,prior_state='',error_code='',
				attempts=0,next_at=0 WHERE account_id=? AND id=?`, old.prior, e.opts.AccountID, a.ID); err != nil {
				return err
			}
			old.state = old.prior
		}
	}
	metadataSame := metadata == old.metadata
	changed := old.md5 != "" && ((a.SHA1 != "" && old.sha1 != a.SHA1) ||
		(a.Size >= 0 && a.Size != old.size))
	if old.md5 != "" && a.SHA1 == "" && !metadataSame {
		var prior bridge.Asset
		if err := json.Unmarshal([]byte(old.metadata), &prior); err != nil {
			return err
		}
		changed = changed || !prior.FileModifiedAt.Equal(a.FileModifiedAt)
	}
	safeSkip := a.ExcludedReason != "" && old.state != "confirmed" && old.state != "existing" &&
		old.state != "running" && old.state != "unconfirmed" && old.state != "delete_pending" && old.state != "deleted"
	if changed && !safeSkip {
		_, err := tx.ExecContext(ctx, "UPDATE assets SET error_code='source_changed' WHERE account_id=? AND id=?",
			e.opts.AccountID, a.ID)
		return err
	}
	protected := old.state == "confirmed" || old.state == "existing" || old.state == "running" ||
		old.state == "unconfirmed" || old.state == "delete_pending" || old.state == "deleted"
	exclusion, target := "", old.state
	metadataChanged := false
	if !protected {
		exclusion = e.exclusion(a, companion)
		metadataChanged = !metadataSame && old.md5 == ""
		switch {
		case exclusion != "":
			if old.stage == "" {
				target = "skipped"
			}
		case old.state == "skipped" || metadataChanged:
			target = "pending"
		}
	}
	reset := old.code == "source_changed" || (!protected && (exclusion != "" || old.state == "skipped" || metadataChanged))
	code, attempts := old.code, old.attempts
	if reset {
		code, attempts = "", 0
	}
	nextAt := old.nextAt
	if reset {
		nextAt = 0
	}
	if !metadataSame || favorite != old.favorite || target != old.state || exclusion != old.exclusion ||
		code != old.code || attempts != old.attempts || nextAt != old.nextAt {
		if _, err := tx.ExecContext(ctx, `UPDATE assets SET metadata=?,favorite=?,state=?,exclusion=?,error_code=?,attempts=?,
			next_at=? WHERE account_id=? AND id=?`,
			metadata, favorite, target, exclusion, code, attempts, nextAt, e.opts.AccountID, a.ID); err != nil {
			return err
		}
	}
	return e.discoverPair(ctx, tx, a, exclusion, retire)
}

type ingestNewAsset struct {
	index     int
	exclusion string
}

func (e *Engine) ingestInsertAssets(ctx context.Context, tx *sql.Tx, rows [][]any) error {
	return ingestChunks(rows, ingestChunk, func(chunk [][]any) error {
		data, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		return ingestExec(ctx, tx, e, ingestAssetsInsert, e.opts.AccountID, string(data))
	})
}

func (e *Engine) ingestBatch(ctx context.Context, tx *sql.Tx, assets []bridge.Asset) error {
	if err := ingestValidate(assets); err != nil {
		return err
	}
	loaded, err := e.ingestLoadAssets(ctx, tx, assets)
	if err != nil {
		return err
	}
	companions, err := e.ingestLoadCompanions(ctx, tx, assets)
	if err != nil {
		return err
	}
	if e.pairsOn() {
		for _, a := range assets {
			if a.LivePhotoID != "" && e.exclusion(a, false) == "" {
				companions[a.LivePhotoID] = true
			}
		}
	}
	metadata := make([]string, len(assets))
	var rows [][]any
	var newAssets []ingestNewAsset
	for i, a := range assets {
		encoded, err := json.Marshal(a)
		if err != nil {
			return errors.New(bridge.Protocol)
		}
		metadata[i] = string(encoded)
		if loaded[a.ID] != nil {
			continue
		}
		exclusion := e.exclusion(a, companions[a.ID])
		target := "pending"
		if exclusion != "" {
			target = "skipped"
		}
		rows = append(rows, []any{a.ID, metadata[i], target, exclusion, ingestFavorite(a)})
		newAssets = append(newAssets, ingestNewAsset{index: i, exclusion: exclusion})
	}
	if err := e.ingestInsertAssets(ctx, tx, rows); err != nil {
		return err
	}
	for _, item := range newAssets {
		a := assets[item.index]
		retire := e.opts.Deletions && a.ExcludedReason == "trashed"
		if err := e.discoverPair(ctx, tx, a, item.exclusion, retire); err != nil {
			return err
		}
	}
	for i, a := range assets {
		old := loaded[a.ID]
		if old == nil {
			continue
		}
		if err := e.ingestDiscoverLoaded(ctx, tx, a, metadata[i], old, companions[a.ID]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) ingestScopeBatch(ctx context.Context, tx *sql.Tx, scope string, generation int,
	assets []bridge.Asset) (bool, error) {
	shifted := false
	ids := ingestIDs(assets)
	seenIDs := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seenIDs[id] {
			shifted = true
		}
		seenIDs[id] = true
	}
	existing := make(map[string]int, len(ids))
	if err := ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		rows, err := ingestQueryRows(ctx, tx, e, ingestScopeSelect, e.opts.AccountID, scope, idJSON)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var seenGeneration int
			if err := rows.Scan(&id, &seenGeneration); err != nil {
				rows.Close()
				return err
			}
			existing[id] = seenGeneration
			shifted = shifted || seenGeneration == generation
		}
		return errors.Join(rows.Err(), rows.Close())
	}); err != nil {
		return false, err
	}
	write := make([]string, 0, len(ids))
	for _, id := range ids {
		if existing[id] != generation {
			write = append(write, id)
		}
	}
	if err := ingestChunks(write, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		return ingestExec(ctx, tx, e, ingestScopeUpsert,
			e.opts.AccountID, scope, generation, idJSON)
	}); err != nil {
		return false, err
	}
	return shifted, nil
}

func (e *Engine) ingestPriorityBatch(ctx context.Context, tx *sql.Tx, assets []bridge.Asset, priority int) error {
	ids := ingestIDs(assets)
	return ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		return ingestExec(ctx, tx, e, ingestPriorityUpdate, priority, e.opts.AccountID, priority, idJSON)
	})
}

func (e *Engine) ingestLoadIncrementalSeen(ctx context.Context, tx *sql.Tx, assets []bridge.Asset) (map[string]bool, error) {
	seen := make(map[string]bool, len(assets))
	ids := ingestIDs(assets)
	err := ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		rows, err := ingestQueryRows(ctx, tx, e, ingestSeenSelect, e.opts.AccountID, idJSON)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			seen[id] = true
		}
		return errors.Join(rows.Err(), rows.Close())
	})
	return seen, err
}

func (e *Engine) ingestInsertIncrementalSeen(ctx context.Context, tx *sql.Tx, ids []string) error {
	return ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		return ingestExec(ctx, tx, e, ingestSeenInsert, e.opts.AccountID, idJSON)
	})
}

func (e *Engine) ingestSignalBatch(ctx context.Context, tx *sql.Tx, assets []bridge.Asset) error {
	var generation int
	err := tx.QueryRowContext(ctx, `SELECT generation FROM rules
		WHERE account_id=? AND scope='library' AND active=1`, e.opts.AccountID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ids := ingestIDs(assets)
	return ingestChunks(ids, ingestChunk, func(chunk []string) error {
		idJSON, err := ingestIDJSON(chunk)
		if err != nil {
			return err
		}
		return ingestExec(ctx, tx, e, ingestSignalUpsert,
			e.opts.AccountID, "library", generation, idJSON)
	})
}
