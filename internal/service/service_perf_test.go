package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/config"
	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

type failTransport struct{}

func (failTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected_http")
}

func perfConfig(tb testing.TB, dir string) config.Config {
	tb.Helper()
	key := filepath.Join(dir, "key")
	cookie := filepath.Join(dir, "cookie")
	for path, value := range map[string]string{key: "source-secret", cookie: "session-id=test; ubid-main=test; at-main=test"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	return config.Config{
		DataDir: filepath.Join(dir, "state"), Listen: "127.0.0.1:0", ScanInterval: "15m",
		Workers: 1, MaxStagingBytes: 1 << 20, MaxStagingFiles: 2, LogLevel: "info",
		Accounts: []config.Account{{
			ID: "private-account", ImmichURL: "http://127.0.0.1:1", APIKeyFile: key,
			AmazonRegion: "us", CookieFile: cookie, AlbumIDs: []string{"album"}, AmazonParent: "backup",
			Deletions: true, DeletionConfirmation: config.DeletionConfirmationPhrase,
		}},
	}
}

func TestLocalLedgerOperationsNeverContactRemotes(t *testing.T) {
	dir := t.TempDir()
	cfg := perfConfig(t, dir)
	runtime, err := Open(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	for _, path := range []string{cfg.Accounts[0].APIKeyFile, cfg.Accounts[0].CookieFile} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	original := http.DefaultTransport
	http.DefaultTransport = failTransport{}
	t.Cleanup(func() { http.DefaultTransport = original })

	report, err := runtime.StatusReport(t.Context(), "")
	if err != nil || len(report.Accounts) != 1 || report.Accounts[0].Code != "ok" {
		t.Fatalf("StatusReport: %+v %v", report, err)
	}
	plans, err := runtime.DeletionPlan(t.Context(), "")
	if err != nil || len(plans) != 1 {
		t.Fatalf("DeletionPlan: %+v %v", plans, err)
	}
	if err := runtime.Pause(t.Context(), cfg.Accounts[0].ID, true); err != nil {
		t.Fatal(err)
	}
	cycles, err := runtime.Once(t.Context(), "")
	if err == nil || len(cycles.Accounts) != 1 || cycles.Accounts[0].Code != "account_paused" {
		t.Fatalf("paused cycle: %+v %v", cycles, err)
	}
}

func BenchmarkStatusReport(b *testing.B) {
	runtime, err := Open(perfConfig(b, b.TempDir()), io.Discard)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = runtime.Close() })
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := runtime.StatusReport(ctx, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRenderMetrics(b *testing.B) {
	report := Report{Accounts: []AccountResult{{
		Account: "0123456789abcdef", Code: "ok",
		Status: syncer.Status{
			Confirmed: 100, Existing: 20, Pending: 3,
			Errors:     map[string]int{"remote_unavailable": 1},
			Exclusions: map[string]int{"media_type_excluded": 2},
		},
	}}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = renderMetrics(report)
	}
}
