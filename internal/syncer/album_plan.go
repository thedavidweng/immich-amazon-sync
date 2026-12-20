package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

)

func (e *Engine) desiredMembers(ctx context.Context, j *albumJob) ([]string, error) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT DISTINCT a.node_id FROM (
		SELECT account_id,scope,asset_id,generation FROM scope_assets
		UNION SELECT account_id,scope,asset_id,generation FROM signals) m JOIN assets a
		ON a.account_id=m.account_id AND a.id=m.asset_id WHERE m.account_id=? AND m.scope=? AND m.generation=?
		AND a.state IN ('confirmed','existing') AND a.error_code='' ORDER BY a.node_id`, e.opts.AccountID, j.scope, j.generation)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return ids, nil
}

func reconcileJSONSet(ids []string) (string, error) {
	if ids == nil {
		ids = []string{}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return "", errors.New("storage_unavailable")
	}
	return string(encoded), nil
}


// planMembers derives durable membership intent in one transaction. The
// removal guard is evaluated before any write, so an oversized removal can
// never partially apply. Owned rows are read once inside the transaction, the
// diff is computed exactly, and only changed rows are written, batched into
// set-based INSERT...SELECT and UPDATE...WHERE IN passes over json_each
// inputs: a steady album costs one read pass and no writes at any size.
func (e *Engine) planMembers(ctx context.Context, j *albumJob, desired []string, actual map[string]bool) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	// The owned rows cross the database boundary as one aggregated payload:
	// per-row Scan decoding dominates large albums otherwise.
	var payload string
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_group_array(json_array(node_id,state)),'[]')
		FROM memberships WHERE account_id=? AND scope=? AND owned=1`,
		e.opts.AccountID, j.scope).Scan(&payload)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	var pairs [][2]string
	if err = json.Unmarshal([]byte(payload), &pairs); err != nil {
		return errors.New("storage_unavailable")
	}
	existing := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		existing[pair[0]] = pair[1]
	}
	desiredSet := make(map[string]bool, len(desired))
	for _, id := range desired {
		desiredSet[id] = true
	}
	var removed []string
	planned := 0
	if j.complete {
		for id := range existing {
			if desiredSet[id] {
				continue
			}
			removed = append(removed, id)
			if actual[id] {
				planned++
			}
		}
		// Empty scans never remove members; small albums permit one removal,
		// larger ones at most 10% or 500.
		if planned > 0 && (j.baseline == 0 || len(desired) == 0 ||
			planned > min(500, max(1, j.baseline/10))) {
			return errors.New("membership_guard")
		}
	}
	if err = e.planWriteBatch(ctx, tx, j, desired, existing, desiredSet, actual, removed); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func (e *Engine) planWriteBatch(ctx context.Context, tx *sql.Tx, j *albumJob, desired []string,
	existing map[string]string, desiredSet, actual map[string]bool, removed []string) error {
	if len(removed) > 0 {
		removedJSON, err := reconcileJSONSet(removed)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE memberships
			SET state=CASE WHEN state='unconfirmed_remove' THEN state ELSE 'remove' END
			WHERE account_id=? AND scope=? AND node_id IN (SELECT value FROM json_each(?))`,
			e.opts.AccountID, j.scope, removedJSON); err != nil {
			return errors.New("storage_unavailable")
		}
	}
	type writeRow struct {
		id, state string
	}
	var writes []writeRow
	for _, id := range desired {
		state := "add"
		if actual[id] {
			state = "present"
		}
		current, ok := existing[id]
		if !ok {
			writes = append(writes, writeRow{id, state})
			continue
		}
		removal := current == "remove" || current == "unconfirmed_remove" || current == "absent"
		if removal && current != state {
			writes = append(writes, writeRow{id, state})
		}
	}
	if len(writes) == 0 {
		return nil
	}
	pairs := make([][2]string, len(writes))
	for i, w := range writes {
		pairs[i] = [2]string{w.id, w.state}
	}
	encoded, err := json.Marshal(pairs)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO memberships(account_id,scope,node_id,state)
		SELECT ?,?,json_extract(pair.value,'$[0]'),json_extract(pair.value,'$[1]') FROM json_each(?) pair WHERE 1=1
		ON CONFLICT(account_id,scope,node_id) DO UPDATE SET state=excluded.state`,
		e.opts.AccountID, j.scope, string(encoded)); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

