package syncer

import (
	"context"
	"errors"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type reconcileMemberRow struct {
	id, state, errorCode string
	owned                bool
}

func appendJSONPatchString(payload []byte, value string, set bool) []byte {
	if !set {
		return appendJSONString(payload, "")
	}
	return appendJSONString(payload, value)
}

func appendJSONPatchInt(payload []byte, value int, set bool) []byte {
	if !set {
		return appendJSONInt(payload, -1)
	}
	return appendJSONInt(payload, int64(value))
}

func membershipPatchPayload(patches []memberPatch) string {
	payload := make([]byte, 1, len(patches)*72+2)
	payload[0] = '['
	for i, patch := range patches {
		if i > 0 {
			payload = append(payload, ',')
		}
		payload = append(payload, '[')
		payload = appendJSONString(payload, patch.id)
		payload = append(payload, ',')
		payload = appendJSONPatchString(payload, patch.state, patch.setState)
		payload = append(payload, ',')
		payload = appendJSONPatchInt(payload, patch.owned, patch.setOwned)
		payload = append(payload, ',')
		payload = appendJSONPatchString(payload, patch.errorCode, patch.setError)
		payload = append(payload, ']')
	}
	payload = append(payload, ']')
	return string(payload)
}

func memberBatchErrorShared(err error) bool {
	switch errorCode(err) {
	case bridge.Authentication, bridge.Permission, bridge.RateLimit, bridge.Quota,
		bridge.Unavailable, bridge.Protocol, bridge.Unsupported, "canceled":
		return true
	}
	return false
}

type memberPatch struct {
	id                           string
	state                        string
	owned                        int
	errorCode                    string
	setState, setOwned, setError bool
}

func (e *Engine) writeMemberPatches(ctx context.Context, scope string, patches []memberPatch) error {
	if len(patches) == 0 {
		return nil
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO memberships(account_id,scope,node_id,state,owned,error_code)
		SELECT ?,?,json_extract(batch.value,'$[0]'),json_extract(batch.value,'$[1]'),
			json_extract(batch.value,'$[2]'),json_extract(batch.value,'$[3]')
		FROM json_each(?) AS batch WHERE 1=1
		ON CONFLICT(account_id,scope,node_id) DO UPDATE SET
			state=CASE WHEN excluded.state='' THEN memberships.state ELSE excluded.state END,
			owned=CASE WHEN excluded.owned=-1 THEN memberships.owned ELSE excluded.owned END,
			error_code=CASE WHEN excluded.error_code='' THEN memberships.error_code ELSE excluded.error_code END`,
		e.opts.AccountID, scope, membershipPatchPayload(patches))
	if err != nil {
		return errors.New("storage_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func (e *Engine) writeMemberStates(ctx context.Context, scope string, patches []memberPatch) error {
	if len(patches) == 0 {
		return nil
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO memberships(account_id,scope,node_id,state,owned,error_code)
		SELECT ?,?,json_extract(batch.value,'$[0]'),json_extract(batch.value,'$[1]'),0,''
		FROM json_each(?) AS batch WHERE 1=1
		ON CONFLICT(account_id,scope,node_id) DO UPDATE SET state=excluded.state,error_code=''`,
		e.opts.AccountID, scope, membershipPatchPayload(patches))
	if err != nil {
		return errors.New("storage_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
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
		patches := make([]memberPatch, len(mutate))
		for k, i := range mutate {
			intent := "unconfirmed_add"
			if removes[i] {
				intent = "unconfirmed_remove"
			}
			patches[k] = memberPatch{id: members[i].id, state: intent, owned: 1, setState: true, setOwned: true}
		}
		if err := e.writeMemberPatches(ctx, j.scope, patches); err != nil {
			return err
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
	type mutationGroup struct {
		remove  bool
		members []mutation
	}
	groups := make([]mutationGroup, 0, 2)
	groupIndex := map[bool]int{}
	for _, m := range mutations {
		index, ok := groupIndex[m.remove]
		if !ok {
			index = len(groups)
			groupIndex[m.remove] = index
			groups = append(groups, mutationGroup{remove: m.remove})
		}
		groups[index].members = append(groups[index].members, m)
	}
	// dispatched records whether the remote call was ever reached. A mutation
	// cancellation stranded before dispatch left no remote trace, so its
	// intent and ownership claim are reverted instead of settling.
	dispatched := make([]bool, len(mutations))
	mutationErrs := make([]error, len(mutations))
	_ = reconcileParallel(ctx, groups, reconcileWorkers, func(ctx context.Context, group mutationGroup) error {
		ids := make([]string, len(group.members))
		for i, m := range group.members {
			dispatched[m.pos] = true
			ids[i] = m.id
		}
		var err error
		if group.remove {
			err = e.target.RemoveMembers(ctx, j.target, ids)
		} else {
			err = e.target.AddMembers(ctx, j.target, ids)
		}
		if err == nil {
			return nil
		}
		if len(group.members) == 1 || memberBatchErrorShared(err) {
			for _, m := range group.members {
				mutationErrs[m.pos] = err
			}
			return err
		}
		// A batch error does not identify its member. Membership mutations are
		// idempotent, so retry the batch's members independently and attribute
		// the exact per-row outcome while keeping the success path batched.
		itemErrs := reconcileParallel(ctx, group.members, reconcileWorkers,
			func(ctx context.Context, m mutation) error {
				if m.remove {
					return e.target.RemoveMembers(ctx, j.target, []string{m.id})
				}
				return e.target.AddMembers(ctx, j.target, []string{m.id})
			})
		for i, itemErr := range itemErrs {
			mutationErrs[group.members[i].pos] = itemErr
		}
		return err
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
	patches := make([]memberPatch, 0, len(mutations))
	for k, m := range mutations {
		mutationErr, settleErr := mutationErrs[k], settleErrs[k]
		if !dispatched[k] {
			// The remote call was never reached, so the unconfirmed intent
			// and its ownership claim are lies: restore the exact prior row
			// and let the next pass retry from honest state.
			orig := members[m.index]
			patches = append(patches, memberPatch{id: m.id, state: orig.state,
				owned: boolInt(orig.owned), setState: true, setOwned: true})
			failed[m.index] = true
			continue
		}
		if mutationErr != nil {
			code := errorCode(mutationErr)
			patches = append(patches, memberPatch{id: m.id, errorCode: code, setError: true})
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
			patches = append(patches, memberPatch{id: m.id, errorCode: errorCode(settleErr), setError: true})
			if firstErr == nil {
				firstErr = settleErr
			}
		}
	}
	if err := e.writeMemberPatches(errCtx, j.scope, patches); err != nil {
		return err
	}
	// Final settlement is one transaction for the whole batch: every row
	// either settles to its proven state or keeps its recorded error. The
	// write is bookkeeping, not remote work, so it outlives cancellation;
	// otherwise a canceled context would fail it and mask the batch's real
	// error, including the authentication failures that pause the account.
	settlements := make([]memberPatch, 0, len(members))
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
		settlements = append(settlements, memberPatch{id: m.id, state: state, setState: true})
	}
	if err := e.writeMemberStates(errCtx, j.scope, settlements); err != nil {
		return err
	}
	return firstErr
}
