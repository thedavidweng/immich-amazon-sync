package amazon_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

const folderJSON = `{"id":"folder-a","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a","name":"Immich"}`

func folderHarness(root, children, created string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes":
			_, _ = fmt.Fprint(w, `{"data":[`+rootJSON+`],"count":1}`)
		case "/nodes/root-account-a/children":
			_, _ = fmt.Fprint(w, `{"data":[`+children+`],"count":`+fmt.Sprint(strings.Count(children, `"id"`))+`}`)
		case "/nodes/folder-a", "/nodes/folder-b":
			_, _ = fmt.Fprint(w, folderJSON)
		case "/nodes/new-folder":
			_, _ = fmt.Fprint(w, strings.ReplaceAll(folderJSON, `"folder-a"`, `"new-folder"`))
		default:
			if r.Method == http.MethodPost && r.URL.Path == "/nodes" {
				_, _ = fmt.Fprint(w, created)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestEnsureFolderAdoptsTheSingleOwnedMatch(t *testing.T) {
	c := newClient(t, aphotos.RegionUS, folderHarness(rootJSON, folderJSON, ""))
	id, err := c.EnsureFolder(t.Context(), "Immich")
	if err != nil || id != "folder-a" {
		t.Fatalf("resolve = %q, %v", id, err)
	}
}

func TestEnsureFolderVerifiesAnExplicitID(t *testing.T) {
	c := newClient(t, aphotos.RegionUS, folderHarness(rootJSON, "", ""))
	id, err := c.EnsureFolder(t.Context(), "id:folder-a")
	if err != nil || id != "folder-a" {
		t.Fatalf("resolve = %q, %v", id, err)
	}
}

func TestEnsureFolderCreatesWhenAbsent(t *testing.T) {
	var posts atomic.Int32
	c := newClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes":
			if r.Method == http.MethodPost {
				posts.Add(1)
				_, _ = fmt.Fprint(w, `{"id":"new-folder","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a","name":"Immich"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"data":[`+rootJSON+`],"count":1}`)
		case "/nodes/root-account-a/children":
			_, _ = fmt.Fprint(w, `{"data":[],"count":0}`)
		case "/nodes/new-folder":
			_, _ = fmt.Fprint(w, `{"id":"new-folder","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a","name":"Immich"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	id, err := c.EnsureFolder(t.Context(), "Immich")
	if err != nil || id != "new-folder" || posts.Load() != 1 {
		t.Fatalf("create = %q, %v (%d)", id, err, posts.Load())
	}
}

func TestEnsureFolderRefusesNameCollisions(t *testing.T) {
	dup := folderJSON + `,{"id":"folder-b","kind":"FOLDER","status":"AVAILABLE","ownerId":"account-a","name":"Immich"}`
	var posts atomic.Int32
	c := newClient(t, aphotos.RegionUS, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		folderHarness(rootJSON, dup, "")(w, r)
	})
	_, err := c.EnsureFolder(t.Context(), "Immich")
	var remote *bridge.Error
	if !errors.As(err, &remote) || remote.Code != bridge.Unconfirmed || posts.Load() != 0 {
		t.Fatalf("collision adopted: %v (%d)", err, posts.Load())
	}
}
