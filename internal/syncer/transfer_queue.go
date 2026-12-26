package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// xferDrainState is the drain-local view of the transfer queue and the ledger
// counts. One drain selects its bounded candidate snapshot once instead of
// re-sorting the queue for every dispatch, and logJob reads counts from the
// snapshot instead of rescanning the ledger for every job.
type xferDrainState struct {
	queueMu     sync.Mutex
	jobs        []*job
	built       bool
	stagedOrder bool
	countMu     sync.Mutex
	counts      Status
	scopeHashes map[string]string
}

const xferSelectWhere = `account_id=? AND state IN ('pending','staged','deferred','unconfirmed','failed')
	AND next_at<=? AND a.attempts<? AND error_code!='source_changed' AND (state!='deferred' OR ?)
	AND (state='unconfirmed' OR ` + videoHoldSQL + `)
	AND `

const xferSelectColumns = `SELECT id,metadata,state,stage_name,md5,sha1,size,node_id,attempts FROM assets a
	WHERE `

func xferSelectQueries(e *Engine) (normal, staged, unstaged string) {
	where := xferSelectWhere + e.eligibleSQL()
	normal = xferSelectColumns + where + ` ORDER BY priority DESC,id LIMIT ?`
	staged = xferSelectColumns + where + ` AND stage_name!='' ORDER BY priority DESC,id LIMIT ?`
	unstaged = xferSelectColumns + where + ` AND stage_name='' ORDER BY priority DESC,id LIMIT ?`
	return normal, staged, unstaged
}

func xferPrepare(ctx context.Context, e *Engine, query string) (*sql.Stmt, error) {
	if cached, ok := e.store.prep.Load(query); ok {
		return cached.(*sql.Stmt), nil
	}
	stmt, err := e.store.db.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	if actual, loaded := e.store.prep.LoadOrStore(query, stmt); loaded {
		_ = stmt.Close()
		return actual.(*sql.Stmt), nil
	}
	return stmt, nil
}

func xferSelectArgs(e *Engine, now time.Time) []any {
	deferAllowed := 0
	if e.windowOpen(now) {
		deferAllowed = 1
	}
	videoHold := 0
	if e.videoHold.Load() {
		videoHold = 1
	}
	return []any{e.opts.AccountID, now.UnixMilli(), e.opts.MaxAttempts, deferAllowed, videoHold}
}

func xferScanJobs(rows *sql.Rows) ([]*job, int, error) {
	var jobs []*job
	count := 0
	var scanErr error
	for rows.Next() {
		count++
		var j job
		var metadata string
		if scanErr = rows.Scan(&j.id, &metadata, &j.state, &j.stage, &j.md5, &j.sha1, &j.size, &j.node, &j.attempts); scanErr != nil {
			break
		}
		if scanErr = json.Unmarshal([]byte(metadata), &j.asset); scanErr != nil {
			scanErr = nil
			continue
		}
		j.xferFrom = j.state
		jobs = append(jobs, &j)
	}
	if err := errors.Join(scanErr, rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	return jobs, count, nil
}

func xferSelectQuery(ctx context.Context, e *Engine, query string, args []any, limit int) ([]*job, int, error) {
	stmt, err := xferPrepare(ctx, e, query)
	if err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any(nil), args...), limit)
	rows, err := stmt.QueryContext(ctx, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	return xferScanJobs(rows)
}

// xferSelect reads the bounded candidate rows once, in drain dispatch order.
// Rows are unmarshalled upfront so a corrupt row is skipped exactly once
// rather than on every dispatch.
func xferSelect(ctx context.Context, e *Engine) []*job {
	args := xferSelectArgs(e, e.opts.Now())
	normal, staged, unstaged := xferSelectQueries(e)
	if !e.stagingBusy.Load() {
		jobs, _, err := xferSelectQuery(ctx, e, normal, args, 64)
		if err != nil {
			return nil
		}
		xferScopes(ctx, e, jobs)
		return jobs
	}
	jobs, count, err := xferSelectQuery(ctx, e, staged, args, 64)
	if err != nil {
		return nil
	}
	if count < 64 {
		rest, _, restErr := xferSelectQuery(ctx, e, unstaged, args, 64-count)
		if restErr != nil {
			return nil
		}
		jobs = append(jobs, rest...)
	}
	xferScopes(ctx, e, jobs)
	return jobs
}

// xferScopes resolves every candidate's logging scope in one batched query so
// no outcome line costs a ledger read of its own.
func xferScopes(ctx context.Context, e *Engine, jobs []*job) {
	if len(jobs) == 0 {
		return
	}
	marks := "?" + strings.Repeat(",?", len(jobs)-1)
	args := make([]any, 0, 2*len(jobs)+2)
	args = append(args, e.opts.AccountID)
	for _, j := range jobs {
		args = append(args, j.id)
	}
	args = append(args, e.opts.AccountID)
	for _, j := range jobs {
		args = append(args, j.id)
	}
	query := `SELECT asset_id,min(scope) FROM (
		SELECT m.asset_id,m.scope FROM scope_assets m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
		WHERE m.account_id=? AND m.asset_id IN (` + marks + `) AND r.active=1 AND m.generation=r.generation
		UNION ALL SELECT m.asset_id,m.scope FROM signals m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
		WHERE m.account_id=? AND m.asset_id IN (` + marks + `) AND r.active=1 AND m.generation=r.generation)
		GROUP BY asset_id`
	stmt, err := xferPrepare(ctx, e, query)
	if err != nil {
		return
	}
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return
	}
	defer rows.Close()
	byID := make(map[string]*job, len(jobs))
	for _, j := range jobs {
		byID[j.id] = j
	}
	for rows.Next() {
		var id, scope string
		if err := rows.Scan(&id, &scope); err != nil {
			return
		}
		if j := byID[id]; j != nil {
			j.scope = scope
		}
	}
}

