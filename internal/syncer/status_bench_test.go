package syncer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type statusBenchTarget struct {
	bridge.Target
}

func seedStatusBenchAssets(b *testing.B, store *Store, count int) {
	b.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO assets(account_id,id,metadata,state,md5,sha1,size,node_id,favorite,error_code,exclusion)
		VALUES('account',?,?,?,?,?,?,?,1,'',?)`)
	if err != nil {
		b.Fatal(err)
	}
	states := []string{"confirmed", "confirmed", "confirmed", "existing", "pending", "failed", "unconfirmed", "skipped"}
	for i := range count {
		id := fmt.Sprintf("asset-%05d", i)
		state := states[i%len(states)]
		exclusion := ""
		if state == "skipped" {
			exclusion = "media_type_excluded"
		}
		if _, err := stmt.Exec(id, `{"id":"`+id+`"}`, state, fmt.Sprintf("md5-%05d", i), "sha",
			int64(100+i), fmt.Sprintf("node-%05d", i), exclusion); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(stmt.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkStatusReport10k(b *testing.B) {
	store := benchStore(b)
	seedStatusBenchAssets(b, store, 10000)
	engine, err := New(store, &benchSource{}, statusBenchTarget{}, Options{AccountID: "account", Library: true})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	if _, err := engine.Status(ctx); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := engine.Status(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
