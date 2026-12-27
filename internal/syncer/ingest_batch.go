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
	ingestLoadedUpdate = `UPDATE assets SET metadata=json_extract(batch.value,'$[1]'),
		favorite=json_extract(batch.value,'$[2]'),state=json_extract(batch.value,'$[3]'),
		exclusion=json_extract(batch.value,'$[4]'),error_code=json_extract(batch.value,'$[5]'),
		attempts=json_extract(batch.value,'$[6]'),next_at=json_extract(batch.value,'$[7]'),
		prior_state=json_extract(batch.value,'$[8]')
		FROM json_each(?) batch
		WHERE assets.account_id=? AND assets.id=json_extract(batch.value,'$[0]')`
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
	stmt, err := e.store.prepare(ctx, query)
	if err != nil {
		return nil, err
	}
	return tx.StmtContext(ctx, stmt), nil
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
		ingestSeenSelect, ingestSeenInsert, ingestSignalUpsert, ingestPriorityUpdate, ingestAssetsInsert,
		ingestLoadedUpdate, ingestRulesUpdate}
	for _, query := range queries {
		if _, err := e.store.prepare(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type ingestIDSet struct {
	ids    []string
	chunks []string
}

func ingestIDJSON(ids []string) string {
	size := 2
	for _, id := range ids {
		size += len(id) + 3
	}
	payload := make([]byte, 1, size)
	payload[0] = '['
	for i, id := range ids {
		if i > 0 {
			payload = append(payload, ',')
		}
		payload = appendJSONString(payload, id)
	}
	return string(append(payload, ']'))
}

func newIngestIDSet(ids []string) ingestIDSet {
	set := ingestIDSet{ids: ids}
	for start := 0; start < len(ids); start += ingestChunk {
		end := min(start+ingestChunk, len(ids))
		set.chunks = append(set.chunks, ingestIDJSON(ids[start:end]))
	}
	return set
}

func (set ingestIDSet) each(fn func(string) error) error {
	for _, chunk := range set.chunks {
		if err := fn(chunk); err != nil {
			return err
		}
	}
	return nil
}

func ingestAssetIDs(assets []bridge.Asset) []string {
	ids := make([]string, len(assets))
	for i, a := range assets {
		ids[i] = a.ID
	}
	return ids
}

func (e *Engine) ingestLoadAssets(ctx context.Context, tx *sql.Tx, set ingestIDSet) (map[string]*ingestAssetRecord, error) {
	loaded := make(map[string]*ingestAssetRecord, len(set.ids))
	err := set.each(func(idJSON string) error {
		rows, err := ingestQueryRows(ctx, tx, e, ingestAssetsSelect, e.opts.AccountID, idJSON)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			r := &ingestAssetRecord{}
			if err := rows.Scan(&id, &r.metadata, &r.md5, &r.sha1, &r.size, &r.state, &r.nodeID,
				&r.prior, &r.code, &r.attempts, &r.nextAt, &r.stage, &r.exclusion, &r.favorite); err != nil {
				rows.Close()
				return err
			}
			loaded[id] = r
		}
		return errors.Join(rows.Err(), rows.Close())
	})
	return loaded, err
}

func (e *Engine) ingestLoadCompanions(ctx context.Context, tx *sql.Tx, set ingestIDSet) (map[string]bool, error) {
	if !e.pairsOn() {
		return nil, nil
	}
	companions := make(map[string]bool, len(set.ids))
	err := set.each(func(idJSON string) error {
		rows, err := ingestQueryRows(ctx, tx, e, ingestCompanionsSelect, e.opts.AccountID, idJSON)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			companions[id] = true
		}
		return errors.Join(rows.Err(), rows.Close())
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

type ingestAssetWrite struct {
	id        string
	metadata  string
	favorite  int
	state     string
	exclusion string
	code      string
	attempts  int
	nextAt    int64
	prior     string
}

type ingestLoadedPlan struct {
	write     ingestAssetWrite
	hasWrite  bool
	skipPair  bool
	exclusion string
	retire    bool
}

type ingestPairWork struct {
	index     int
	exclusion string
	retire    bool
}

func (e *Engine) ingestPlanLoaded(a bridge.Asset, metadata string, old *ingestAssetRecord, companion bool) (ingestLoadedPlan, error) {
	plan := ingestLoadedPlan{retire: e.opts.Deletions && a.ExcludedReason == "trashed"}
	favorite := ingestFavorite(a)
	state, prior := old.state, old.prior
	transitioned := false
	if e.opts.Deletions {
		trashed := a.ExcludedReason == "trashed"
		switch {
		case trashed && old.nodeID != "" && (state == "confirmed" || state == "existing"):
			prior, state = state, "delete_pending"
			transitioned = true
		case !trashed && state == "delete_pending":
			state, prior = prior, ""
			transitioned = true
		}
	}
	metadataSame := metadata == old.metadata
	changed := old.md5 != "" && ((a.SHA1 != "" && old.sha1 != a.SHA1) ||
		(a.Size >= 0 && a.Size != old.size))
	if old.md5 != "" && a.SHA1 == "" && !metadataSame {
		var priorAsset bridge.Asset
		if err := json.Unmarshal([]byte(old.metadata), &priorAsset); err != nil {
			return plan, err
		}
		changed = changed || !priorAsset.FileModifiedAt.Equal(a.FileModifiedAt)
	}
	writeMetadata, writeFavorite, writeState, writeExclusion := old.metadata, old.favorite, state, old.exclusion
	writeCode, writeAttempts, writeNextAt, writePrior := old.code, old.attempts, old.nextAt, prior
	if transitioned {
		writeCode, writeAttempts, writeNextAt = "", 0, 0
	}
	safeSkip := a.ExcludedReason != "" && state != "confirmed" && state != "existing" &&
		state != "running" && state != "unconfirmed" && state != "delete_pending" && state != "deleted"
	if changed && !safeSkip {
		writeCode = "source_changed"
		plan.write = ingestAssetWrite{id: a.ID, metadata: writeMetadata, favorite: writeFavorite,
			state: writeState, exclusion: writeExclusion, code: writeCode, attempts: writeAttempts,
			nextAt: writeNextAt, prior: writePrior}
		plan.hasWrite, plan.skipPair = true, true
		return plan, nil
	}
	protected := state == "confirmed" || state == "existing" || state == "running" ||
		state == "unconfirmed" || state == "delete_pending" || state == "deleted"
	exclusion, target := "", state
	metadataChanged := false
	if !protected {
		exclusion = e.exclusion(a, companion)
		metadataChanged = !metadataSame && old.md5 == ""
		switch {
		case exclusion != "":
			if old.stage == "" {
				target = "skipped"
			}
		case state == "skipped" || metadataChanged:
			target = "pending"
		}
	}
	reset := old.code == "source_changed" || (!protected && (exclusion != "" || state == "skipped" || metadataChanged))
	code, attempts := old.code, old.attempts
	if reset {
		code, attempts = "", 0
	}
	nextAt := old.nextAt
	if reset {
		nextAt = 0
	}
	generalWrite := !metadataSame || favorite != old.favorite || target != state || exclusion != old.exclusion ||
		code != old.code || attempts != old.attempts || nextAt != old.nextAt
	if generalWrite {
		writeMetadata, writeFavorite, writeState, writeExclusion = metadata, favorite, target, exclusion
		writeCode, writeAttempts, writeNextAt = code, attempts, nextAt
	}
	if transitioned || generalWrite {
		plan.write = ingestAssetWrite{id: a.ID, metadata: writeMetadata, favorite: writeFavorite,
			state: writeState, exclusion: writeExclusion, code: writeCode, attempts: writeAttempts,
			nextAt: writeNextAt, prior: writePrior}
		plan.hasWrite = true
	}
	plan.exclusion = exclusion
	return plan, nil
}

type ingestNewAsset struct {
	index     int
	id        string
	metadata  string
	target    string
	exclusion string
	favorite  int
}

func (e *Engine) ingestInsertAssets(ctx context.Context, tx *sql.Tx, rows []ingestNewAsset) error {
	return ingestChunks(rows, ingestChunk, func(chunk []ingestNewAsset) error {
		size := 2
		for _, row := range chunk {
			size += len(row.id) + len(row.metadata) + len(row.target) + len(row.exclusion) + 32
		}
		payload := make([]byte, 1, size)
		payload[0] = '['
		for i, row := range chunk {
			if i > 0 {
				payload = append(payload, ',')
			}
			payload = append(payload, '[')
			payload = appendJSONString(payload, row.id)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.metadata)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.target)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.exclusion)
			payload = append(payload, ',')
			payload = appendJSONInt(payload, int64(row.favorite))
			payload = append(payload, ']')
		}
		payload = append(payload, ']')
		return ingestExec(ctx, tx, e, ingestAssetsInsert, e.opts.AccountID, string(payload))
	})
}

