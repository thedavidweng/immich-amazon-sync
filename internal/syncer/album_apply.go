package syncer

import (
	"context"
	"database/sql"
	"errors"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type reconcileMemberRow struct {
	id, state, errorCode string
	owned                bool
}

// applyMembers reconciles durable membership intent with the remote album in
// three strict phases: every per-row intent is persisted before any mutation
// runs, independent mutations then run with bounded parallelism, and the
// whole batch settles against a handful of shared album listings. Per-row
// errors are attributed to their own member and never lose their finite code.
func (e *Engine) applyMembers(ctx context.Context, j *albumJob, actual map[string]bool) error {
	rows, err := e.store.db.QueryContext(ctx, `SELECT node_id,state,owned,error_code FROM memberships
		WHERE account_id=? AND scope=? ORDER BY node_id`, e.opts.AccountID, j.scope)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	var members []reconcileMemberRow
	for rows.Next() {
		var m reconcileMemberRow
		if err = rows.Scan(&m.id, &m.state, &m.owned, &m.errorCode); err != nil {
			break
		}
		members = append(members, m)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return errors.New("storage_unavailable")
	}
	removes := make([]bool, len(members))
	mutate := make([]int, 0, len(members))
	for i, m := range members {
		remove := m.state == "remove" || m.state == "unconfirmed_remove" || m.state == "absent"
		removes[i] = remove
		if remove && (!j.complete || !m.owned) {
			continue
		}
		if actual[m.id] == remove {
			mutate = append(mutate, i)
		}
	}
	if len(mutate) > 0 {
		// Intent is durable before the first mutation dispatch: a crash or a
		// lost response always restarts from an explicit unconfirmed state.
		tx, err := e.store.db.BeginTx(ctx, nil)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		for _, i := range mutate {
			intent := "unconfirmed_add"
			if removes[i] {
				intent = "unconfirmed_remove"
			}
			if _, err = tx.ExecContext(ctx, `UPDATE memberships SET state=?,owned=1
				WHERE account_id=? AND scope=? AND node_id=?`,
				intent, e.opts.AccountID, j.scope, members[i].id); err != nil {
				_ = tx.Rollback()
				return errors.New("storage_unavailable")
			}
		}
		if err = tx.Commit(); err != nil {
			return errors.New("storage_unavailable")
		}
	}
	type mutation struct {
		pos    int
		index  int
		id     string
		remove bool
	}
	mutations := make([]mutation, len(mutate))
	for k, i := range mutate {
		mutations[k] = mutation{pos: k, index: i, id: members[i].id, remove: removes[i]}
	}
	// dispatched records whether the remote call was ever reached. A mutation
	// cancellation stranded before dispatch left no remote trace, so its
	// intent and ownership claim are reverted instead of settling.
	dispatched := make([]bool, len(mutations))
	mutationErrs := reconcileParallel(ctx, mutations, reconcileWorkers,
		func(ctx context.Context, m mutation) error {
			dispatched[m.pos] = true
			if m.remove {
				return e.target.RemoveMembers(ctx, j.target, []string{m.id})
			}
			return e.target.AddMembers(ctx, j.target, []string{m.id})
		})
	// Even a failed mutation may have committed remotely, so every dispatched
	// mutation is settled against the shared batch poll regardless of its
	// mutation outcome. Mutations never dispatched left no remote trace and
	// are reverted rather than polled.
	settleItems := make([]reconcileSettleItem, 0, len(mutations))
	settlePos := make([]int, 0, len(mutations))
	for k, m := range mutations {
		if !dispatched[k] {
			continue
		}
		settlePos = append(settlePos, k)
		settleItems = append(settleItems, reconcileSettleItem{id: m.id, want: !m.remove})
	}
	polledErrs := e.reconcileSettleMembers(ctx, j.target, settleItems)
	settleErrs := make([]error, len(mutations))
	for s, k := range settlePos {
		settleErrs[k] = polledErrs[s]
	}
	var firstErr error
	failed := make([]bool, len(members))
	errCtx := context.WithoutCancel(ctx)
	var errorTx *sql.Tx
	rollbackErrors := func() {
		if errorTx != nil {
			_ = errorTx.Rollback()
			errorTx = nil
		}
	}
	errorExec := func(query string, args ...any) error {
		if errorTx == nil {
			var err error
			errorTx, err = e.store.db.BeginTx(errCtx, nil)
			if err != nil {
				return err
			}
		}
		_, err := errorTx.ExecContext(errCtx, query, args...)
		return err
	}
	commitErrors := func() error {
		if errorTx == nil {
			return nil
		}
		return errorTx.Commit()
	}
	for k, m := range mutations {
		mutationErr, settleErr := mutationErrs[k], settleErrs[k]
		if !dispatched[k] {
			// The remote call was never reached, so the unconfirmed intent
			// and its ownership claim are lies: restore the exact prior row
			// and let the next pass retry from honest state.
			orig := members[m.index]
			if dbErr := errorExec(`UPDATE memberships SET state=?,owned=?
				WHERE account_id=? AND scope=? AND node_id=?`,
				orig.state, orig.owned, e.opts.AccountID, j.scope, m.id); dbErr != nil {
				rollbackErrors()
				return errors.New("storage_unavailable")
			}
			failed[m.index] = true
			continue
		}
		if mutationErr != nil {
			code := errorCode(mutationErr)
			if dbErr := errorExec(`UPDATE memberships SET error_code=?
				WHERE account_id=? AND scope=? AND node_id=?`, code, e.opts.AccountID, j.scope, m.id); dbErr != nil {
				rollbackErrors()
				return errors.New("storage_unavailable")
			}
			if code == bridge.Authentication || code == bridge.Permission {
				failed[m.index] = true
				if firstErr == nil {
					firstErr = mutationErr
				}
				continue
			}
		}
		if settleErr != nil {
			failed[m.index] = true
			if mutationErr != nil {
				if firstErr == nil {
					firstErr = mutationErr
				}
				continue
			}
			if dbErr := errorExec(`UPDATE memberships SET error_code=?
				WHERE account_id=? AND scope=? AND node_id=?`, errorCode(settleErr), e.opts.AccountID, j.scope, m.id); dbErr != nil {
				rollbackErrors()
				return errors.New("storage_unavailable")
			}
			if firstErr == nil {
				firstErr = settleErr
			}
		}
	}
	if err = commitErrors(); err != nil {
		return errors.New("storage_unavailable")
	}
	// Final settlement is one transaction for the whole batch: every row
	// either settles to its proven state or keeps its recorded error. The
	// write is bookkeeping, not remote work, so it outlives cancellation;
	// otherwise a canceled context would fail it and mask the batch's real
	// error, including the authentication failures that pause the account.
	var settleTx *sql.Tx
	for i, m := range members {
		remove := removes[i]
		if remove && (!j.complete || !m.owned) {
			continue
		}
		if failed[i] {
			continue
		}
		state := "present"
		if remove {
			state = "absent"
		}
		if actual[m.id] != remove && m.state == state && m.errorCode == "" {
			continue
		}
		if settleTx == nil {
			var err error
			settleTx, err = e.store.db.BeginTx(errCtx, nil)
			if err != nil {
				return errors.New("storage_unavailable")
			}
		}
		if _, err = settleTx.ExecContext(errCtx, `UPDATE memberships SET state=?,error_code=''
			WHERE account_id=? AND scope=? AND node_id=?`, state, e.opts.AccountID, j.scope, m.id); err != nil {
			_ = settleTx.Rollback()
			return errors.New("storage_unavailable")
		}
	}
	if settleTx != nil {
		if err = settleTx.Commit(); err != nil {
			return errors.New("storage_unavailable")
		}
	}
	return firstErr
}
