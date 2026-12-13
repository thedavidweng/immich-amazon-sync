package syncer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type benchSource struct {
	bridge.Source
	page bridge.Page
}

func (s *benchSource) Assets(context.Context, bridge.Scope, string) (bridge.Page, error) {
	return s.page, nil
}

func benchStore(b *testing.B) *Store {
	b.Helper()
	store, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := store.Close(); err != nil {
			b.Fatal(err)
		}
	})
	if _, err := store.db.Exec("INSERT INTO accounts(id) VALUES('account')"); err != nil {
		b.Fatal(err)
	}
	return store
}

func seedBenchAssets(b *testing.B, store *Store, count int) {
	b.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO assets(account_id,id,metadata,state,md5,sha1,size,node_id,favorite)
		VALUES('account',?,?,?,?,?,?,?,1)`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range count {
		id := fmt.Sprintf("asset-%05d", i)
		if _, err := stmt.Exec(id, `{"id":"`+id+`"}`, "confirmed", fmt.Sprintf("md5-%05d", i), "sha", int64(100+i), fmt.Sprintf("node-%05d", i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(stmt.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkLookupByMD5Size10k(b *testing.B) {
	store := benchStore(b)
	seedBenchAssets(b, store, 10000)
	ctx := context.Background()
	query := `SELECT node_id FROM assets WHERE account_id='account' AND md5='md5-09999' AND size=10099
		AND state IN ('confirmed','existing','running','unconfirmed') AND node_id!='' LIMIT 1`
	b.ResetTimer()
	for range b.N {
		var node string
		if err := store.db.QueryRowContext(ctx, query).Scan(&node); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFavoriteEligible10k(b *testing.B) {
	store := benchStore(b)
	seedBenchAssets(b, store, 10000)
	if _, err := store.db.Exec(`INSERT INTO favorites(account_id,node_id,desired,state)
		VALUES('account','node-09999',1,'pending')`); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	query := `SELECT count(*) FROM favorites WHERE account_id='account' AND state IN ('pending','failed','uncertain')
		AND EXISTS(SELECT 1 FROM assets a WHERE a.account_id=favorites.account_id
		AND a.node_id=favorites.node_id AND a.state IN ('confirmed','existing'))`
	b.ResetTimer()
	for range b.N {
		var count int
		if err := store.db.QueryRowContext(ctx, query).Scan(&count); err != nil || count != 1 {
			b.Fatal(count, err)
		}
	}
}

func BenchmarkPlanMembers10k(b *testing.B) {
	store := benchStore(b)
	if _, err := store.db.Exec(`INSERT INTO rules(account_id,scope,album_id) VALUES('account','album:scope','album');
		INSERT INTO albums(account_id,scope) VALUES('account','album:scope')`); err != nil {
		b.Fatal(err)
	}
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO memberships(account_id,scope,node_id,owned,state)
		VALUES('account','album:scope',?,1,'present')`)
	if err != nil {
		b.Fatal(err)
	}
	desired := make([]string, 10000)
	actual := make(map[string]bool, 10000)
	for i := range desired {
		id := fmt.Sprintf("node-%05d", i)
		desired[i], actual[id] = id, true
		if _, err := stmt.Exec(id); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(stmt.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
	e := &Engine{store: store, opts: Options{AccountID: "account"}}
	j := &albumJob{scope: "album:scope", generation: 1, baseline: len(desired), complete: true}
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		if err := e.planMembers(ctx, j, desired, actual); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScanPage250(b *testing.B) {
	store := benchStore(b)
	assets := make([]bridge.Asset, 250)
	for i := range assets {
		id := fmt.Sprintf("scan-%05d", i)
		assets[i] = bridge.Asset{ID: id, Name: id + ".jpg", MIME: "image/jpeg", Kind: "IMAGE", Size: 100, SHA1: "sha"}
	}
	if _, err := store.db.Exec(`INSERT INTO rules(account_id,scope,album_id,active,generation,expected)
		VALUES('account','library','',1,1,250)`); err != nil {
		b.Fatal(err)
	}
	e := &Engine{store: store, source: &benchSource{page: bridge.Page{Assets: assets}}, opts: Options{AccountID: "account"}}
	ctx := context.Background()
	more, err := e.scanPage(ctx)
	if err != nil || !more {
		b.Fatal(more, err)
	}
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := store.db.Exec("UPDATE rules SET complete=0,cursor='' WHERE account_id='account' AND scope='library'"); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		more, err := e.scanPage(ctx)
		if err != nil || !more {
			b.Fatal(more, err)
		}
	}
}
