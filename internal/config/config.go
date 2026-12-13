package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/direct"
	"github.com/thedavidweng/immich-amazon-sync/internal/filter"
)

type Config struct {
	DataDir           string `json:"data_dir"`
	Listen            string `json:"listen"`
	ScanInterval      string `json:"scan_interval"`
	Workers           int    `json:"workers"`
	MaxStagingBytes   int64  `json:"max_staging_bytes"`
	MaxStagingFiles   int    `json:"max_staging_files,omitempty"`
	BytesPerSecond    int64  `json:"bytes_per_second"`
	LogLevel          string `json:"log_level"`
	AdminPasswordFile string `json:"admin_password_file,omitempty"`
	WebhookSecretFile string `json:"webhook_secret_file,omitempty"`
	// Metrics enables the optional Prometheus text endpoint. It is off by
	// default and shares the private listener. A non-loopback listener also
	// requires MetricsTokenFile so the endpoint has an explicit authentication
	// policy instead of relying on network placement alone.
	Metrics          bool      `json:"metrics,omitempty"`
	MetricsTokenFile string    `json:"metrics_token_file,omitempty"`
	Accounts         []Account `json:"accounts"`
}

type Account struct {
	ID           string `json:"id"`
	ImmichURL    string `json:"immich_url"`
	APIKeyFile   string `json:"immich_api_key_file"`
	AmazonRegion string `json:"amazon_region"`
	CookieFile   string `json:"amazon_cookie_file"`
	// AmazonParent is the destination Folder Node under the account root,
	// given by exact name or by node ID with an "id:" prefix. Empty keeps
	// uploads at the authenticated root.
	AmazonParent string   `json:"amazon_parent,omitempty"`
	AlbumIDs     []string `json:"album_ids"`
	Library      bool     `json:"library"`
	// IncludeVideos is the legacy video toggle. It is accepted only as a
	// migration input and is normalized into Filters, preserving its scope.
	IncludeVideos *bool          `json:"include_videos,omitempty"`
	Filters       *filter.Policy `json:"filters,omitempty"`
	// AlbumSyncMode is off, selected or all_accessible. MirrorAlbums is the
	// legacy boolean form: true maps to selected and never to all_accessible.
	AlbumSyncMode string `json:"album_sync_mode,omitempty"`
	MirrorAlbums  bool   `json:"mirror_albums,omitempty"`
	// Favorites is "off" (default), "add_only" or "mirror". Add-only stars a
	// verified node when the source explicitly reports the asset favorite and
	// never unstars. Mirror also clears a star this service applied.
	Favorites string `json:"favorites,omitempty"`
	// LivePhotoMode is "still_only" (default) or "original_pair". OriginalPair
	// backs up the hidden MOV companion of an included still as a second,
	// independent original; it never muxes, converts or pairs the media.
	LivePhotoMode string `json:"live_photo_mode,omitempty"`
	// VideoUsageThresholdBytes is an explicit user budget for observed
	// billable video bytes. Zero disables the advisory.
	VideoUsageThresholdBytes int64 `json:"video_usage_threshold_bytes,omitempty"`
	// HoldVideosAtThreshold stops dispatching new video uploads while fresh
	// observed billable video usage is at or above the threshold. It never
	// pauses photos and never deletes or rewrites a staged original.
	HoldVideosAtThreshold bool `json:"hold_videos_at_threshold,omitempty"`
	// FavoritesTakeover is only legal with Favorites "mirror". It records that
	// the source is authoritative over stars applied manually on the Amazon
	// side, so a cleared source favorite also clears those. It is never
	// implied by a migration or a default.
	FavoritesTakeover bool `json:"favorites_takeover,omitempty"`
	// Deletions propagates a source trash to the Amazon node. Enabling it also
	// requires DeletionConfirmation to equal DeletionConfirmationPhrase.
	Deletions            bool   `json:"deletions"`
	DeletionConfirmation string `json:"deletions_confirmation,omitempty"`
	// ManagedWorkflow opts in to creating one owned native Immich Workflow with
	// a separate write credential and a generated bearer secret. It never
	// replaces periodic polling.
	ManagedWorkflow     bool   `json:"managed_workflow"`
	WorkflowAPIKeyFile  string `json:"immich_workflow_api_key_file,omitempty"`
	WorkflowCallbackURL string `json:"workflow_callback_url,omitempty"`
	WorkflowSecretFile  string `json:"workflow_secret_file,omitempty"`
	// TransferWindow restricts new outbound uploads to a daily local-time
	// window. Absent means transfers are always allowed.
	TransferWindow *TransferWindow `json:"transfer_window,omitempty"`
	// DirectRoots maps source-reported original paths onto pre-approved
	// read-only local roots. Empty (the default, and for every existing
	// account) keeps every original on the Immich API.
	DirectRoots []DirectRoot `json:"direct_roots,omitempty"`
	// Retry bounds this account's durable retry schedule. It may only narrow
	// the conservative defaults: an Unconfirmed write is still reconciled by
	// re-reading the target and is never retried as a fresh POST.
	Retry  *Retry `json:"retry,omitempty"`
	apiKey string
	cookie string
}

