package syncer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func ingestTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := store.db.Exec("INSERT INTO accounts(id) VALUES('account')"); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestIngestDiscoverBatchWritesPage(t *testing.T) {
	store := ingestTestStore(t)
	e := &Engine{store: store, opts: Options{AccountID: "account"}}
	assets := []bridge.Asset{
		{ID: "asset-1", Name: "one.jpg", MIME: "image/jpeg", Kind: "IMAGE", Size: 10},
		{ID: "asset-2", Name: "two.jpg", MIME: "image/jpeg", Kind: "IMAGE", Size: 20},
	}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ingestBatch(t.Context(), tx, assets); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow("SELECT count(*) FROM assets WHERE account_id='account'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(assets) {
		t.Fatalf("ingested %d assets, want %d", count, len(assets))
	}
	var stored string
	if err := store.db.QueryRow("SELECT metadata FROM assets WHERE account_id='account' AND id='asset-1'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(assets[0])
	if err != nil {
		t.Fatal(err)
	}
	if stored != string(encoded) {
		t.Fatalf("metadata mismatch: %s", stored)
	}
}

func TestIngestDiscoverBatchRejectsMalformedAsset(t *testing.T) {
	store := ingestTestStore(t)
	e := &Engine{store: store, opts: Options{AccountID: "account"}}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	err = e.ingestBatch(context.Background(), tx, []bridge.Asset{{ID: "asset-1", Size: 1}})
	_ = tx.Rollback()
	if err == nil {
		t.Fatal("malformed asset unexpectedly accepted")
	}
}

func TestIngestScopeBatchMarksRepeatedPageShifted(t *testing.T) {
	store := ingestTestStore(t)
	if _, err := store.db.Exec(`INSERT INTO rules(account_id,scope,album_id) VALUES('account','library','')`); err != nil {
		t.Fatal(err)
	}
	e := &Engine{store: store, opts: Options{AccountID: "account"}}
	asset := bridge.Asset{ID: "asset-1", Name: "one.jpg", MIME: "image/jpeg", Kind: "IMAGE", Size: 10}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ingestBatch(t.Context(), tx, []bridge.Asset{asset}); err != nil {
		t.Fatal(err)
	}
	shifted, err := e.ingestScopeBatch(t.Context(), tx, "library", 1, []bridge.Asset{asset, asset})
	if err != nil {
		t.Fatal(err)
	}
	if !shifted {
		t.Fatal("repeated asset was not reported as a shifted page")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
