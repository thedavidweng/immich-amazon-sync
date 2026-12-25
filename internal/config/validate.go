package config

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/direct"
	"github.com/thedavidweng/immich-amazon-sync/internal/window"
)

func (a *Account) normalizeFilters() error {
	if a.Filters != nil && a.IncludeVideos != nil {
		return errors.New("filter_conflict")
	}
	if a.Filters != nil {
		if err := a.Filters.Validate(); err != nil {
			return err
		}
		policy := a.Filters.Normalize()
		a.Filters = &policy
		return nil
	}
	policy := a.Policy()
	if err := policy.Validate(); err != nil {
		return err
	}
	a.Filters, a.IncludeVideos = &policy, nil
	return nil
}

func validIdentifier(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		alphanumeric := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if alphanumeric || i > 0 && (c == '_' || c == '-') {
			continue
		}
		return false
	}
	return true
}

func (w *TransferWindow) validate() error {
	if w == nil {
		return nil
	}
	// One validated constructor: the engine dispatches with exactly the window
	// this configuration check accepted, so the two cannot diverge.
	_, err := window.New(w.Timezone, w.Start, w.End)
	return err
}

// loopbackListen reports whether a listen address only accepts local
// connections. Empty hosts bind every interface and are never private.
func loopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data_directory_required")
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return errors.New("listen_address_invalid")
	}
	duration, err := time.ParseDuration(c.ScanInterval)
	if err != nil || duration < time.Second {
		return errors.New("scan_interval_invalid")
	}
	if c.Workers < 1 || c.Workers > 8 || c.MaxStagingFiles < 0 || c.MaxStagingBytes < 1 || c.BytesPerSecond < 0 {
		return errors.New("resource_limits_invalid")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return errors.New("log_level_invalid")
	}
	if len(c.Accounts) == 0 && c.AdminPasswordFile == "" {
		return errors.New("accounts_required")
	}
	if c.MetricsTokenFile != "" && !c.Metrics {
		return errors.New("metrics_token_invalid")
	}
	if c.Metrics {
		if c.MetricsTokenFile == "" && !loopbackListen(c.Listen) {
			// Metrics are private by construction: either the listener is
			// loopback-only or an explicit bearer token is required.
			return errors.New("metrics_listener_public")
		}
	}
	seen := make(map[string]bool)
	for _, account := range c.Accounts {
		if !validIdentifier(account.ID) || seen[account.ID] {
			return errors.New("account_id_invalid")
		}
		seen[account.ID] = true
		if err := account.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (a Account) validate() error {
	if a.Filters != nil && a.IncludeVideos != nil {
		return errors.New("filter_conflict")
	}
	if a.Filters != nil {
		if err := a.Filters.Validate(); err != nil {
			return err
		}
	} else if err := a.Policy().Validate(); err != nil {
		return err
	}
	u, err := url.Parse(a.ImmichURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("immich_url_invalid")
	}
	if a.AmazonRegion == "" {
		return errors.New("amazon_region_required")
	}
	if _, err := aphotos.ResolveRegion(aphotos.Region(a.AmazonRegion)); err != nil {
		return errors.New("amazon_region_invalid")
	}
	if err := validParent(a.AmazonParent); err != nil {
		return err
	}
	if (a.APIKeyFile == "" && a.apiKey == "") || (a.CookieFile == "" && a.cookie == "") {
		return errors.New("credentials_required")
	}
	if a.APIKeyFile != "" && a.apiKey != "" || a.CookieFile != "" && a.cookie != "" {
		return errors.New("credential_sources_conflict")
	}
	mode := a.AlbumMode()
	if !mode.Valid() {
		return errors.New("album_sync_mode_invalid")
	}
	if a.MirrorAlbums && a.AlbumSyncMode != "" && mode != bridge.AlbumSyncSelected {
		return errors.New("album_sync_mode_conflict")
	}
	if len(a.AlbumIDs) == 0 && !a.Library {
		return errors.New("source_scope_required")
	}
	if a.Library && len(a.AlbumIDs) > 0 {
		return errors.New("source_scope_conflict")
	}
	if mode == bridge.AlbumSyncSelected && (len(a.AlbumIDs) == 0 || a.Library) {
		return errors.New("source_scope_conflict")
	}
	if a.Deletions && a.DeletionConfirmation != DeletionConfirmationPhrase {
		return errors.New("deletion_confirmation_required")
	}
	if a.WorkflowAPIKeyFile != "" && a.WorkflowAPIKeyFile == a.APIKeyFile {
		return errors.New("workflow_credentials_conflict")
	}
	if a.WorkflowCallbackURL != "" {
		if err := validateCallback(a.WorkflowCallbackURL, a.ID); err != nil {
			return err
		}
	}
	if a.ManagedWorkflow {
		if a.WorkflowAPIKeyFile == "" || a.WorkflowSecretFile == "" || a.WorkflowCallbackURL == "" {
			return errors.New("workflow_configuration_required")
		}
	}
	switch a.Favorites {
	case "", "off", "add_only", "mirror":
	default:
		return errors.New("favorites_invalid")
	}
	if !a.PairMode().Valid() {
		return errors.New("live_photo_mode_invalid")
	}
	if a.VideoUsageThresholdBytes < 0 {
		return errors.New("video_usage_threshold_invalid")
	}
	if a.HoldVideosAtThreshold && a.VideoUsageThresholdBytes == 0 {
		return errors.New("video_usage_threshold_required")
	}
	if a.FavoritesTakeover && a.Favorites != "mirror" {
		return errors.New("favorites_takeover_requires_mirror")
	}
	if err := a.TransferWindow.validate(); err != nil {
		return err
	}
	if err := a.Retry.validate(); err != nil {
		return err
	}
	if _, err := direct.New(a.Roots()); err != nil {
		return errors.New("direct_root_invalid")
	}
	for _, id := range a.AlbumIDs {
		if !validIdentifier(id) {
			return errors.New("album_id_invalid")
		}
	}
	return nil
}

// validateCallback accepts only a plain HTTP(S) URL that ends in this account's
// event endpoint, so a generated workflow can never post events elsewhere.
func validateCallback(value, accountID string) error {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.RawFragment != "" || u.RawPath != "" || !strings.HasSuffix(u.Path, "/events/"+accountID) {
		return errors.New("workflow_callback_url_invalid")
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("workflow_callback_url_invalid")
		}
	}
	return nil
}

// validParent accepts an exact folder name or an "id:"-prefixed node ID.
// A name is a single path segment; nested paths are rejected so a typo cannot
// silently target an unintended tree.
func validParent(value string) error {
	if value == "" {
		return nil
	}
	name, isID := strings.CutPrefix(value, "id:")
	if isID && strings.TrimSpace(name) == "" || !isID &&
		(strings.ContainsAny(value, "/\\\r\n") || value == "." || value == ".." || strings.TrimSpace(value) == "") {
		return errors.New("amazon_parent_invalid")
	}
	return nil
}
