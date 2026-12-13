package immich_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/immich"
)

func multiPageAssets(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Page int `json:"page"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	next := "null"
	if body.Page == 1 {
		next = `"2"`
	}
	id := fmt.Sprintf("%08d-1111-4111-8111-111111111111", body.Page)
	asset := strings.ReplaceAll(photoJSON, assetID, id)
	_, _ = fmt.Fprintf(w, `{"assets":{"count":1,"items":[%s],"nextPage":%s}}`, asset, next)
}

func TestVersionCachedAcrossAssetsAndAlbum(t *testing.T) {
	var versions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/server/version":
			versions.Add(1)
			_, _ = fmt.Fprint(w, `{"major":3,"minor":0,"patch":0}`)
		case "/api/albums/" + albumID:
			_, _ = fmt.Fprint(w, `{"id":"`+albumID+`","albumName":"Owned","assetCount":1,"shared":false}`)
		case "/api/search/metadata":
			multiPageAssets(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := immich.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	scope := bridge.Scope{Library: true}
	cursor := ""
	for range 2 {
		page, err := c.Assets(t.Context(), scope, cursor)
		if err != nil {
			t.Fatal(err)
		}
		cursor = page.Next
	}
	if _, err := c.Album(t.Context(), albumID); err != nil {
		t.Fatal(err)
	}
	if versions.Load() != 1 {
		t.Fatalf("version re-read per call: %d", versions.Load())
	}
	if _, err := c.Version(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Version(t.Context()); err != nil {
		t.Fatal(err)
	}
	if versions.Load() != 3 {
		t.Fatalf("exported Version must stay live: %d", versions.Load())
	}
}

func TestVersionErrorsAreNeverCached(t *testing.T) {
	var versions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/version" {
			if versions.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"major":3,"minor":0,"patch":0}`)
			return
		}
		if r.URL.Path == "/api/search/metadata" {
			multiPageAssets(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c, err := immich.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Assets(t.Context(), bridge.Scope{Library: true}, ""); err == nil {
		t.Fatal("first call unexpectedly succeeded")
	}
	if _, err := c.Assets(t.Context(), bridge.Scope{Library: true}, ""); err != nil {
		t.Fatalf("version error was cached: %v", err)
	}
	if versions.Load() != 2 {
		t.Fatalf("unexpected version reads: %d", versions.Load())
	}
}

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