// Retry is the optional per-account retry tuning. Zero values keep the
// engine's conservative defaults. MaxAttempts is a hard per-item cap and
// MaxDelay caps the exponential backoff; an explicit remote Retry-After still
// wins. Neither setting authorizes a retry whose prior write is Unconfirmed.
type Retry struct {
	MaxAttempts int    `json:"max_attempts,omitempty"`
	MaxDelay    string `json:"max_delay,omitempty"`
}

const (
	DefaultMaxAttempts = 5
	DefaultRetryDelay  = 30 * time.Second
	minRetryDelay      = time.Second
	maxRetryDelay      = 5 * time.Minute
	maxRetryAttempts   = 10
)

// RetryMaxAttempts resolves the bounded attempt cap without requiring the
// caller to distinguish an absent block from a zero value.
func (a Account) RetryMaxAttempts() int {
	if a.Retry != nil && a.Retry.MaxAttempts > 0 {
		return a.Retry.MaxAttempts
	}
	return DefaultMaxAttempts
}

// RetryMaxDelay resolves the bounded backoff ceiling. Validation guarantees a
// parseable, in-range value whenever the block is present.
func (a Account) RetryMaxDelay() time.Duration {
	if a.Retry != nil && a.Retry.MaxDelay != "" {
		if delay, err := time.ParseDuration(a.Retry.MaxDelay); err == nil {
			return delay
		}
	}
	return DefaultRetryDelay
}

func (r *Retry) validate() error {
	if r == nil {
		return nil
	}
	if r.MaxAttempts < 0 || r.MaxAttempts > maxRetryAttempts {
		return errors.New("retry_max_attempts_invalid")
	}
	if r.MaxDelay == "" {
		return nil
	}
	delay, err := time.ParseDuration(r.MaxDelay)
	if err != nil || delay < minRetryDelay || delay > maxRetryDelay {
		return errors.New("retry_max_delay_invalid")
	}
	return nil
}

// TransferWindow is one optional daily upload window in an IANA timezone.
// Start and End are local "HH:MM" wall-clock times; Start may be later than End
// to cross midnight. A nil window preserves continuous transfers.
type TransferWindow struct {
	Timezone string `json:"timezone"`
	Start    string `json:"start"`
	End      string `json:"end"`
}

// DirectRoot is one read-only mapping. Paths must be absolute and clean; the
// local root is never created, written or retimed by this service.
type DirectRoot struct {
	ImmichPath string `json:"immich_path"`
	HostPath   string `json:"host_path"`
}

// Roots converts the configured mapping into the validated resolver seam.
func (a Account) Roots() []direct.Root {
	roots := make([]direct.Root, 0, len(a.DirectRoots))
	for _, root := range a.DirectRoots {
		roots = append(roots, direct.Root{ImmichPath: root.ImmichPath, HostPath: root.HostPath})
	}
	return roots
}

// Policy returns the effective eligibility policy. A nil Filters block derives
// the historical behavior from IncludeVideos, which defaulted to images only.
func (a Account) Policy() filter.Policy {
	if a.Filters != nil {
		return a.Filters.Normalize()
	}
	return filter.Policy{MediaTypes: mediaTypes(a.IncludeVideos != nil && *a.IncludeVideos)}.Normalize()
}

func mediaTypes(videos bool) []string {
	if videos {
		return []string{"image", "video"}
	}
	return []string{"image"}
}

