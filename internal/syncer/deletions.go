package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// Hard limits for one deletion pass. They cannot be disabled: an Immich
// database restored from an old backup must not be able to empty the target
// account. The fraction is measured against every asset this account has a
// durable node mapping for.
const (
	deletionMaxAbsolute = 500
	deletionMaxFraction = 0.10
)

type DeletionPlan struct {
	Pending int      `json:"pending"`
	Synced  int      `json:"synced"`
	Blocked bool     `json:"blocked"`
	Reason  string   `json:"reason,omitempty"`
	Assets  []string `json:"assets"`
}

// PlanDeletions is the read-only manifest of the next deletion pass. It never
// mutates remote state.
func (e *Engine) PlanDeletions(ctx context.Context) (DeletionPlan, error) {
	plan := DeletionPlan{}
	err := e.store.db.QueryRowContext(ctx, `SELECT
		coalesce(sum(state='delete_pending'),0),
		coalesce(sum(state IN ('confirmed','existing','deleted','delete_pending')),0)
		FROM assets WHERE account_id=?`, e.opts.AccountID).Scan(&plan.Pending, &plan.Synced)
	if err != nil {
		return plan, errors.New("storage_unavailable")
	}
	if plan.Pending == 0 {
		return plan, nil
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT id FROM assets
		WHERE account_id=? AND state='delete_pending' ORDER BY id`, e.opts.AccountID)
	if err != nil {
		return plan, errors.New("storage_unavailable")
	}
	var assets []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		assets = append(assets, id)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return plan, errors.New("storage_unavailable")
	}
	plan.Assets = assets
	if plan.Pending > deletionMaxAbsolute || float64(plan.Pending)/float64(plan.Synced) > deletionMaxFraction {
		plan.Blocked = true
		plan.Reason = "deletion_guard"
	}
	return plan, nil
}

type deletionItem struct {
	id       string
	metadata string
	md5      string
	size     int64
	nodeID   string
	attempts int
	prior    string
}

type deletionOutcome struct {
	item  deletionItem
	write bool
	err   error
}

// sweepDeletions moves verified source-trashed assets to the Amazon trash. The
// whole pass is refused when it exceeds the hard limits. Each row is trashed
// only after the remote node is re-read and matched against the durable
// content evidence; nothing is ever permanently deleted.
func (e *Engine) sweepDeletions(ctx context.Context) error {
	if !e.opts.Deletions {
		return nil
	}
	plan, err := e.PlanDeletions(ctx)
	if err != nil {
		return err
	}
	if plan.Pending == 0 {
		return nil
	}
	if plan.Blocked {
		// The guard is deterministic until the source changes; do not hot-loop
		// on it. Pending rows keep their state and are visible in the plan.
		_, dbErr := e.store.db.ExecContext(ctx, `UPDATE assets SET next_at=?
			WHERE account_id=? AND state='delete_pending' AND next_at<=?`,
			e.opts.Now().Add(15*time.Minute).UnixMilli(), e.opts.AccountID, e.opts.Now().UnixMilli())
		if dbErr != nil {
			return errors.New("storage_unavailable")
		}
		return errors.New("deletion_guard")
	}
	due, err := e.deletionContents(ctx)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	outcomes := reconcileParallelOutcomes(ctx, due, reconcileWorkers,
		func(ctx context.Context, item deletionItem) deletionOutcome {
			return e.reconcileDeletionRemote(ctx, item)
		})
	if err := e.writeDeletionOutcomes(context.WithoutCancel(ctx), outcomes); err != nil {
		return err
	}
	for _, out := range outcomes {
		if out.err != nil {
			return errors.New(errorCode(out.err))
		}
	}
	return nil
}

// withdrawDeletions cancels every pending intent when propagation is disabled.
// The durable mapping returns to the state it had before the source trash.
func (e *Engine) withdrawDeletions(ctx context.Context) error {
	_, err := e.store.db.ExecContext(ctx, `UPDATE assets SET state=prior_state,prior_state='',
		error_code='',attempts=0,next_at=0 WHERE account_id=? AND state='delete_pending'`,
		e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func (e *Engine) deletionContents(ctx context.Context) ([]deletionItem, error) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT id,metadata,md5,size,node_id,attempts,prior_state FROM assets
		WHERE account_id=? AND state='delete_pending' AND next_at<=? ORDER BY id`,
		e.opts.AccountID, e.opts.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	var due []deletionItem
	for rows.Next() {
		var item deletionItem
		if err = rows.Scan(&item.id, &item.metadata, &item.md5, &item.size, &item.nodeID,
			&item.attempts, &item.prior); err != nil {
			break
		}
		due = append(due, item)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return due, nil
}

func (e *Engine) reconcileDeletionRemote(ctx context.Context, item deletionItem) deletionOutcome {
	out := deletionOutcome{item: item}
	var asset bridge.Asset
	if err := json.Unmarshal([]byte(item.metadata), &asset); err != nil {
		out.err = errors.New("storage_unavailable")
		return out
	}
	out.write = true
	content := bridge.Content{
		Name: asset.Name, MIME: asset.MIME, Size: item.size, MD5: item.md5, TakenAt: asset.TakenAt,
		ParentID: e.opts.ParentID,
	}
	out.err = e.target.Trash(ctx, content, item.nodeID)
	return out
}

func (e *Engine) writeDeletionOutcomes(ctx context.Context, outcomes []deletionOutcome) error {
	now := e.opts.Now()
	payload := make([]byte, 1, len(outcomes)*96+2)
	payload[0] = '['
	count := 0
	for _, out := range outcomes {
		if !out.write {
			continue
		}
		state, prior, code := "deleted", "", ""
		attempts, next := 0, int64(0)
		if out.err != nil {
			state, prior, code = "delete_pending", out.item.prior, errorCode(out.err)
			attempts = out.item.attempts + 1
			next = now.Add(e.retryDelay(attempts, out.err)).UnixMilli()
		}
		if count > 0 {
			payload = append(payload, ',')
		}
		count++
		payload = append(payload, '[')
		payload = appendJSONString(payload, out.item.id)
		payload = append(payload, ',')
		payload = appendJSONString(payload, state)
		payload = append(payload, ',')
		payload = appendJSONString(payload, prior)
		payload = append(payload, ',')
		payload = appendJSONString(payload, code)
		payload = append(payload, ',')
		payload = appendJSONInt(payload, int64(attempts))
		payload = append(payload, ',')
		payload = appendJSONInt(payload, next)
		payload = append(payload, ']')
	}
	payload = append(payload, ']')
	if count == 0 {
		return nil
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE assets SET state=json_extract(batch.value,'$[1]'),
		prior_state=json_extract(batch.value,'$[2]'),error_code=json_extract(batch.value,'$[3]'),
		attempts=json_extract(batch.value,'$[4]'),next_at=json_extract(batch.value,'$[5]')
		FROM json_each(?) batch
		WHERE assets.account_id=? AND assets.id=json_extract(batch.value,'$[0]') AND assets.state='delete_pending'`,
		string(payload), e.opts.AccountID); err != nil {
		return errors.New("storage_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}
