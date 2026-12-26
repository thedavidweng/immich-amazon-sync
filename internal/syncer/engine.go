package syncer

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/direct"
	"github.com/thedavidweng/immich-amazon-sync/internal/filter"
)

type Engine struct {
	store     *Store
	source    bridge.Source
	target    bridge.Target
	opts      Options
	rateMu    sync.Mutex
	rateAt    time.Time
	contentMu sync.Mutex
	contents  map[string]*contentLock
	videoHold atomic.Bool
	quotaHold atomic.Bool
	// stagingBusy records contention in the current run so staged holders
	// are dispatched first; otherwise priority order is unchanged.
	stagingBusy atomic.Bool
	drainState  xferDrainState
	hashOnce    sync.Once
	accountHash string
	direct      *direct.Set
}

func (e *Engine) Pause(ctx context.Context, paused bool) error {
	reason := ""
	if paused {
		reason = "manual"
	}
	_, err := e.store.db.ExecContext(ctx, "UPDATE accounts SET pause_reason=? WHERE id=?", reason, e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func (e *Engine) Retry(ctx context.Context) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `UPDATE rules SET generation=generation+1,cursor='',expected=-1,
		started_at=?,attempts=0,next_at=0 WHERE account_id=? AND complete=0 AND error_code!=''`,
		time.Now().UTC().Format(time.RFC3339Nano), e.opts.AccountID)
	if err == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM scan_cursors WHERE account_id=? AND scope IN
			(SELECT scope FROM rules WHERE account_id=? AND complete=0 AND error_code!='')`, e.opts.AccountID, e.opts.AccountID)
	}
	if err != nil {
		return errors.New("storage_unavailable")
	}
	_, err = tx.ExecContext(ctx, `UPDATE assets SET state=CASE WHEN state='unconfirmed' THEN state
		WHEN stage_name!='' THEN 'staged' ELSE 'pending' END,attempts=0,next_at=0,
		error_code=CASE WHEN state='unconfirmed' THEN error_code ELSE '' END
		WHERE account_id=? AND state IN ('failed','blocked','unconfirmed') AND error_code!='source_changed'`, e.opts.AccountID)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE hints SET attempts=0,next_at=0,error_code='' WHERE account_id=?`, e.opts.AccountID)
	}
	if err == nil {
		// Every favorite attempt re-reads the node before writing, so an
		// uncertain favorite mutation is safe to retry instead of a blind write.
		// Settled rows are audited again after an explicit retry, so a user
		// repair also re-reads drift. Conflicts are re-derived by the next pass.
		_, err = tx.ExecContext(ctx, `UPDATE favorites SET attempts=0,next_at=0,
			error_code=CASE WHEN state IN ('pending','failed','uncertain') THEN '' ELSE error_code END,
			checked_at=CASE WHEN state IN ('applied','none','preserved') THEN 0 ELSE checked_at END
			WHERE account_id=? AND state IN ('pending','failed','uncertain','applied','none','preserved')`,
			e.opts.AccountID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE albums SET attempts=0,next_at=0,error_code='' WHERE account_id=?`, e.opts.AccountID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE memberships SET attempts=0,next_at=0,error_code='' WHERE account_id=?`, e.opts.AccountID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE rules SET attempts=0,next_at=0,error_code='' WHERE account_id=?`, e.opts.AccountID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE incremental SET error_code='' WHERE account_id=?`, e.opts.AccountID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE accounts SET pause_reason=CASE WHEN pause_reason='auth' THEN '' ELSE pause_reason END,
			error_code='' WHERE id=?`, e.opts.AccountID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE usage SET hold=0 WHERE account_id=?`, e.opts.AccountID)
	}
	if err == nil {
		// An incomplete pair is retried only when the operator asks; the
		// companion relationship itself is never re-derived by a retry.
		_, err = tx.ExecContext(ctx, `UPDATE live_pairs SET attempts=0,next_at=0
			WHERE account_id=? AND state!='complete'`, e.opts.AccountID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

// attemptLimit renders the configured attempt bound for SQL. The value is a
// validated integer, so it can never carry caller text.
func (e *Engine) attemptLimit(column string) string {
	return column + "attempts<" + strconv.Itoa(e.opts.MaxAttempts)
}

func (e *Engine) mirrorsAlbums() bool {
	return e.opts.AlbumSyncMode != bridge.AlbumSyncOff
}

func (e *Engine) paused(ctx context.Context) (bool, error) {
	var reason string
	if err := e.store.db.QueryRowContext(ctx, "SELECT pause_reason FROM accounts WHERE id=?", e.opts.AccountID).Scan(&reason); err != nil {
		return false, errors.New("storage_unavailable")
	}
	return reason != "", nil
}

func (e *Engine) Once(ctx context.Context) error {
	return e.run(ctx, true, false)
}

// Step continues durable work without starting another completed full scan.
func (e *Engine) Step(ctx context.Context) error {
	return e.run(ctx, false, false)
}

// Reconcile starts an overlapping library delta and performs daily full verification.
func (e *Engine) Reconcile(ctx context.Context) error {
	return e.run(ctx, false, true)
}

// reconcileFilterPolicy requeues Assets excluded by a previous policy when the
// effective rules change. It reads only the durable ledger; no source rescan is
// required, and confirmed or Existing mappings are never touched.
func (e *Engine) reconcileFilterPolicy(ctx context.Context) error {
	fingerprint := e.opts.Filters.Fingerprint()
	var stored string
	if err := e.store.db.QueryRowContext(ctx, "SELECT filter_fingerprint FROM accounts WHERE id=?",
		e.opts.AccountID).Scan(&stored); err != nil {
		return errors.New("storage_unavailable")
	}
	if stored == fingerprint {
		return nil
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	reasons := filter.AllReasons()
	args := []any{e.opts.AccountID}
	for _, reason := range reasons {
		args = append(args, reason)
	}
	_, err = tx.ExecContext(ctx, `UPDATE assets SET state='pending',exclusion='',error_code='',
		attempts=0,next_at=0 WHERE account_id=? AND state='skipped' AND exclusion IN (?`+
		strings.Repeat(",?", len(reasons)-1)+`)`, args...)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	if _, err = tx.ExecContext(ctx, "UPDATE accounts SET filter_fingerprint=? WHERE id=?",
		fingerprint, e.opts.AccountID); err != nil {
		return errors.New("storage_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func (e *Engine) run(ctx context.Context, full, incremental bool) error {
	run, _ := e.store.runs.LoadOrStore(e.opts.AccountID, &sync.Mutex{})
	if !run.(*sync.Mutex).TryLock() {
		return errors.New("engine_busy")
	}
	defer run.(*sync.Mutex).Unlock()
	st, err := e.Status(ctx)
	if err != nil {
		return err
	}
	if st.PauseReason == "manual" {
		return errors.New("account_paused")
	}
	if err = e.identify(ctx); err != nil {
		return e.accountError(ctx, err)
	}
	// Observed usage gates only the video advisory hold; a failed usage read is
	// recorded as stale/unavailable and never blocks other media work.
	if err = e.refreshUsage(ctx); err != nil {
		return err
	}
	// A quota hold survives continuation steps. Only an explicit full pass or
	// periodic reconcile clears it and re-attempts the durable original.
	if full || incremental {
		if err = e.clearUsageHold(ctx); err != nil {
			return err
		}
	}
	usage, err := e.usageStatus(ctx)
	if err != nil {
		return err
	}
	e.videoHold.Store(usage.VideoHold)
	e.quotaHold.Store(usage.QuotaHold)
	e.stagingBusy.Store(false)
	// A full pass or a periodic reconcile reads the authoritative accessible
	// album listing; bounded continuations keep the discovered set stable so an
	// in-flight album scan is not interrupted. A failed listing changes nothing.
	if e.opts.AlbumSyncMode == bridge.AlbumSyncAllAccessible && (full || incremental) {
		if _, err = e.discoverAlbums(ctx); err != nil {
			return e.accountError(ctx, err)
		}
	}
	if err = e.configureRules(ctx, full); err != nil {
		return errors.New("storage_unavailable")
	}
	if err = e.reconcileFilterPolicy(ctx); err != nil {
		return err
	}
	if err = e.reconcileLivePhotoMode(ctx); err != nil {
		return err
	}
	if !e.opts.Deletions {
		if err = e.withdrawDeletions(ctx); err != nil {
			return err
		}
	}
	// Explicit runs retry immediately; continuations honor persisted scan backoff.
	// An inaccessible album stays visibly failed until discovery returns it.
	if _, err = e.store.db.ExecContext(ctx, `UPDATE rules SET error_code='' WHERE account_id=?
		AND active=1 AND error_code!='album_inaccessible'
		AND (? OR (`+e.attemptLimit("")+` AND next_at<=?))`, e.opts.AccountID, full, e.opts.Now().UnixMilli()); err != nil {
		return errors.New("storage_unavailable")
	}
	if incremental {
		var due int
		if err = e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM rules WHERE account_id=? AND active=1
			AND complete=1 AND completed_at<?`, e.opts.AccountID, time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339Nano)).
			Scan(&due); err != nil {
			return errors.New("storage_unavailable")
		}
		if !e.opts.Library || due > 0 {
			if err := e.configureRules(ctx, true); err != nil {
				return errors.New("storage_unavailable")
			}
		}
		if e.opts.Library {
			if err := e.beginIncremental(ctx); err != nil {
				return err
			}
		}
	}
	if err := e.validateScopes(ctx); err != nil {
		return e.accountError(ctx, err)
	}
	workErr := e.processHints(ctx, 8)
	attempted := make(map[string]bool)
	if err := e.drain(ctx, attempted); err != nil {
		workErr = err
	}
	for range 8 {
		if ctx.Err() != nil {
			return errors.New("canceled")
		}
		paused, err := e.paused(ctx)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		if paused {
			return errors.New("account_paused")
		}
		if err := e.incrementalPage(ctx); err != nil {
			return e.accountError(ctx, err)
		}
		more, scanErr := e.scanPage(ctx)
		if scanErr != nil {
			return e.accountError(ctx, scanErr)
		}
		if err := e.drain(ctx, attempted); err != nil {
			workErr = err
		}
		if !more && !st.IncrementalScanning {
			break
		}
	}
	if err := e.sweepFavorites(ctx); err != nil {
		workErr = err
	}
	// Pair resolution registers companions that the pages did not enumerate;
	// the second drain uploads them, and the second settle reports the pair.
	if err := e.sweepPairs(ctx); err != nil {
		workErr = err
	}
	if err := e.drain(ctx, attempted); err != nil {
		workErr = err
	}
	if err := e.sweepPairs(ctx); err != nil {
		workErr = err
	}
	if err := e.sweepDeletions(ctx); err != nil {
		workErr = err
		if errorCode(err) == "deletion_guard" {
			workErr = e.accountError(ctx, err)
		}
	}
	if err := e.mirror(ctx); err != nil {
		workErr = err
	}
	if err := e.finishScan(ctx); err != nil {
		return errors.New("storage_unavailable")
	}
	st, err = e.Status(ctx)
	if err != nil {
		return err
	}
	if st.Errors["source_changed"] > 0 {
		return errors.New("source_changed")
	}
	return workErr
}

func (e *Engine) identify(ctx context.Context) error {
	source, err := readRetry(ctx, func() (string, error) { return e.source.Identity(ctx) })
	if err != nil {
		return err
	}
	target, err := readRetry(ctx, func() (bridge.Capabilities, error) { return e.target.Probe(ctx) })
	if err != nil {
		return err
	}
	if source == "" || target.Identity == "" {
		return errors.New("identity_unavailable")
	}
	result, err := e.store.db.ExecContext(ctx, `UPDATE accounts SET source_identity=?,target_identity=?,
		pause_reason=CASE WHEN pause_reason='auth' THEN '' ELSE pause_reason END,error_code=''
		WHERE id=? AND (source_identity='' OR source_identity=?) AND (target_identity='' OR target_identity=?)`,
		source, target.Identity, e.opts.AccountID, source, target.Identity)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	n, err := result.RowsAffected()
	if err != nil {
		return errors.New("storage_unavailable")
	}
	if n != 1 {
		return errors.New("identity_mismatch")
	}
	_, err = e.store.db.ExecContext(ctx, `UPDATE assets SET state=CASE WHEN stage_name='' THEN 'pending' ELSE 'staged' END,
		error_code='',attempts=0,next_at=0 WHERE account_id=? AND state='failed' AND error_code IN (?,?)`,
		e.opts.AccountID, bridge.Authentication, bridge.Permission)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func errorCode(err error) string {
	code := err.Error()
	if external, ok := errors.AsType[*bridge.Error](err); ok {
		code = external.Code
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	switch code {
	case bridge.Authentication, bridge.Permission, bridge.RateLimit, bridge.Quota, bridge.Unavailable,
		bridge.NotFound, bridge.Conflict, bridge.Unconfirmed, bridge.FavoriteUnconfirmed,
		bridge.Protocol, bridge.Unsupported,
		"identity_unavailable", "identity_mismatch", "storage_unavailable", "staging_quota",
		"checksum_mismatch", "size_mismatch", "staging_corrupt", "unsafe_filename", "source_changed", "canceled",
		"direct_path_invalid", "direct_path_escape", "direct_path_not_regular",
		"invalid_event", "album_unconfirmed", "membership_guard", "deletion_guard", "album_inaccessible",
		"shared_target_conflict":
		return code
	}
	return "remote_error"
}

func (e *Engine) accountError(ctx context.Context, err error) error {
	code := errorCode(err)
	if ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx)
	}
	_, dbErr := e.store.db.ExecContext(ctx, `UPDATE accounts SET error_code=?,
		pause_reason=CASE WHEN ? IN (?,?) AND pause_reason!='manual' THEN 'auth' ELSE pause_reason END WHERE id=?`,
		code, code, bridge.Authentication, bridge.Permission, e.opts.AccountID)
	if dbErr != nil {
		return errors.New("storage_unavailable")
	}
	return errors.New(code)
}
