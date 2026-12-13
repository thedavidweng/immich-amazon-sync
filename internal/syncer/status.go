package syncer

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/window"
)

// WindowStatus is the optional transfer-window view in account status.
type WindowStatus struct {
	Timezone    string     `json:"timezone"`
	Start       string     `json:"start"`
	End         string     `json:"end"`
	Open        bool       `json:"open"`
	NextOpening *time.Time `json:"next_opening,omitempty"`
}

type Status struct {
	Pending                 int            `json:"pending"`
	Staged                  int            `json:"staged"`
	Running                 int            `json:"running"`
	Unconfirmed             int            `json:"unconfirmed"`
	Confirmed               int            `json:"confirmed"`
	Failed                  int            `json:"failed"`
	Blocked                 int            `json:"blocked"`
	Skipped                 int            `json:"skipped"`
	Exclusions              map[string]int `json:"exclusions"`
	Deferred                int            `json:"deferred"`
	Existing                int            `json:"existing"`
	DeletePending           int            `json:"deletion_pending"`
	Deleted                 int            `json:"deleted"`
	Scanning                int            `json:"scanning"`
	Paused                  bool           `json:"paused"`
	PauseReason             string         `json:"pause_reason,omitempty"`
	Errors                  map[string]int `json:"errors"`
	LastSuccess             *time.Time     `json:"last_success"`
	AlbumsPending           int            `json:"albums_pending"`
	AlbumsUnconfirmed       int            `json:"albums_unconfirmed"`
	AlbumsFailed            int            `json:"albums_failed"`
	AlbumSyncMode           string         `json:"album_sync_mode"`
	AlbumsActive            int            `json:"albums_active"`
	AlbumsInaccessible      int            `json:"albums_inaccessible"`
	AssociationsPending     int            `json:"associations_pending"`
	AssociationsFailed      int            `json:"associations_failed"`
	AssociationsUnconfirmed int            `json:"associations_unconfirmed"`
	EventsPending           int            `json:"events_pending"`
	EventsFailed            int            `json:"events_failed"`
	Workflow                string         `json:"workflow,omitempty"`
	WorkflowCode            string         `json:"workflow_code,omitempty"`
	IncrementalScanning     bool           `json:"incremental_scanning"`
	LastIncremental         *time.Time     `json:"last_incremental"`
	FavoritesMode           string         `json:"favorites_mode"`
	LivePhotoMode           string         `json:"live_photo_mode"`
	PairsComplete           int            `json:"pairs_complete"`
	PairsIncomplete         int            `json:"pairs_incomplete"`
	FavoritesAuthority      string         `json:"favorites_authority,omitempty"`
	FavoritesDesired        int            `json:"favorites_desired"`
	FavoritesObserved       int            `json:"favorites_observed"`
	FavoritesPending        int            `json:"favorites_pending"`
	FavoritesApplied        int            `json:"favorites_applied"`
	FavoritesPreserved      int            `json:"favorites_preserved"`
	FavoritesFailed         int            `json:"favorites_failed"`
	FavoritesUncertain      int            `json:"favorites_uncertain"`
	FavoritesUnknown        int            `json:"favorites_unknown"`
	FavoritesConflict       int            `json:"favorites_conflict"`
	WorkRemaining           bool           `json:"work_remaining"`
	NextAttempt             *time.Time     `json:"next_attempt,omitempty"`
	Usage                   UsageStatus    `json:"usage"`
	CaptureDate             string         `json:"capture_date"`
	DeferralReason          string         `json:"deferral_reason,omitempty"`
	TransferWindow          *WindowStatus  `json:"transfer_window,omitempty"`
	BytesPerSecond          int64          `json:"bytes_per_second"`
	Direct                  DirectCounters `json:"direct"`
	// MaxAttempts and RetryMaxDelayMS are the effective bounded retry tuning
	// for this account. They never change Unconfirmed reconciliation.
	MaxAttempts     int   `json:"max_attempts"`
	RetryMaxDelayMS int64 `json:"retry_max_delay_ms"`
}

