package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"testing"
)

func seedXferBenchQueue(b *testing.B, store *Store, count int) {
	b.Helper()
	if _, err := store.db.Exec(`INSERT INTO rules(account_id,scope,album_id,active,generation,expected)
		VALUES('account','library','',1,1,-1)`); err != nil {
		b.Fatal(err)
	}
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	assets, err := tx.Prepare(`INSERT INTO assets(account_id,id,metadata,state,md5,sha1,size)
		VALUES('account',?,?,'pending',?,?,?)`)
	if err != nil {
		b.Fatal(err)
	}
	membership, err := tx.Prepare(`INSERT INTO scope_assets(account_id,scope,asset_id,generation)
		VALUES('account','library',?,1)`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range count {
		id := fmt.Sprintf("xfer-%05d", i)
		meta := `{"id":"` + id + `","name":"` + id + `.jpg","mime":"image/jpeg","kind":"IMAGE"}`
		if _, err := assets.Exec(id, meta, fmt.Sprintf("md5-%05d", i), "sha", int64(100+i)); err != nil {
			b.Fatal(err)
		}
		if _, err := membership.Exec(id); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(assets.Close(), membership.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
}

func xferBenchEngine(store *Store) *Engine {
	return &Engine{store: store, opts: Options{AccountID: "account", MaxAttempts: 5,
		Now: time.Now, BytesPerSecond: 0,
		Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))}}
}

// One drain dispatches up to 64 jobs; this measures the queue selection cost
// of a full drain against a 10k-row eligible backlog.
func BenchmarkDrainSelection10k(b *testing.B) {
	store := benchStore(b)
	seedXferBenchQueue(b, store, 10000)
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		// One rep is one drain: a fresh engine boundary so the drain-local
		// snapshot is selected exactly once, then popped for every dispatch.
		e := xferBenchEngine(store)
		attempted := make(map[string]bool, 64)
		for range 64 {
			j, err := e.nextJob(ctx, attempted)
			if err != nil {
				b.Fatal(err)
			}
			if j == nil {
				break
			}
		}
		xferDrains.Delete(e)
	}
}

// One drain logs one outcome line per job; this measures the logging cost of
// a full 64-job drain against a 10k-row ledger.
func BenchmarkTransferLog64(b *testing.B) {
	store := benchStore(b)
	seedXferBenchQueue(b, store, 10000)
	e := xferBenchEngine(store)
	ctx := context.Background()
	j := &job{id: "xfer-00000", state: "confirmed"}
	started := time.Now()
	b.ResetTimer()
	for range b.N {
		for range 64 {
			e.logJob(ctx, j, started, nil)
		}
	}
}
