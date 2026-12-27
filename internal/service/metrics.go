package service

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/thedavidweng/immich-amazon-sync/internal/config"
	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

// observable enforces the optional metrics access policy. The routes do not
// exist while metrics are disabled. A configured bearer token is checked on
// every request, so rotating the mounted secret needs no restart.
func (s *Service) observable(w http.ResponseWriter, r *http.Request) (config.Config, bool) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if !cfg.Metrics {
		http.NotFound(w, r)
		return cfg, false
	}
	if cfg.MetricsTokenFile != "" {
		token, err := config.ReadSecret(cfg.MetricsTokenFile)
		if err != nil {
			writeHealth(w, http.StatusServiceUnavailable, "metrics_unavailable")
			return cfg, false
		}
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			writeHealth(w, http.StatusUnauthorized, "authentication_required")
			return cfg, false
		}
	}
	return cfg, true
}

// metrics serves the optional low-cardinality Prometheus text exposition.
func (s *Service) metrics(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.observable(w, r); !ok {
		return
	}
	report, err := s.StatusReport(r.Context(), "")
	if err != nil {
		writeHealth(w, http.StatusServiceUnavailable, Code(err))
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeMetrics(w, report)
}

// statusJSON serves the same durable report as `status --json` and the
// dashboard, under the same off-by-default private access policy.
func (s *Service) statusJSON(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.observable(w, r); !ok {
		return
	}
	report, err := s.StatusReport(r.Context(), "")
	if err != nil {
		writeHealth(w, http.StatusServiceUnavailable, Code(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(report)
}

// metricLabel bounds every label value to a small, finite vocabulary. Codes,
// states and reasons produced by this service are lowercase identifiers; any
// other value collapses to one bucket instead of creating new series.
func metricLabel(value string) string {
	if value == "" {
		return "none"
	}
	if len(value) > 64 {
		return "other"
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return "other"
		}
	}
	return value
}

var metricsBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

type metricWriter struct {
	b *bytes.Buffer
}

func (m *metricWriter) family(name, help, kind string) {
	m.b.WriteString("# HELP ")
	m.b.WriteString(name)
	m.b.WriteByte(' ')
	m.b.WriteString(help)
	m.b.WriteString("\n# TYPE ")
	m.b.WriteString(name)
	m.b.WriteByte(' ')
	m.b.WriteString(kind)
	m.b.WriteByte('\n')
}

func appendMetricLabel(out []byte, key, value string) []byte {
	out = append(out, key...)
	out = append(out, '=', '"')
	out = append(out, metricLabel(value)...)
	return append(out, '"')
}

func (m *metricWriter) writeSeries(out []byte, value int64) {
	out = append(out, ' ')
	var number [20]byte
	out = append(out, strconv.AppendInt(number[:0], value, 10)...)
	out = append(out, '\n')
	_, _ = m.b.Write(out)
}

func (m *metricWriter) series1(name string, value int64, key1, value1 string) {
	var line [384]byte
	out := append(line[:0], name...)
	out = append(out, '{')
	out = appendMetricLabel(out, key1, value1)
	out = append(out, '}')
	m.writeSeries(out, value)
}

func (m *metricWriter) series2(name string, value int64, key1, value1, key2, value2 string) {
	var line [384]byte
	out := append(line[:0], name...)
	out = append(out, '{')
	out = appendMetricLabel(out, key1, value1)
	out = append(out, ',')
	out = appendMetricLabel(out, key2, value2)
	out = append(out, '}')
	m.writeSeries(out, value)
}

func (m *metricWriter) series3(name string, value int64, key1, value1, key2, value2, key3, value3 string) {
	var line [384]byte
	out := append(line[:0], name...)
	out = append(out, '{')
	out = appendMetricLabel(out, key1, value1)
	out = append(out, ',')
	out = appendMetricLabel(out, key2, value2)
	out = append(out, ',')
	out = appendMetricLabel(out, key3, value3)
	out = append(out, '}')
	m.writeSeries(out, value)
}

func boolInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

var mediaStates = []struct {
	state string
	value func(syncer.Status) int
}{
	{"pending", func(s syncer.Status) int { return s.Pending }},
	{"staged", func(s syncer.Status) int { return s.Staged }},
	{"running", func(s syncer.Status) int { return s.Running }},
	{"unconfirmed", func(s syncer.Status) int { return s.Unconfirmed }},
	{"confirmed", func(s syncer.Status) int { return s.Confirmed }},
	{"existing", func(s syncer.Status) int { return s.Existing }},
	{"failed", func(s syncer.Status) int { return s.Failed }},
	{"blocked", func(s syncer.Status) int { return s.Blocked }},
	{"skipped", func(s syncer.Status) int { return s.Skipped }},
	{"deferred", func(s syncer.Status) int { return s.Deferred }},
	{"deletion_pending", func(s syncer.Status) int { return s.DeletePending }},
	{"deleted", func(s syncer.Status) int { return s.Deleted }},
}
var favoriteStates = []struct {
	state string
	value func(syncer.Status) int
}{
	{"desired", func(s syncer.Status) int { return s.FavoritesDesired }},
	{"observed", func(s syncer.Status) int { return s.FavoritesObserved }},
	{"applied", func(s syncer.Status) int { return s.FavoritesApplied }},
	{"preserved", func(s syncer.Status) int { return s.FavoritesPreserved }},
	{"pending", func(s syncer.Status) int { return s.FavoritesPending }},
	{"failed", func(s syncer.Status) int { return s.FavoritesFailed }},
	{"uncertain", func(s syncer.Status) int { return s.FavoritesUncertain }},
	{"unknown", func(s syncer.Status) int { return s.FavoritesUnknown }},
	{"conflict", func(s syncer.Status) int { return s.FavoritesConflict }},
}
var albumStates = []struct {
	state string
	value func(syncer.Status) int
}{
	{"active", func(s syncer.Status) int { return s.AlbumsActive }},
	{"inaccessible", func(s syncer.Status) int { return s.AlbumsInaccessible }},
	{"pending", func(s syncer.Status) int { return s.AlbumsPending }},
	{"unconfirmed", func(s syncer.Status) int { return s.AlbumsUnconfirmed }},
	{"failed", func(s syncer.Status) int { return s.AlbumsFailed }},
}
var associationStates = []struct {
	state string
	value func(syncer.Status) int
}{
	{"pending", func(s syncer.Status) int { return s.AssociationsPending }},
	{"unconfirmed", func(s syncer.Status) int { return s.AssociationsUnconfirmed }},
	{"failed", func(s syncer.Status) int { return s.AssociationsFailed }},
}
var categories = []string{"photo", "video", "other"}

// renderMetrics emits every declared signal exactly once per account. Labels
// are limited to the hashed account and finite state, reason, code, mode and
// category vocabularies; filenames, asset IDs, URLs and secrets never appear.
func renderMetrics(report Report) string {
	body := renderMetricsBuffer(report)
	text := body.String()
	releaseMetricsBuffer(body)
	return text
}

func releaseMetricsBuffer(body *bytes.Buffer) {
	body.Reset()
	metricsBuffers.Put(body)
}

func writeMetrics(w io.Writer, report Report) {
	body := renderMetricsBuffer(report)
	_, _ = w.Write(body.Bytes())
	releaseMetricsBuffer(body)
}

func renderMetricsBuffer(report Report) *bytes.Buffer {
	body := metricsBuffers.Get().(*bytes.Buffer)
	body.Reset()
	body.Grow(2048 + len(report.Accounts)*8192)
	m := metricWriter{b: body}
	m.family("immich_amazon_sync_account_available", "Durable status could be read for this account.", "gauge")
	m.family("immich_amazon_sync_media", "Media count by durable lifecycle state.", "gauge")
	m.family("immich_amazon_sync_errors", "Recorded finite error codes.", "gauge")
	m.family("immich_amazon_sync_exclusions", "Media excluded by finite filter or source reason.", "gauge")
	m.family("immich_amazon_sync_favorites", "Favorite reconciliation count by finite state.", "gauge")
	m.family("immich_amazon_sync_albums", "Managed album count by finite state.", "gauge")
	m.family("immich_amazon_sync_associations", "Album membership operation count by finite state.", "gauge")
	m.family("immich_amazon_sync_events", "Event hint count by finite state.", "gauge")
	m.family("immich_amazon_sync_workflow", "Owned managed Workflow state and notice.", "gauge")
	m.family("immich_amazon_sync_transfer_window_open", "Whether new uploads may dispatch now; 1 also covers no configured window.", "gauge")
	m.family("immich_amazon_sync_live_photo_pairs", "Live Photo pair completeness.", "gauge")
	m.family("immich_amazon_sync_source_bytes_total", "Original bytes read by source path since process start.", "counter")
	m.family("immich_amazon_sync_direct_reads_total", "Originals read from an approved read-only mount since process start.", "counter")
	m.family("immich_amazon_sync_direct_fallbacks_total", "Direct-read fallbacks to the Immich API by finite reason.", "counter")
	m.family("immich_amazon_sync_direct_failures_total", "Direct-read fail-closed outcomes by finite reason.", "counter")
	m.family("immich_amazon_sync_usage_state", "Observed storage usage state.", "gauge")
	m.family("immich_amazon_sync_usage_bytes", "Observed storage usage bytes by category and kind.", "gauge")
	m.family("immich_amazon_sync_usage_items", "Observed storage usage item count by category and kind.", "gauge")
	m.family("immich_amazon_sync_usage_hold", "Active quota or video hold flags.", "gauge")

	for _, account := range report.Accounts {
		available := account.Code == "ok"
		m.series1("immich_amazon_sync_account_available", boolInt(available), "account", account.Account)
		st := account.Status
		for _, entry := range mediaStates {
			m.series2("immich_amazon_sync_media", int64(entry.value(st)), "account", account.Account, "state", entry.state)
		}
		m.writeCounts("immich_amazon_sync_errors", account.Account, st.Errors, "code")
		m.writeCounts("immich_amazon_sync_exclusions", account.Account, st.Exclusions, "reason")
		for _, entry := range favoriteStates {
			m.series2("immich_amazon_sync_favorites", int64(entry.value(st)), "account", account.Account, "state", entry.state)
		}
		for _, entry := range albumStates {
			m.series2("immich_amazon_sync_albums", int64(entry.value(st)), "account", account.Account, "state", entry.state)
		}
		for _, entry := range associationStates {
			m.series2("immich_amazon_sync_associations", int64(entry.value(st)), "account", account.Account, "state", entry.state)
		}
		m.series2("immich_amazon_sync_events", int64(st.EventsPending), "account", account.Account, "state", "pending")
		m.series2("immich_amazon_sync_events", int64(st.EventsFailed), "account", account.Account, "state", "failed")
		m.series3("immich_amazon_sync_workflow", 1, "account", account.Account,
			"state", orNoneValue(st.Workflow, "disabled"), "code", orNoneValue(st.WorkflowCode, "none"))
		m.series1("immich_amazon_sync_transfer_window_open", boolInt(st.TransferWindow == nil || st.TransferWindow.Open),
			"account", account.Account)
		m.series2("immich_amazon_sync_live_photo_pairs", int64(st.PairsComplete), "account", account.Account, "state", "complete")
		m.series2("immich_amazon_sync_live_photo_pairs", int64(st.PairsIncomplete), "account", account.Account, "state", "incomplete")
		m.series2("immich_amazon_sync_source_bytes_total", st.Direct.BytesAvoided, "account", account.Account, "mode", "direct")
		m.series2("immich_amazon_sync_source_bytes_total", st.Direct.APIBytes, "account", account.Account, "mode", "api")
		m.series1("immich_amazon_sync_direct_reads_total", int64(st.Direct.Reads), "account", account.Account)
		m.writeCounts("immich_amazon_sync_direct_fallbacks_total", account.Account, st.Direct.Fallbacks, "reason")
		m.writeCounts("immich_amazon_sync_direct_failures_total", account.Account, st.Direct.Failures, "reason")
		m.series2("immich_amazon_sync_usage_state", 1, "account", account.Account, "state", orNoneValue(st.Usage.State, "unavailable"))
		for _, category := range categories {
			usage := st.Usage.Categories[category]
			m.series3("immich_amazon_sync_usage_bytes", usage.Billable.Bytes, "account", account.Account, "category", category, "kind", "billable")
			m.series3("immich_amazon_sync_usage_bytes", usage.Total.Bytes, "account", account.Account, "category", category, "kind", "total")
			m.series3("immich_amazon_sync_usage_items", usage.Billable.Count, "account", account.Account, "category", category, "kind", "billable")
			m.series3("immich_amazon_sync_usage_items", usage.Total.Count, "account", account.Account, "category", category, "kind", "total")
		}
		m.series2("immich_amazon_sync_usage_hold", boolInt(st.Usage.QuotaHold), "account", account.Account, "kind", "quota")
		m.series2("immich_amazon_sync_usage_hold", boolInt(st.Usage.VideoHold), "account", account.Account, "kind", "video")
		m.series2("immich_amazon_sync_usage_hold", boolInt(st.Usage.VideoThresholdExceeded), "account", account.Account, "kind", "video_threshold")
	}
	return body
}

// writeCounts emits a sorted, zero-suppressed count series family.
func (m *metricWriter) writeCounts(name, account string, counts map[string]int, label string) {
	if len(counts) == 0 {
		return
	}
	keys := make([]string, 0, len(counts))
	for key, count := range counts {
		if count > 0 {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	for _, key := range keys {
		m.series2(name, int64(counts[key]), "account", account, label, key)
	}
}

func orNoneValue(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
