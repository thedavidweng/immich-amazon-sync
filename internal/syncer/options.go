package syncer

import (
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/direct"
	"github.com/thedavidweng/immich-amazon-sync/internal/filter"
)

type Options struct {
	AccountID string
	// ParentID is the verified destination Folder Node under the account
	// root. Empty keeps uploads at the authenticated root.
	ParentID      string
	AlbumIDs      []string
	Library       bool
	Filters       filter.Policy
	AlbumSyncMode bridge.AlbumSyncMode
	// LivePhotoMode is still_only (default) or original_pair. OriginalPair
	// resolves each still's companion and backs it up as a separate original.
	LivePhotoMode bridge.LivePhotoMode
	Deletions     bool
	Favorites     string
	// VideoUsageThresholdBytes is an explicit user budget for observed
	// billable video bytes. Zero disables the advisory.
	VideoUsageThresholdBytes int64
	// HoldVideosAtThreshold holds new video uploads at or above the observed
	// threshold. Photos and metadata work continue.
	HoldVideosAtThreshold bool
	// FavoriteTakeover records that the source is authoritative over stars a
	// user applied manually on the Amazon side. It is only legal with mirror.
	FavoriteTakeover bool
	Workers          int
	MaxStagingBytes  int64
	MaxStagingFiles  int
	BytesPerSecond   int64
	// CaptureDate is the finite capture-date write capability declared by the
	// target adapter. Empty is treated as metadata_not_supported: absent proof
	// must never imply success.
	CaptureDate string
	// Window is the live optional transfer window shared with the service. A
	// nil holder or nil current window allows continuous transfers.
	Window *WindowState
	// Now is the clock used for transfer-window decisions. The default is time.Now.
	Now func() time.Time
	// DirectRoots are operator-approved read-only mappings. Empty keeps every
	// original on the Immich API.
	DirectRoots []direct.Root
	// MaxAttempts bounds durable retries for one item. Zero keeps the
	// conservative default; values above maxRetryAttempts are refused.
	MaxAttempts int
	// RetryMaxDelay caps the exponential backoff. Zero keeps the conservative
	// default. A remote Retry-After still wins.
	RetryMaxDelay time.Duration
	Logger        *slog.Logger
}

// maxRetryAttempts is the hard ceiling for account retry tuning.
const maxRetryAttempts = 10

// minRetryDelay and maxRetryDelay bound the tunable backoff ceiling.
const (
	minRetryDelay = time.Second
	maxRetryDelay = 5 * time.Minute
)

func validateOptions(opts Options) error {
	mode := opts.AlbumSyncMode
	if mode == "" {
		mode = bridge.AlbumSyncOff
	}
	if opts.AccountID == "" ||
		(!opts.Library && len(opts.AlbumIDs) == 0) || (opts.Library && len(opts.AlbumIDs) != 0) ||
		!mode.Valid() || (mode == bridge.AlbumSyncSelected && (opts.Library || len(opts.AlbumIDs) == 0)) ||
		(opts.Favorites != "" && opts.Favorites != "off" && opts.Favorites != "add_only" &&
			opts.Favorites != "mirror") ||
		(opts.FavoriteTakeover && opts.Favorites != "mirror") ||
		opts.Workers < 0 || opts.Workers > 32 || opts.MaxStagingBytes < 0 ||
		opts.MaxStagingFiles < 0 || opts.BytesPerSecond < 0 ||
		opts.VideoUsageThresholdBytes < 0 ||
		opts.MaxAttempts < 0 || opts.MaxAttempts > maxRetryAttempts ||
		opts.RetryMaxDelay < 0 ||
		(opts.RetryMaxDelay != 0 && (opts.RetryMaxDelay < minRetryDelay || opts.RetryMaxDelay > maxRetryDelay)) ||
		(opts.HoldVideosAtThreshold && opts.VideoUsageThresholdBytes == 0) ||
		slices.Contains(opts.AlbumIDs, "") {
		return errors.New("invalid_options")
	}
	if opts.CaptureDate != "" && opts.CaptureDate != bridge.MetadataSupported && opts.CaptureDate != bridge.MetadataNotSupported {
		return errors.New("invalid_options")
	}
	if err := opts.Filters.Normalize().Validate(); err != nil {
		return errors.New("invalid_options")
	}
	if opts.LivePhotoMode != "" && !opts.LivePhotoMode.Valid() {
		return errors.New("invalid_options")
	}
	return nil
}

func New(store *Store, source bridge.Source, target bridge.Target, opts Options) (*Engine, error) {
	if store == nil || source == nil || target == nil {
		return nil, errors.New("invalid_options")
	}
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	if opts.AlbumSyncMode == "" {
		opts.AlbumSyncMode = bridge.AlbumSyncOff
	}
	// Absent a declared capability the honest answer is that the target cannot
	// set a capture date. Anything outside the finite vocabulary is refused
	// rather than rendered as success.
	if opts.CaptureDate == "" {
		opts.CaptureDate = bridge.MetadataNotSupported
	}
	if opts.Workers == 0 {
		opts.Workers = 4
	}
	if opts.MaxStagingBytes == 0 {
		opts.MaxStagingBytes = 10 << 30
	}
	if opts.MaxStagingFiles == 0 {
		opts.MaxStagingFiles = opts.Workers
	}
	if opts.MaxAttempts == 0 {
		opts.MaxAttempts = defaultMaxAttempts
	}
	if opts.RetryMaxDelay == 0 {
		opts.RetryMaxDelay = defaultRetryDelay
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	opts.AlbumIDs = append([]string(nil), opts.AlbumIDs...)
	opts.Filters = opts.Filters.Normalize()
	if opts.LivePhotoMode == "" {
		opts.LivePhotoMode = bridge.LivePhotoStillOnly
	}
	directSet, err := direct.New(opts.DirectRoots)
	if err != nil {
		return nil, err
	}
	if !store.readOnly {
		if _, err := store.db.Exec("INSERT INTO accounts(id) VALUES(?) ON CONFLICT DO NOTHING", opts.AccountID); err != nil {
			return nil, errors.New("storage_unavailable")
		}
	}
	return &Engine{store: store, source: source, target: target, opts: opts,
		contents: make(map[string]*contentLock), direct: directSet}, nil
}
