package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type deletionBatchTarget struct {
	bridge.Target
	mu    sync.Mutex
	fail  map[string]error
	calls map[string]int
}

func (t *deletionBatchTarget) Trash(_ context.Context, _ bridge.Content, id string) error {
	t.mu.Lock()
	t.calls[id]++
	t.mu.Unlock()
	return t.fail[id]
}

func TestSweepDeletionsWritesMixedOutcomes(t *testing.T) {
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
	insert := func(id, state, prior, node string) {
		t.Helper()
		metadata, err := json.Marshal(bridge.Asset{ID: id, Name: id + ".jpg", MIME: "image/jpeg", Kind: "IMAGE", Size: 5})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`INSERT INTO assets(account_id,id,metadata,state,prior_state,node_id)
			VALUES('account',?,?,?,?,?)`, id, string(metadata), state, prior, node); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 18 {
		insert(fmt.Sprintf("keep-%02d", i), "confirmed", "", fmt.Sprintf("keep-node-%02d", i))
	}
	insert("success", "delete_pending", "confirmed", "node-success")
	insert("failure", "delete_pending", "confirmed", "node-failure")
	target := &deletionBatchTarget{
		fail:  map[string]error{"node-failure": &bridge.Error{Code: bridge.Unavailable}},
		calls: map[string]int{},
	}
	e := &Engine{store: store, target: target,
		opts: Options{AccountID: "account", Deletions: true, Now: time.Now}}
	before := time.Now().UnixMilli()
	err = e.sweepDeletions(context.Background())
	if err == nil || err.Error() != bridge.Unavailable {
		t.Fatalf("sweep error: %v", err)
	}
	if target.calls["node-success"] != 1 || target.calls["node-failure"] != 1 {
		t.Fatalf("trash calls: %+v", target.calls)
	}
	var state, prior, code string
	var attempts int
	var nextAt int64
	if err := store.db.QueryRow(`SELECT state,prior_state,error_code,attempts,next_at FROM assets
		WHERE account_id='account' AND id='success'`).Scan(&state, &prior, &code, &attempts, &nextAt); err != nil {
		t.Fatal(err)
	}
	if state != "deleted" || prior != "" || code != "" || attempts != 0 || nextAt != 0 {
		t.Fatalf("success row: state=%s prior=%s code=%s attempts=%d next=%d", state, prior, code, attempts, nextAt)
	}
	if err := store.db.QueryRow(`SELECT state,prior_state,error_code,attempts,next_at FROM assets
		WHERE account_id='account' AND id='failure'`).Scan(&state, &prior, &code, &attempts, &nextAt); err != nil {
		t.Fatal(err)
	}
	if state != "delete_pending" || prior != "confirmed" || code != bridge.Unavailable || attempts != 1 || nextAt <= before {
		t.Fatalf("failure row: state=%s prior=%s code=%s attempts=%d next=%d", state, prior, code, attempts, nextAt)
	}
}
