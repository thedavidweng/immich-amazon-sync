package service

import (
	"context"
	"io"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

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