// xferRefreshSnapshot replaces the candidates under the queue mutex. A hint
// resolved mid-drain can raise a new or reprioritized row into the queue;
// everything else the drain does is already covered by the attempted markers.
func xferRefreshSnapshot(ctx context.Context, e *Engine, state *xferDrainState) {
	jobs := xferSelect(ctx, e)
	state.queueMu.Lock()
	state.jobs = jobs
	state.built = true
	state.stagedOrder = e.stagingBusy.Load()
	state.queueMu.Unlock()
}

// xferInstallSnapshot selects the bounded candidate snapshot once at drain
// start and freezes the ledger counts every job outcome is logged against.
func xferInstallSnapshot(ctx context.Context, e *Engine) {
	state := &e.drainState
	xferRefreshSnapshot(ctx, e, state)
	state.countMu.Lock()
	state.counts, _ = e.summary(ctx)
	state.countMu.Unlock()
}

// xferHintsPending reports whether any hint row is waiting to mutate the
// queue. It is a small primary-key probe compared to the full candidate scan.
func xferHintsPending(ctx context.Context, e *Engine) bool {
	var one int
	err := e.store.db.QueryRowContext(ctx, "SELECT 1 FROM hints WHERE account_id=? LIMIT 1",
		e.opts.AccountID).Scan(&one)
	return err == nil
}

func (e *Engine) drain(ctx context.Context, attempted map[string]bool) error {
	xferInstallSnapshot(ctx, e)
	var selectMu sync.Mutex
	var windowClosed atomic.Bool
	results := make(chan error, 64+e.opts.Workers)
	var workers sync.WaitGroup
	for range min(e.opts.Workers, e.opts.MaxStagingFiles) {
		workers.Go(func() {
			for {
				if ctx.Err() != nil || windowClosed.Load() {
					return
				}
				paused, err := e.paused(ctx)
				if err != nil || paused || e.quotaHold.Load() {
					return
				}
				selectMu.Lock()
				before := xferHintsPending(ctx, e)
				err = e.processHints(ctx, 1)
				// A hint arriving between the probe and the processing pass is
				// still processed here, so either probe proving a hint existed
				// means the queue may have mutated and the snapshot is stale.
				if err == nil && (before || xferHintsPending(ctx, e)) {
					xferRefreshSnapshot(ctx, e, &e.drainState)
				}
				var j *job
				if err == nil && len(attempted) < 64 {
					j, err = e.nextJob(ctx, attempted)
				}
				selectMu.Unlock()
				if err != nil {
					results <- err
				}
				if j == nil {
					return
				}
				err = e.transfer(ctx, j)
				if errors.Is(err, errWindowClosed) {
					// Stop selecting new uploads but let sibling workers finish
					// any upload already streaming.
					windowClosed.Store(true)
					return
				}
				results <- err
			}
		})
	}
	workers.Wait()
	close(results)
	for err := range results {
		if err != nil {
			return err
		}
	}
	return nil
}

// nextJob pops the next unattempted candidate from the drain-local snapshot in
// the priority order frozen at drain start. A job is attempted at most once
// per run, so rows whose ledger state changes mid-drain are never re-read here.
// Once staging contention appears, rows already holding a staged original jump
// the remaining queue: they release the budget the other rows are waiting for.
func (e *Engine) nextJob(ctx context.Context, attempted map[string]bool) (*job, error) {
	state := &e.drainState
	state.queueMu.Lock()
	built := state.built
	state.queueMu.Unlock()
	if !built {
		xferRefreshSnapshot(ctx, e, state)
	}
	if e.stagingBusy.Load() {
		// Contention reorders the queue itself: staged holders must pass the
		// 64-row bound ahead of rows that can only report staging_busy.
		state.queueMu.Lock()
		stale := !state.stagedOrder
		state.queueMu.Unlock()
		if stale {
			xferRefreshSnapshot(ctx, e, state)
		}
	}
	state.queueMu.Lock()
	defer state.queueMu.Unlock()
	stagedFirst := e.stagingBusy.Load()
	pick, fallback := -1, -1
	for i := range state.jobs {
		if attempted[state.jobs[i].id] {
			continue
		}
		if fallback < 0 {
			fallback = i
		}
		if !stagedFirst || state.jobs[i].stage != "" {
			pick = i
			break
		}
	}
	if pick < 0 {
		pick = fallback
	}
	if pick < 0 {
		return nil, nil
	}
	j := state.jobs[pick]
	state.jobs = append(state.jobs[:pick], state.jobs[pick+1:]...)
	attempted[j.id] = true
	return j, nil
}
