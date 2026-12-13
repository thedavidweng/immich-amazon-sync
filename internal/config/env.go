package config

import (
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/filter"
)

func environmentAccount() (Account, bool, error) {
	if os.Getenv("IMMICH_URL") == "" {
		return Account{}, false, nil
	}
	library, err := envBool("LIBRARY")
	if err != nil {
		return Account{}, false, errors.New("library_invalid")
	}
	managedWorkflow, err := envBool("MANAGED_WORKFLOW")
	if err != nil {
		return Account{}, false, errors.New("managed_workflow_invalid")
	}
	livePhoto := bridge.LivePhotoMode(os.Getenv("LIVE_PHOTO_MODE"))
	if livePhoto == "" {
		livePhoto = bridge.LivePhotoStillOnly
	}
	if !livePhoto.Valid() {
		return Account{}, false, errors.New("live_photo_mode_invalid")
	}
	threshold := int64(0)
	if value := os.Getenv("VIDEO_USAGE_THRESHOLD_BYTES"); value != "" {
		var err error
		threshold, err = strconv.ParseInt(value, 10, 64)
		if err != nil || threshold < 0 {
			return Account{}, false, errors.New("video_usage_threshold_invalid")
		}
	}
	hold, err := envBool("HOLD_VIDEOS_AT_THRESHOLD")
	if err != nil {
		return Account{}, false, errors.New("hold_videos_at_threshold_invalid")
	}
	favoritesTakeover, err := envBool("FAVORITES_TAKEOVER")
	if err != nil {
		return Account{}, false, errors.New("favorites_takeover_invalid")
	}
	account := Account{
		ID: "default", ImmichURL: os.Getenv("IMMICH_URL"),
		APIKeyFile: os.Getenv("IMMICH_API_KEY_FILE"), apiKey: os.Getenv("IMMICH_API_KEY"),
		AmazonRegion: os.Getenv("AMAZON_REGION"),
		AmazonParent: os.Getenv("AMAZON_PARENT"),
		CookieFile:   os.Getenv("AMAZON_COOKIE_FILE"), cookie: os.Getenv("AMAZON_COOKIE"),
		AlbumIDs:                 splitIDs(os.Getenv("ALBUM_IDS")),
		Library:                  library,
		AlbumSyncMode:            os.Getenv("ALBUM_SYNC_MODE"),
		Favorites:                os.Getenv("FAVORITES"),
		LivePhotoMode:            os.Getenv("LIVE_PHOTO_MODE"),
		FavoritesTakeover:        favoritesTakeover,
		ManagedWorkflow:          managedWorkflow,
		WorkflowAPIKeyFile:       os.Getenv("IMMICH_WORKFLOW_API_KEY_FILE"),
		WorkflowCallbackURL:      os.Getenv("WORKFLOW_CALLBACK_URL"),
		WorkflowSecretFile:       os.Getenv("WORKFLOW_SECRET_FILE"),
		VideoUsageThresholdBytes: threshold,
		HoldVideosAtThreshold:    hold,
		TransferWindow: environmentWindow(os.Getenv("TRANSFER_TIMEZONE"),
			os.Getenv("TRANSFER_WINDOW_START"), os.Getenv("TRANSFER_WINDOW_END")),
	}
	if attemptValue := os.Getenv("RETRY_MAX_ATTEMPTS"); attemptValue != "" {
		attempts, err := strconv.Atoi(attemptValue)
		if err != nil {
			return Account{}, false, errors.New("retry_max_attempts_invalid")
		}
		if account.Retry == nil {
			account.Retry = &Retry{}
		}
		account.Retry.MaxAttempts = attempts
	}
	if delayValue := os.Getenv("RETRY_MAX_DELAY"); delayValue != "" {
		if _, err := time.ParseDuration(delayValue); err != nil {
			return Account{}, false, errors.New("retry_max_delay_invalid")
		}
		if account.Retry == nil {
			account.Retry = &Retry{}
		}
		account.Retry.MaxDelay = delayValue
	}
	policy, err := envFilters()
	if err != nil {
		return Account{}, false, err
	}
	account.Filters = policy
	return account, true, nil
}

func applyEnvironmentOverrides(cfg *Config) error {
	if value := os.Getenv("DATA_DIR"); value != "" {
		cfg.DataDir = value
	}
	if value := os.Getenv("LISTEN"); value != "" {
		cfg.Listen = value
	}
	if value := os.Getenv("ADMIN_PASSWORD_FILE"); value != "" {
		cfg.AdminPasswordFile = value
	}
	if value := os.Getenv("WEBHOOK_SECRET_FILE"); value != "" {
		cfg.WebhookSecretFile = value
	}
	if os.Getenv("METRICS") != "" {
		enabled, err := envBool("METRICS")
		if err != nil {
			return errors.New("metrics_invalid")
		}
		cfg.Metrics = enabled
	}
	if value := os.Getenv("METRICS_TOKEN_FILE"); value != "" {
		cfg.MetricsTokenFile = value
	}
	return nil
}

// envFilters builds the filter policy for the environment-only account. It
// keeps INCLUDE_VIDEOS as the legacy migration input and rejects combining it
// with the explicit MEDIA_TYPES rule.
func envFilters() (*filter.Policy, error) {
	policy := filter.Policy{MediaTypes: []string{"image"}}
	if value := os.Getenv("INCLUDE_VIDEOS"); value != "" {
		if os.Getenv("MEDIA_TYPES") != "" {
			return nil, errors.New("filter_conflict")
		}
		videos, err := strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("include_videos_invalid")
		}
		policy.MediaTypes = mediaTypes(videos)
	}
	if value := os.Getenv("MEDIA_TYPES"); value != "" {
		policy.MediaTypes = splitIDs(value)
	}
	if value := os.Getenv("MAX_ORIGINAL_BYTES"); value != "" {
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit < 0 {
			return nil, errors.New("filter_max_original_bytes_invalid")
		}
		policy.MaxOriginalBytes = limit
	}
	if value := os.Getenv("SKIP_RAW"); value != "" {
		skip, err := strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("filter_skip_raw_invalid")
		}
		policy.SkipRAW = skip
	}
	if value := os.Getenv("INCLUDE_ARCHIVED"); value != "" {
		include, err := strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("filter_include_archived_invalid")
		}
		policy.IncludeArchived = &include
	}
	if value := os.Getenv("EXCLUDED_TAGS"); value != "" {
		policy.ExcludedTags = splitIDs(value)
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	normalized := policy.Normalize()
	return &normalized, nil
}

// environmentWindow builds the environment-mode transfer window. Empty values
// leave the window absent; partial or invalid values fail validation.
func environmentWindow(timezone, start, end string) *TransferWindow {
	if timezone == "" && start == "" && end == "" {
		return nil
	}
	return &TransferWindow{Timezone: timezone, Start: start, End: end}
}

func envBool(name string) (bool, error) {
	value := os.Getenv(name)
	if value == "" {
		return false, nil
	}
	return strconv.ParseBool(value)
}
