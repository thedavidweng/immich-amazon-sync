package service

import (
	"context"
	"io"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

func TestStatusReportReloadsCachedLocalEngine(t *testing.T) {
	cfg := perfConfig(t, t.TempDir())
	cfg.BytesPerSecond = 1024
	runtime, err := Open(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	report, err := runtime.StatusReport(t.Context(), "")
	if err != nil || report.Accounts[0].Status.BytesPerSecond != 1024 {
		t.Fatalf("initial report: %+v %v", report, err)
	}
	reloaded := cfg
	reloaded.BytesPerSecond = 2048
	if err := runtime.Reload(reloaded); err != nil {
		t.Fatal(err)
	}
	report, err = runtime.StatusReport(t.Context(), "")
	if err != nil || report.Accounts[0].Status.BytesPerSecond != 2048 {
		t.Fatalf("reloaded report: %+v %v", report, err)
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
		writeMetrics(io.Discard, report)
	}
}