// DeletionConfirmationPhrase is the exact text a configuration must contain to
// turn deletion propagation on. Turning it off is never gated.
const DeletionConfirmationPhrase = "ENABLE DELETIONS"

type Secrets struct {
	APIKey string
	Cookie string
}

const maxConfigBytes = 1 << 20

func Load(path string) (Config, error) {
	cfg := Config{
		DataDir: "data", Listen: "127.0.0.1:8080", ScanInterval: "15m",
		Workers: 4, MaxStagingBytes: 10 << 30, LogLevel: "info",
	}
	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return cfg, errors.New("config_unreadable")
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
		if err != nil || len(data) > maxConfigBytes {
			return cfg, errors.New("config_invalid_json")
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&cfg); err != nil {
			return cfg, errors.New("config_invalid_json")
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			return cfg, errors.New("config_invalid_json")
		}
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Filters == nil && cfg.Accounts[i].IncludeVideos == nil {
				continue
			}
			if err := cfg.Accounts[i].normalizeFilters(); err != nil {
				return cfg, err
			}
		}
	} else {
		account, ok, err := environmentAccount()
		if err != nil {
			return cfg, err
		}
		if ok {
			cfg.Accounts = []Account{account}
		}
	}
	if err := applyEnvironmentOverrides(&cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// AlbumMode resolves the configured mirroring scope. The legacy mirror_albums
// boolean folds into selected, preserving the exact explicit album scope.
func (a Account) AlbumMode() bridge.AlbumSyncMode {
	if a.AlbumSyncMode != "" {
		return bridge.AlbumSyncMode(a.AlbumSyncMode)
	}
	if a.MirrorAlbums {
		return bridge.AlbumSyncSelected
	}
	return bridge.AlbumSyncOff
}

// PairMode resolves the configured Live Photo policy. An unset value preserves
// the historical still-only behavior and never widens upload scope.
func (a Account) PairMode() bridge.LivePhotoMode {
	if a.LivePhotoMode == "" {
		return bridge.LivePhotoStillOnly
	}
	return bridge.LivePhotoMode(a.LivePhotoMode)
}

func ReadSecret(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("secret_unreadable")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil || len(b) > 64<<10 || strings.TrimSpace(string(b)) == "" {
		return "", errors.New("secret_invalid")
	}
	return strings.TrimSpace(string(b)), nil
}

// WorkflowKey reads the separately authorized Workflow credential.
func (a Account) WorkflowKey() (string, error) {
	if a.WorkflowAPIKeyFile == "" {
		return "", errors.New("workflow_configuration_required")
	}
	return ReadSecret(a.WorkflowAPIKeyFile)
}

func (a Account) Secrets() (Secrets, error) {
	result := Secrets{Cookie: a.cookie}
	var err error
	result.APIKey, err = a.SourceKey()
	if err != nil {
		return Secrets{}, err
	}
	if a.CookieFile != "" {
		result.Cookie, err = ReadSecret(a.CookieFile)
		if err != nil {
			return Secrets{}, err
		}
	}
	return result, nil
}

func (a Account) SourceKey() (string, error) {
	if a.APIKeyFile == "" {
		if a.apiKey == "" {
			return "", errors.New("credentials_required")
		}
		return a.apiKey, nil
	}
	return ReadSecret(a.APIKeyFile)
}

func (c Config) Interval() time.Duration {
	duration, _ := time.ParseDuration(c.ScanInterval)
	return duration
}

func (c Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	out := c
	out.Accounts = append([]Account(nil), c.Accounts...)
	for i := range out.Accounts {
		if out.Accounts[i].Filters == nil && out.Accounts[i].IncludeVideos == nil {
			continue
		}
		if err := out.Accounts[i].normalizeFilters(); err != nil {
			return err
		}
	}
	var data bytes.Buffer
	if err := json.NewEncoder(&data).Encode(out); err != nil || data.Len() > maxConfigBytes {
		return errors.New("config_invalid_json")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return errors.New("config_write_failed")
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data.Bytes()); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.New("config_write_failed")
	}
	if err = os.Rename(name, path); err != nil {
		return errors.New("config_write_failed")
	}
	return nil
}

func splitIDs(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}
