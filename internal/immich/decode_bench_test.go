package immich_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
	"github.com/thedavidweng/immich-amazon-sync/internal/immich"
)

func benchmarkMultiPageAssets(w http.ResponseWriter, r *http.Request, page1, page2 []byte) {
	var body [128]byte
	n := 0
	for {
		m, err := r.Body.Read(body[n:])
		n += m
		if err == io.EOF {
			break
		}
		if err != nil || n == len(body) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if bytes.Contains(body[:n], []byte(`"page":2`)) {
		_, _ = w.Write(page2)
		return
	}
	_, _ = w.Write(page1)
}

func benchmarkAssetPage(page int, next string) []byte {
	id := fmt.Sprintf("%08d-1111-4111-8111-111111111111", page)
	asset := strings.ReplaceAll(photoJSON, assetID, id)
	return []byte(fmt.Sprintf(`{"assets":{"count":1,"items":[%s],"nextPage":%s}}`, asset, next))
}

func BenchmarkImmichAssetsMultiPage(b *testing.B) {
	var versions atomic.Int32
	page1 := benchmarkAssetPage(1, `"2"`)
	page2 := benchmarkAssetPage(2, "null")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/version" {
			versions.Add(1)
			_, _ = fmt.Fprint(w, `{"major":3,"minor":0,"patch":0}`)
			return
		}
		benchmarkMultiPageAssets(w, r, page1, page2)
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

func BenchmarkImmichDecodePage250(b *testing.B) {
	var body strings.Builder
	body.Grow(160 * 1024)
	body.WriteString(`{"assets":{"count":250,"items":[`)
	for i := range 250 {
		if i != 0 {
			body.WriteByte(',')
		}
		id := fmt.Sprintf("%08x-1111-4111-8111-111111111111", i)
		asset := strings.ReplaceAll(photoJSON, assetID, id)
		library := fmt.Sprintf("%08x-2222-4222-8222-222222222222", i)
		if i%2 != 0 {
			asset = strings.Replace(asset, `"libraryId":null`, `"libraryId":"`+library+`"`, 1)
		}
		tag := `"tags":[{"id":"` + library + `","name":"tag","value":"tag"}],`
		asset = strings.Replace(asset, `"livePhotoVideoId"`, tag+`"livePhotoVideoId"`, 1)
		body.WriteString(asset)
	}
	body.WriteString(`],"nextPage":null}}`)
	pageJSON := []byte(body.String())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/version" {
			_, _ = fmt.Fprint(w, `{"major":3,"minor":0,"patch":0}`)
			return
		}
		_, _ = w.Write(pageJSON)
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
		page, err := c.Assets(b.Context(), scope, "")
		if err != nil {
			b.Fatal(err)
		}
		if len(page.Assets) != 250 || page.Next != "" {
			b.Fatalf("decoded page: %d assets, next %q", len(page.Assets), page.Next)
		}
	}
}
