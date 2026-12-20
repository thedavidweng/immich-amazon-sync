package immich_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/immich"
)

func BenchmarkImmichAssetsMultiPage(b *testing.B) {
	var versions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/version" {
			versions.Add(1)
			_, _ = fmt.Fprint(w, `{"major":3,"minor":0,"patch":0}`)
			return
		}
		multiPageAssets(w, r)
	}))
	b.Cleanup(srv.Close)
	c, err := immich.New(srv.URL, "secret")
	if err != nil {
		b.Fatal(err)
	}
	scope := bridge.Scope{Library: true}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cursor := ""
		for {
			page, err := c.Assets(b.Context(), scope, cursor)
			if err != nil {
				b.Fatal(err)
			}
			cursor = page.Next
			if cursor == "" {
				break
			}
		}
	}
	b.StopTimer()
	if versions.Load() != 1 {
		b.Fatalf("version re-read per page: %d", versions.Load())
	}
}
