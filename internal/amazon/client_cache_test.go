package amazon_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/amazon"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func cacheTestHandler(roots, parentReads *atomic.Int32) func(http.ResponseWriter, *http.Request) {
	folder := `{"id":"folder-a","name":"folder","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a"}`
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes" && r.URL.Query().Get("filters") == "isRoot:true":
			roots.Add(1)
			_, _ = fmt.Fprint(w, `{"data":[`+rootJSON+`],"count":1}`)
		case r.URL.Path == "/nodes/node-a":
			_, _ = fmt.Fprint(w, nodeJSON)
		case r.URL.Path == "/nodes/folder-a":
			parentReads.Add(1)
			_, _ = fmt.Fprint(w, folder)
		case r.URL.Path == "/nodes":
			_, _ = fmt.Fprint(w, `{"data":[],"count":0}`)
		default:
			http.NotFound(w, r)
		}
	}
}

func TestRootAndParentCacheSkipRepeatedLiveReads(t *testing.T) {
	var roots, parentReads atomic.Int32
	c := newClient(t, aphotos.RegionUS, cacheTestHandler(&roots, &parentReads))
	content := bridge.Content{Size: 3, MD5: "900150983cd24fb0d6963f7d28e17f72", ParentID: "folder-a"}
	for range 3 {
		if _, err := c.Find(t.Context(), content); err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetNode(t.Context(), "node-a"); err != nil {
			t.Fatal(err)
		}
	}
	if roots.Load() != 1 || parentReads.Load() != 1 {
		t.Fatalf("cache bypassed: roots=%d parentReads=%d", roots.Load(), parentReads.Load())
	}
}

func TestProbeStaysLiveAndRefreshesRootCache(t *testing.T) {
	var roots, parentReads atomic.Int32
	c := newClient(t, aphotos.RegionUS, cacheTestHandler(&roots, &parentReads))
	for range 2 {
		if _, err := c.Probe(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if roots.Load() != 2 {
		t.Fatalf("probe served from cache: roots=%d", roots.Load())
	}
	if _, err := c.GetNode(t.Context(), "node-a"); err != nil {
		t.Fatal(err)
	}
	if roots.Load() != 2 {
		t.Fatalf("cached root not reused after probe: roots=%d", roots.Load())
	}
}

func TestRootErrorsAreNeverCached(t *testing.T) {
	var calls atomic.Int32
	c := newClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes" && r.URL.Query().Get("filters") == "isRoot:true" {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"data":[`+rootJSON+`],"count":1}`)
			return
		}
		_, _ = fmt.Fprint(w, nodeJSON)
	})
	if _, err := c.GetNode(t.Context(), "node-a"); err == nil {
		t.Fatal("first read unexpectedly succeeded")
	}
	if _, err := c.GetNode(t.Context(), "node-a"); err != nil {
		t.Fatalf("error was cached: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("unexpected root reads: %d", calls.Load())
	}
}

func TestParentVerificationFailureIsNeverCached(t *testing.T) {
	var parentReads atomic.Int32
	folder := `{"id":"folder-a","name":"folder","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a"}`
	foreign := strings.ReplaceAll(folder, `"ownerId":"account-a"`, `"ownerId":"other-account"`)
	c := newClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes" && r.URL.Query().Get("filters") == "isRoot:true":
			_, _ = fmt.Fprint(w, `{"data":[`+rootJSON+`],"count":1}`)
		case r.URL.Path == "/nodes/folder-a":
			if parentReads.Add(1) == 1 {
				_, _ = fmt.Fprint(w, foreign)
			} else {
				_, _ = fmt.Fprint(w, folder)
			}
		case r.URL.Path == "/nodes":
			_, _ = fmt.Fprint(w, `{"data":[],"count":0}`)
		default:
			http.NotFound(w, r)
		}
	})
	content := bridge.Content{Size: 3, MD5: "900150983cd24fb0d6963f7d28e17f72", ParentID: "folder-a"}
	if _, err := c.Find(t.Context(), content); err == nil {
		t.Fatal("foreign parent verified")
	}
	if _, err := c.Find(t.Context(), content); err != nil {
		t.Fatalf("unverified parent was cached: %v", err)
	}
	if parentReads.Load() != 2 {
		t.Fatalf("unexpected parent reads: %d", parentReads.Load())
	}
}

func BenchmarkAmazonMediaCachedRoot(b *testing.B) {
	var roots, parentReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(cacheTestHandler(&roots, &parentReads)))
	b.Cleanup(srv.Close)
	rc, err := aphotos.ResolveRegion(aphotos.RegionUS)
	if err != nil {
		b.Fatal(err)
	}
	cookies := map[string]string{}
	for _, key := range rc.RequiredCookies {
		cookies[key] = "test-secret"
	}
	sdk, err := aphotos.NewClient(aphotos.Options{
		Region: aphotos.RegionUS, Cookies: cookies, DriveURL: srv.URL, UploadURL: srv.URL + "/upload",
		DisableRetries: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sdk.Close() })
	c, err := amazon.NewWithClient(sdk)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := c.GetNode(b.Context(), "node-a"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := c.GetNode(b.Context(), "node-a"); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if roots.Load() != 1 {
		b.Fatalf("root re-read per operation: %d", roots.Load())
	}
}