func (e *Engine) ingestUpdateLoaded(ctx context.Context, tx *sql.Tx, rows []ingestAssetWrite) error {
	return ingestChunks(rows, ingestChunk, func(chunk []ingestAssetWrite) error {
		size := 2
		for _, row := range chunk {
			size += len(row.id) + len(row.metadata) + len(row.state) + len(row.exclusion) +
				len(row.code) + len(row.prior) + 48
		}
		payload := make([]byte, 1, size)
		payload[0] = '['
		for i, row := range chunk {
			if i > 0 {
				payload = append(payload, ',')
			}
			payload = append(payload, '[')
			payload = appendJSONString(payload, row.id)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.metadata)
			payload = append(payload, ',')
			payload = appendJSONInt(payload, int64(row.favorite))
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.state)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.exclusion)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.code)
			payload = append(payload, ',')
			payload = appendJSONInt(payload, int64(row.attempts))
			payload = append(payload, ',')
			payload = appendJSONInt(payload, row.nextAt)
			payload = append(payload, ',')
			payload = appendJSONString(payload, row.prior)
			payload = append(payload, ']')
		}
		payload = append(payload, ']')
		return ingestExec(ctx, tx, e, ingestLoadedUpdate, string(payload), e.opts.AccountID)
	})
}

func (e *Engine) ingestBatch(ctx context.Context, tx *sql.Tx, assets []bridge.Asset) error {
	return e.ingestBatchIDs(ctx, tx, assets, newIngestIDSet(ingestAssetIDs(assets)))
}

