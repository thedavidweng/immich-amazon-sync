package amazon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

const cacheRootJSON = `{"id":"root-account-a","isRoot":true,"kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a"}`

const cacheNodeJSON = `{"id":"node-a","name":"photo.jpg","kind":"FILE","status":"AVAILABLE",
	"parents":["root-account-a"],"ownerId":"account-a",
	"contentProperties":{"md5":"900150983cd24fb0d6963f7d28e17f72","size":3}}`

func newCacheClient(tb testing.TB, region aphotos.Region, handler http.HandlerFunc) *Client {
	tb.Helper()
	srv := httptest.NewServer(handler)
	tb.Cleanup(srv.Close)
	rc, err := aphotos.ResolveRegion(region)
	if err != nil {
		tb.Fatal(err)
	}
	cookies := map[string]string{}
	for _, key := range rc.RequiredCookies {
		cookies[key] = "test-secret"
	}
	sdk, err := aphotos.NewClient(aphotos.Options{
		Region: region, Cookies: cookies, DriveURL: srv.URL, UploadURL: srv.URL + "/upload",
		DisableRetries: true,
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := sdk.Close(); err != nil {
			tb.Error(err)
		}
	})
	c, err := NewWithClient(sdk)
	if err != nil {
		tb.Fatal(err)
	}
	return c
}

func cacheTestHandler(roots, parentReads *atomic.Int32) func(http.ResponseWriter, *http.Request) {
	folder := []byte(`{"id":"folder-a","name":"folder","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a"}`)
	root := []byte(`{"data":[` + cacheRootJSON + `],"count":1}`)
	node := []byte(cacheNodeJSON)
	empty := []byte(`{"data":[],"count":0}`)
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes" && strings.Contains(r.URL.RawQuery, "isRoot%3Atrue"):
			roots.Add(1)
			_, _ = w.Write(root)
		case r.URL.Path == "/nodes/node-a":
			_, _ = w.Write(node)
		case r.URL.Path == "/nodes/folder-a":
			parentReads.Add(1)
			_, _ = w.Write(folder)
		case r.URL.Path == "/nodes":
			_, _ = w.Write(empty)
		default:
			http.NotFound(w, r)
		}
	}
}

func TestRootAndParentCacheSkipRepeatedLiveReads(t *testing.T) {
	var roots, parentReads atomic.Int32
	c := newCacheClient(t, aphotos.RegionUS, cacheTestHandler(&roots, &parentReads))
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
	c := newCacheClient(t, aphotos.RegionUS, cacheTestHandler(&roots, &parentReads))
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
	c := newCacheClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes" && r.URL.Query().Get("filters") == "isRoot:true" {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"data":[`+cacheRootJSON+`],"count":1}`)
			return
		}
		_, _ = fmt.Fprint(w, cacheNodeJSON)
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
	c := newCacheClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes" && r.URL.Query().Get("filters") == "isRoot:true":
			_, _ = fmt.Fprint(w, `{"data":[`+cacheRootJSON+`],"count":1}`)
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

func TestReconcileVerifyMembersReadsRepeatedIDsOnce(t *testing.T) {
	var reads atomic.Int32
	c := newCacheClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes" && strings.Contains(r.URL.RawQuery, "isRoot%3Atrue"):
			_, _ = fmt.Fprint(w, `{"data":[`+cacheRootJSON+`],"count":1}`)
		case r.URL.Path == "/nodes/node-a":
			reads.Add(1)
			_, _ = fmt.Fprint(w, cacheNodeJSON)
		default:
			http.NotFound(w, r)
		}
	})
	if err := c.reconcileVerifyMembers(t.Context(), []string{"node-a", "node-a", "node-a"}); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 1 {
		t.Fatalf("repeated member reads = %d, want 1", reads.Load())
	}
}

func TestParseFavoriteSettingsPreservesExactFavoriteKey(t *testing.T) {
	tests := map[string]struct {
		raw             string
		settings, field bool
		value           bool
		wantErr         bool
	}{
		"exact":                   {raw: `{"settings":{"favorite":true}}`, settings: true, field: true, value: true},
		"wrong-case-field":        {raw: `{"settings":{"Favorite":true}}`, settings: true},
		"wrong-case-root":         {raw: `{"Settings":{"favorite":true}}`, settings: true, field: true, value: true},
		"delimiter-root":          {raw: `{"set_tings":{"favorite":true}}`},
		"missing-field":           {raw: `{"settings":{"hidden":false}}`, settings: true},
		"null-field":              {raw: `{"settings":{"favorite":null}}`, settings: true},
		"null-settings":           {raw: `{"settings":null}`},
		"objects-merge":           {raw: `{"settings":{"favorite":true},"settings":{}}`, settings: true, field: true, value: true},
		"null-resets-merge":       {raw: `{"settings":{"favorite":true},"settings":null,"settings":{}}`, settings: true},
		"duplicate-last-wins":     {raw: `{"settings":{"favorite":true,"favorite":false}}`, settings: true, field: true},
		"null-then-value":         {raw: `{"settings":{"favorite":null,"favorite":true}}`, settings: true, field: true, value: true},
		"favorite-type-error":     {raw: `{"settings":{"favorite":1}}`, wantErr: true},
		"favorite-object-error":   {raw: `{"settings":{"favorite":{"nested":true}}}`, wantErr: true},
		"favorite-array-error":    {raw: `{"settings":{"favorite":[true]}}`, wantErr: true},
		"favorite-error-survives": {raw: `{"settings":{"favorite":1},"settings":{"favorite":true}}`, wantErr: true},
		"settings-type-error":     {raw: `{"settings":true,"settings":{"favorite":true}}`, wantErr: true},
		"settings-array-error":    {raw: `{"settings":[{"favorite":true}],"settings":{"favorite":true}}`, wantErr: true},
		"trailing-data":           {raw: `{"settings":{"favorite":true}} {}`, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			settings, field, value, err := parseFavoriteSettings(&aphotos.Node{Raw: json.RawMessage(tt.raw)})
			if (err != nil) != tt.wantErr || settings != tt.settings || field != tt.field || value != tt.value {
				t.Fatalf("parseFavoriteSettings = %v, %v, %v, %v; want %v, %v, %v, err=%v", settings, field, value, err, tt.settings, tt.field, tt.value, tt.wantErr)
			}
		})
	}
}