func (e *Engine) summary(ctx context.Context) (Status, error) {
	st := Status{Errors: map[string]int{}, Exclusions: map[string]int{}, BytesPerSecond: e.opts.BytesPerSecond,
		MaxAttempts: e.opts.MaxAttempts, RetryMaxDelayMS: e.opts.RetryMaxDelay.Milliseconds()}
	var reason, code string
	var last *string
	err := e.store.db.QueryRowContext(ctx, "SELECT pause_reason,last_success,error_code FROM accounts WHERE id=?",
		e.opts.AccountID).Scan(&reason, &last, &code)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, errors.New("storage_unavailable")
	}
	st.Paused = reason != ""
	st.PauseReason = reason
	if last != nil {
		t, err := time.Parse(time.RFC3339Nano, *last)
		if err != nil {
			return st, errors.New("storage_unavailable")
		}
		st.LastSuccess = &t
	}
	if code != "" {
		st.Errors[code]++
	}
	rows, err := e.store.db.QueryContext(ctx, "SELECT state,error_code,count(*) FROM assets WHERE account_id=? GROUP BY state,error_code", e.opts.AccountID)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	for rows.Next() {
		var state, code string
		var count int
		if err = rows.Scan(&state, &code, &count); err != nil {
			break
		}
		switch state {
		case "pending":
			st.Pending += count
		case "staged":
			st.Staged += count
		case "running":
			st.Running += count
		case "unconfirmed":
			st.Unconfirmed += count
		case "confirmed":
			st.Confirmed += count
		case "failed":
			st.Failed += count
		case "blocked":
			st.Blocked += count
		case "skipped":
			st.Skipped += count
		case "deferred":
			st.Deferred += count
		case "existing":
			st.Existing += count
		case "delete_pending":
			st.DeletePending += count
		case "deleted":
			st.Deleted += count
		}
		if code != "" && state != "skipped" {
			st.Errors[code] += count
		}
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return st, errors.New("storage_unavailable")
	}
	st.FavoritesMode = e.favoriteMode()
	st.FavoritesAuthority = e.favoriteAuthority()
	err = e.store.db.QueryRowContext(ctx, `SELECT
		coalesce(sum(desired=1),0),
		coalesce(sum(observed=1),0),
		coalesce(sum(state='pending' AND `+favoriteEligibleSQL+`),0),
		coalesce(sum(state='applied'),0),
		coalesce(sum(state='preserved'),0),
		coalesce(sum(state='failed' AND `+favoriteEligibleSQL+`),0),
		coalesce(sum(state='uncertain' AND `+favoriteEligibleSQL+`),0),
		coalesce(sum(state='unknown'),0),
		coalesce(sum(state='conflict'),0)
		FROM favorites WHERE account_id=?`, e.opts.AccountID).
		Scan(&st.FavoritesDesired, &st.FavoritesObserved, &st.FavoritesPending, &st.FavoritesApplied,
			&st.FavoritesPreserved, &st.FavoritesFailed, &st.FavoritesUncertain, &st.FavoritesUnknown,
			&st.FavoritesConflict)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	rows, err = e.store.db.QueryContext(ctx, `SELECT exclusion,count(*) FROM assets
		WHERE account_id=? AND state='skipped' AND exclusion!='' GROUP BY exclusion`, e.opts.AccountID)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	for rows.Next() {
		var reason string
		var count int
		if err = rows.Scan(&reason, &count); err != nil {
			break
		}
		st.Exclusions[reason] += count
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return st, errors.New("storage_unavailable")
	}
	return st, nil
}

