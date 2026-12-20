package syncer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func BenchmarkIncrementalPage250(b *testing.B) {
	store := benchStore(b)
	assets := make([]bridge.Asset, 250)
	for i := range assets {
		id := fmt.Sprintf("incremental-%05d", i)
		assets[i] = bridge.Asset{ID: id, Name: id + ".jpg", MIME: "image/jpeg", Kind: "IMAGE", Size: 100, SHA1: "sha"}
	}
	since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := store.db.Exec(`INSERT INTO rules(account_id,scope,album_id,active,generation)
		VALUES('account','library','',1,1);
		INSERT INTO incremental(account_id,active,since,started_at)
		VALUES('account',1,?,?)`, since, since); err != nil {
		b.Fatal(err)
	}
	e := &Engine{store: store, source: &benchSource{page: bridge.Page{Assets: assets}}, opts: Options{AccountID: "account", Library: true}}
	ctx := context.Background()
	if err := e.incrementalPage(ctx); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := store.db.Exec(`UPDATE incremental SET active=1,cursor='',watermark='',started_at=?,error_code='' WHERE account_id='account';
			DELETE FROM incremental_seen WHERE account_id='account'`, since); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := e.incrementalPage(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
