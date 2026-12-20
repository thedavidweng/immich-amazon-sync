package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"
)

func anonymousID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

// xferAddCount applies one job's state transition to the drain-local count
// snapshot. The snapshot was taken under the drain boundary, and every logged
// outcome moves one row from the state it held when selected to the state the
// outcome reports, so the logged counts track the ledger without rescanning it.
func xferAddCount(counts *Status, from, to string) {
	one := func(state string, delta int) {
		switch state {
		case "pending":
			counts.Pending += delta
		case "staged":
			counts.Staged += delta
		case "running":
			counts.Running += delta
		case "unconfirmed":
			counts.Unconfirmed += delta
		case "confirmed":
			counts.Confirmed += delta
		case "failed":
			counts.Failed += delta
		case "blocked":
			counts.Blocked += delta
		case "skipped":
			counts.Skipped += delta
		case "deferred":
			counts.Deferred += delta
		case "existing":
			counts.Existing += delta
		case "delete_pending":
			counts.DeletePending += delta
		case "deleted":
			counts.Deleted += delta
		}
	}
	if from == to {
		return
	}
	one(from, -1)
	one(to, 1)
}

func (e *Engine) logJob(ctx context.Context, j *job, started time.Time, result error) {
	if e.opts.Logger == nil || !e.opts.Logger.Enabled(ctx, slog.LevelInfo) {
		return
	}
	scope := j.scope
	code := "ok"
	stage := j.state
	switch {
	case errors.Is(result, errWindowClosed):
		stage, code = "deferred", "transfer_window_closed"
	case errors.Is(result, errStagingBusy):
		code = "staging_busy"
	case result != nil:
		code = errorCode(result)
		stage = "failed"
		if j.state == "unconfirmed" || j.state == "running" {
			stage = "unconfirmed"
		}
	}
	state := xferStateFor(e)
	state.countMu.Lock()
	if state.counts.Errors == nil {
		state.counts, _ = e.summary(ctx)
	}
	xferAddCount(&state.counts, j.xferFrom, stage)
	st := state.counts
	state.countMu.Unlock()
	args := []any{"account", anonymousID(e.opts.AccountID),
		"rule", anonymousID(e.opts.AccountID + "\x00" + scope),
		"job_id", anonymousID(e.opts.AccountID + "\x00" + j.id), "stage", stage,
		"counts", st, "elapsed_ms", time.Since(started).Milliseconds(), "error_code", code,
		"last_success", st.LastSuccess}
	if j.read != "" {
		args = append(args, "read_source", j.read)
	}
	e.opts.Logger.InfoContext(ctx, "job_progress", args...)
}