func (e *Engine) ingestBatchIDs(ctx context.Context, tx *sql.Tx, assets []bridge.Asset, set ingestIDSet) error {
	if err := ingestValidate(assets); err != nil {
		return err
	}
	loaded, err := e.ingestLoadAssets(ctx, tx, set)
	if err != nil {
		return err
	}
	companions, err := e.ingestLoadCompanions(ctx, tx, set)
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
		newAssets = append(newAssets, ingestNewAsset{index: i, id: a.ID, metadata: metadata[i],
			target: target, exclusion: exclusion, favorite: ingestFavorite(a)})
	}
	if err := e.ingestInsertAssets(ctx, tx, newAssets); err != nil {
		return err
	}
	for _, item := range newAssets {
		a := assets[item.index]
		retire := e.opts.Deletions && a.ExcludedReason == "trashed"
		if err := e.discoverPair(ctx, tx, a, item.exclusion, retire); err != nil {
			return err
		}
	}
	var updates []ingestAssetWrite
	var pairWork []ingestPairWork
	for i, a := range assets {
		old := loaded[a.ID]
		if old == nil {
			continue
		}
		plan, err := e.ingestPlanLoaded(a, metadata[i], old, companions[a.ID])
		if err != nil {
			return err
		}
		if plan.hasWrite {
			updates = append(updates, plan.write)
		}
		if e.pairsOn() && !plan.skipPair {
			pairWork = append(pairWork, ingestPairWork{index: i, exclusion: plan.exclusion, retire: plan.retire})
		}
	}
	if err := e.ingestUpdateLoaded(ctx, tx, updates); err != nil {
		return err
	}
	for _, item := range pairWork {
		if err := e.discoverPair(ctx, tx, assets[item.index], item.exclusion, item.retire); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) ingestScopeBatch(ctx context.Context, tx *sql.Tx, scope string, generation int,
	assets []bridge.Asset) (bool, error) {
	return e.ingestScopeBatchIDs(ctx, tx, scope, generation, newIngestIDSet(ingestAssetIDs(assets)))
}

func (e *Engine) ingestScopeBatchIDs(ctx context.Context, tx *sql.Tx, scope string, generation int,
	set ingestIDSet) (bool, error) {
	shifted := false
	seenIDs := make(map[string]bool, len(set.ids))
	for _, id := range set.ids {
		if seenIDs[id] {
			shifted = true
		}
		seenIDs[id] = true
	}
	existing := make(map[string]int, len(set.ids))
	if err := set.each(func(idJSON string) error {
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
	write := make([]string, 0, len(set.ids))
	for _, id := range set.ids {
		if existing[id] != generation {
			write = append(write, id)
		}
	}
	if err := newIngestIDSet(write).each(func(idJSON string) error {
		return ingestExec(ctx, tx, e, ingestScopeUpsert,
			e.opts.AccountID, scope, generation, idJSON)
	}); err != nil {
		return false, err
	}
	return shifted, nil
}

func (e *Engine) ingestPriorityBatchIDs(ctx context.Context, tx *sql.Tx, set ingestIDSet, priority int) error {
	return set.each(func(idJSON string) error {
		return ingestExec(ctx, tx, e, ingestPriorityUpdate, priority, e.opts.AccountID, priority, idJSON)
	})
}

func (e *Engine) ingestLoadIncrementalSeenIDs(ctx context.Context, tx *sql.Tx, set ingestIDSet) (map[string]bool, error) {
	seen := make(map[string]bool, len(set.ids))
	err := set.each(func(idJSON string) error {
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

func (e *Engine) ingestInsertIncrementalSeenIDs(ctx context.Context, tx *sql.Tx, set ingestIDSet) error {
	return set.each(func(idJSON string) error {
		return ingestExec(ctx, tx, e, ingestSeenInsert, e.opts.AccountID, idJSON)
	})
}

func (e *Engine) ingestSignalBatchIDs(ctx context.Context, tx *sql.Tx, set ingestIDSet) error {
	var generation int
	err := tx.QueryRowContext(ctx, `SELECT generation FROM rules
		WHERE account_id=? AND scope='library' AND active=1`, e.opts.AccountID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return set.each(func(idJSON string) error {
		return ingestExec(ctx, tx, e, ingestSignalUpsert,
			e.opts.AccountID, "library", generation, idJSON)
	})
}