func TestRawExplicitSize(t *testing.T) {
	tests := map[string]struct {
		raw  string
		size int64
		ok   bool
	}{
		"number":             {`{"contentProperties":{"size":3}}`, 3, true},
		"numeric-string":     {`{"contentProperties":{"size":"0"}}`, 0, true},
		"escaped-digit":      {`{"contentProperties":{"size":"\u0030"}}`, 0, true},
		"escaped-keys":       {`{"contentPropertie\u0073":{"s\u0069ze":3}}`, 3, true},
		"case-insensitive":   {`{"ContentProperties":{"Size":3}}`, 3, true},
		"delimiter-key":      {`{"content_properties":{"size":3}}`, 0, false},
		"whitespace":         {" \n\t{\"contentProperties\" : { \"size\" : -0 } }\n", 0, true},
		"nested-decoy":       {`{"other":{"contentProperties":{"size":4}},"contentProperties":{"size":3}}`, 3, true},
		"string-decoy":       {`{"other":"{\"contentProperties\":{\"size\":4}}","contentProperties":{"size":3}}`, 3, true},
		"missing":            {`{"contentProperties":{"md5":"x"}}`, 0, false},
		"null":               {`{"contentProperties":{"size":null}}`, 0, false},
		"empty-string":       {`{"contentProperties":{"size":""}}`, 0, false},
		"fraction":           {`{"contentProperties":{"size":3.0}}`, 0, false},
		"exponent":           {`{"contentProperties":{"size":3e0}}`, 0, false},
		"leading-zero":       {`{"contentProperties":{"size":"03"}}`, 0, false},
		"trailing-data":      {`{"contentProperties":{"size":3}} {}`, 0, false},
		"duplicate-null":     {`{"contentProperties":null,"contentProperties":{"size":3}}`, 3, true},
		"duplicate-bad":      {`{"contentProperties":{"size":3},"contentProperties":4}`, 0, false},
		"array-bad":          {`{"contentProperties":[{"size":3}],"contentProperties":{"size":3}}`, 0, false},
		"array-bad-after":    {`{"contentProperties":{"size":3},"contentProperties":[{"size":3}]}`, 0, false},
		"duplicate-size":     {`{"contentProperties":{"size":null,"size":3}}`, 3, true},
		"duplicate-size-bad": {`{"contentProperties":{"size":3,"size":null}}`, 0, false},
		"invalid-utf8":       {"{\"x\":\"\xff\",\"contentProperties\":{\"size\":3}}", 3, true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			size, ok := rawExplicitSize([]byte(tt.raw))
			if size != tt.size || ok != tt.ok {
				t.Fatalf("rawExplicitSize = %d, %v; want %d, %v", size, ok, tt.size, tt.ok)
			}
		})
	}
}

func benchmarkCacheClient(b *testing.B, handler http.HandlerFunc) *Client {
	b.Helper()
	return newCacheClient(b, aphotos.RegionUS, handler)
}

func BenchmarkAmazonMediaCachedRoot(b *testing.B) {
	var roots, parentReads atomic.Int32
	c := benchmarkCacheClient(b, cacheTestHandler(&roots, &parentReads))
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

var benchmarkVerified bridge.Node
var benchmarkFavorite bool

func BenchmarkVerifyMedia(b *testing.B) {
	var node aphotos.Node
	if err := json.Unmarshal([]byte(cacheNodeJSON), &node); err != nil {
		b.Fatal(err)
	}
	root := &aphotos.Node{OwnerID: "account-a"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		verified, err := verifiedMedia(&node, root)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkVerified = verified
	}
}

func BenchmarkFavoriteValue(b *testing.B) {
	node := &aphotos.Node{Raw: json.RawMessage(`{"id":"node-a","settings":{"favorite":true,"hidden":false}}`)}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		value, err := favoriteValue(node)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkFavorite = value
	}
}
