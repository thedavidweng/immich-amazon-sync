package syncer

import (
	"context"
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
	core, err := statusQueryCore(ctx, e.store.db, e.opts.AccountID)
	if err != nil {
		return st, err
	}
	if err := statusApplyCore(&st, core); err != nil {
		return st, err
	}
	usage, err := statusUsageFromCore(core, e.opts.VideoUsageThresholdBytes, e.opts.HoldVideosAtThreshold)
	if err != nil {
		return st, err
	}
	st.Usage = usage
	assets, err := statusQueryAssets(ctx, e.store.db, e.opts.AccountID)
	if err != nil {
		return st, err
	}
	statusApplyAssets(&st, assets)
	st.FavoritesMode = e.favoriteMode()
	st.FavoritesAuthority = e.favoriteAuthority()
	err = statusQueryFavorites(ctx, e.store.db, e.opts.AccountID,
		&st.FavoritesDesired, &st.FavoritesObserved, &st.FavoritesPending, &st.FavoritesApplied,
		&st.FavoritesPreserved, &st.FavoritesFailed, &st.FavoritesUncertain, &st.FavoritesUnknown,
		&st.FavoritesConflict)
	if err != nil {
		return st, err
	}
	return st, nil
}

func (e *Engine) Status(ctx context.Context) (Status, error) {
	st, err := e.summary(ctx)
	if err != nil {
		return st, err
	}
	videoHold := st.Usage.VideoHold
	st.CaptureDate = e.opts.CaptureDate
	st.Direct = e.store.directCounters(e.opts.AccountID)
	st.LivePhotoMode = string(e.opts.LivePhotoMode)
	st.AlbumSyncMode = string(e.opts.AlbumSyncMode)
	values, err := statusQueryCounts(ctx, e.store.db, e)
	if err != nil {
		return st, err
	}
	counts := statusMapCounts(values, e.pairsOn(), e.mirrorsAlbums())
	st.Scanning = counts.Scanning
	st.EventsPending = counts.EventsPending
	st.EventsFailed = counts.EventsFailed
	st.PairsComplete = counts.PairsComplete
	st.PairsIncomplete = counts.PairsIncomplete
	if e.pairsOn() && st.PairsIncomplete > 0 {
		// An incomplete pair is not a full Live Photo backup. It is a
		// reported condition, not a media failure and not retryable work.
		st.Errors[pairIncomplete] = st.PairsIncomplete
	}
	st.AlbumsPending = counts.AlbumsPending
	st.AlbumsUnconfirmed = counts.AlbumsUnconfirmed
	st.AlbumsFailed = counts.AlbumsFailed
	st.AssociationsPending = counts.AssocPending
	st.AssociationsUnconfirmed = counts.AssocUnconfirmed
	st.AssociationsFailed = counts.AssocFailed
	st.AlbumsActive = counts.AlbumsActive
	st.AlbumsInaccessible = counts.AlbumsInaccessible
	codes, err := statusQueryErrorCodes(ctx, e.store.db, e)
	if err != nil {
		return st, err
	}
	for _, row := range codes {
		st.Errors[row.Code] += row.Count
	}
	now := e.opts.Now()
	nowMillis := now.UnixMilli()
	window := e.currentWindow()
	windowOpen := window == nil || window.Open(now)
	eligible := counts.EligibleRules > 0
	uploadDue, reconcileDue, otherDue, err := statusQueryDue(ctx, e.store.db, e, videoHold, nowMillis, eligible)
	if err != nil {
		return st, err
	}
	due := otherDue + reconcileDue
	if windowOpen {
		due += uploadDue
	} else {
		// Upload work blocked only by the window is deferral, not runnable work.
		st.Deferred += uploadDue
	}
	st.WorkRemaining = due > 0 && !st.Paused
	next, err := statusQueryNextAttempt(ctx, e.store.db, e, videoHold, nowMillis, eligible)
	if err != nil {
		return st, err
	}
	if next != nil && !st.Paused {
		t := time.UnixMilli(*next)
		st.NextAttempt = &t
	}
	if st.Usage.QuotaHold {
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