func (e *Engine) Status(ctx context.Context) (Status, error) {
	st, err := e.summary(ctx)
	if err != nil {
		return st, err
	}
	usage, err := e.usageStatus(ctx)
	if err != nil {
		return st, err
	}
	videoHold := usage.VideoHold
	st.CaptureDate = e.opts.CaptureDate
	st.Direct = e.store.directCounters(e.opts.AccountID)
	st.LivePhotoMode = string(e.opts.LivePhotoMode)
	if e.pairsOn() {
		err = e.store.db.QueryRowContext(ctx, `SELECT coalesce(sum(state='complete'),0),
			coalesce(sum(state='incomplete'),0) FROM live_pairs WHERE account_id=?`,
			e.opts.AccountID).Scan(&st.PairsComplete, &st.PairsIncomplete)
		if err != nil {
			return st, errors.New("storage_unavailable")
		}
		if st.PairsIncomplete > 0 {
			// An incomplete pair is not a full Live Photo backup. It is a
			// reported condition, not a media failure and not retryable work.
			st.Errors[pairIncomplete] = st.PairsIncomplete
		}
	}
	err = e.store.db.QueryRowContext(ctx, "SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0",
		e.opts.AccountID).Scan(&st.Scanning)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	st.AlbumSyncMode = string(e.opts.AlbumSyncMode)
	if e.mirrorsAlbums() {
		err = e.store.db.QueryRowContext(ctx, `SELECT
			coalesce(sum(a.target_id IS NULL OR a.target_id='' OR a.complete_generation!=r.generation OR a.applied_name!=r.name),0),
			coalesce(sum(a.state IN ('creating','unconfirmed')),0),
			coalesce(sum(a.error_code!=''),0)
			FROM rules r LEFT JOIN albums a ON r.account_id=a.account_id AND r.scope=a.scope
			WHERE r.account_id=? AND r.active=1 AND r.album_id!=''`, e.opts.AccountID).
			Scan(&st.AlbumsPending, &st.AlbumsUnconfirmed, &st.AlbumsFailed)
		if err != nil {
			return st, errors.New("storage_unavailable")
		}
		err = e.store.db.QueryRowContext(ctx, `SELECT coalesce(sum(m.state NOT IN ('present','absent')),0),
			coalesce(sum(m.state IN ('unconfirmed_add','unconfirmed_remove')),0),
			coalesce(sum(m.error_code!=''),0)
			FROM memberships m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
			WHERE m.account_id=? AND r.active=1`, e.opts.AccountID).
			Scan(&st.AssociationsPending, &st.AssociationsUnconfirmed, &st.AssociationsFailed)
		if err != nil {
			return st, errors.New("storage_unavailable")
		}
		err = e.store.db.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND album_id!=''),
			(SELECT count(*) FROM rules WHERE account_id=? AND album_id!='' AND discovered=0)`,
			e.opts.AccountID, e.opts.AccountID).Scan(&st.AlbumsActive, &st.AlbumsInaccessible)
		if err != nil {
			return st, errors.New("storage_unavailable")
		}
	}
	if err = e.store.db.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(error_code!=''),0) FROM hints WHERE account_id=?`,
		e.opts.AccountID).Scan(&st.EventsPending, &st.EventsFailed); err != nil {
		return st, errors.New("storage_unavailable")
	}
	err = e.store.db.QueryRowContext(ctx, "SELECT state,error_code FROM workflows WHERE account_id=?",
		e.opts.AccountID).Scan(&st.Workflow, &st.WorkflowCode)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, errors.New("storage_unavailable")
	}
	var watermark string
	err = e.store.db.QueryRowContext(ctx, "SELECT active,watermark FROM incremental WHERE account_id=?", e.opts.AccountID).
		Scan(&st.IncrementalScanning, &watermark)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, errors.New("storage_unavailable")
	}
	if watermark != "" {
		t, err := time.Parse(time.RFC3339Nano, watermark)
		if err != nil {
			return st, errors.New("storage_unavailable")
		}
		st.LastIncremental = &t
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT error_code,count(*) FROM (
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
		return st, errors.New("storage_unavailable")
	}
	for rows.Next() {
		var code string
		var count int
		if err = rows.Scan(&code, &count); err != nil {
			break
		}
		st.Errors[code] += count
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return st, errors.New("storage_unavailable")
	}
	now := e.opts.Now()
	nowMillis := now.UnixMilli()
	window := e.currentWindow()
	windowOpen := window == nil || window.Open(now)
	var uploadDue, reconcileDue int
	err = e.store.db.QueryRowContext(ctx, `SELECT
		coalesce(sum(state IN ('pending','staged','failed')
			AND `+videoHoldSQL+`),0),
		coalesce(sum(state='unconfirmed'),0)
		FROM assets a WHERE account_id=? AND `+e.attemptLimit("")+` AND next_at<=?
		AND error_code!='source_changed' AND `+e.eligibleSQL(),
		videoHold, e.opts.AccountID, nowMillis).Scan(&uploadDue, &reconcileDue)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	var otherDue int
	err = e.store.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0 AND (error_code='' OR (`+e.attemptLimit("")+` AND next_at<=?)))+
		(SELECT count(*) FROM hints WHERE account_id=? AND `+e.attemptLimit("")+` AND next_at<=?)+
		(SELECT count(*) FROM incremental WHERE account_id=? AND active=1 AND error_code='')+
		(SELECT count(*) FROM assets WHERE account_id=? AND state='delete_pending' AND next_at<=?)+
		(SELECT count(*) FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
		 WHERE a.account_id=? AND ? AND r.active=1 AND r.complete=1 AND a.state NOT IN ('creating','unconfirmed')
		 AND a.error_code!='' AND `+e.attemptLimit("a.")+` AND a.next_at<=?)+
		(SELECT count(*) FROM favorites WHERE account_id=? AND ? AND state IN ('pending','failed','uncertain')
		 AND `+e.attemptLimit("")+` AND next_at<=? AND `+favoriteEligibleSQL+`)`,
		e.opts.AccountID, nowMillis, e.opts.AccountID, nowMillis, e.opts.AccountID,
		e.opts.AccountID, nowMillis,
		e.opts.AccountID, e.mirrorsAlbums(), nowMillis,
		e.opts.AccountID, e.favoritesOn(), nowMillis).Scan(&otherDue)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	due := otherDue + reconcileDue
	if windowOpen {
		due += uploadDue
	} else {
		// Upload work blocked only by the window is deferral, not runnable work.
		st.Deferred += uploadDue
	}
	st.WorkRemaining = due > 0 && !st.Paused
	var next *int64
	err = e.store.db.QueryRowContext(ctx, `SELECT min(next_at) FROM (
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
		e.opts.AccountID, videoHold, e.opts.AccountID, e.opts.AccountID, e.opts.AccountID,
		e.opts.AccountID, e.mirrorsAlbums(), e.opts.AccountID, e.favoritesOn(), nowMillis).Scan(&next)
	if err != nil {
		return st, errors.New("storage_unavailable")
	}
	if next != nil && !st.Paused {
		t := time.UnixMilli(*next)
		st.NextAttempt = &t
	}
	st.Usage = usage
	if usage.QuotaHold {
		// No upload can dispatch until a later full pass clears the hold.
		st.WorkRemaining = false
		st.NextAttempt = nil
	}
	if window != nil {
		view := &WindowStatus{Timezone: window.Timezone, Start: window.Start, End: window.End, Open: windowOpen}
		if !windowOpen {
			opening := window.NextOpening(now)
			view.NextOpening = &opening
		}
		st.TransferWindow = view
	}
	if st.Deferred > 0 && !windowOpen {
		st.DeferralReason = "transfer_window"
		if !st.Paused {
			opening := *st.TransferWindow.NextOpening
			if st.NextAttempt == nil || opening.Before(*st.NextAttempt) {
				st.NextAttempt = &opening
			}
		}
	}
	return st, nil
}

// currentWindow returns the live window snapshot for this account.
func (e *Engine) currentWindow() *window.Window {
	if e.opts.Window == nil {
		return nil
	}
	return e.opts.Window.Current()
}

// windowOpen reports whether new upload dispatch is allowed at now.
func (e *Engine) windowOpen(now time.Time) bool {
	window := e.currentWindow()
	return window == nil || window.Open(now)
}
