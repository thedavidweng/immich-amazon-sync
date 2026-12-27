package syncer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// reconcileBenchTarget is an in-memory target with a small deterministic
// latency per remote call, so wall-clock benchmarks measure the caller's
// serialization rather than scheduler noise.
type reconcileBenchTarget struct {
	bridge.Target
	mu      sync.Mutex
	latency time.Duration
	members map[string]bool
	favs    map[string]bool
	trashed int
}

func (t *reconcileBenchTarget) pause() {
	if t.latency > 0 {
		time.Sleep(t.latency)
	}
}

func (t *reconcileBenchTarget) AlbumMembers(context.Context, string) ([]string, error) {
	t.pause()
	t.mu.Lock()
	defer t.mu.Unlock()
	members := make([]string, 0, len(t.members))
	for id := range t.members {
		members = append(members, id)
	}
	slices.Sort(members)
	return members, nil
}

func (t *reconcileBenchTarget) AddMembers(_ context.Context, _ string, nodes []string) error {
	t.pause()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range nodes {
		t.members[id] = true
	}
	return nil
}

func (t *reconcileBenchTarget) RemoveMembers(_ context.Context, _ string, nodes []string) error {
	t.pause()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range nodes {
		delete(t.members, id)
	}
	return nil
}

func (t *reconcileBenchTarget) ReadFavorite(_ context.Context, _ bridge.Content, id string) (bool, error) {
	t.pause()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.favs[id], nil
}

func (t *reconcileBenchTarget) SetFavorite(_ context.Context, _ bridge.Content, id string, favorite bool) error {
	t.pause()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.favs[id] = favorite
	return nil
}

func (t *reconcileBenchTarget) Trash(_ context.Context, _ bridge.Content, _ string) error {
	t.pause()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.trashed++
	return nil
}

func reconcileBenchEngine(store *Store, target *reconcileBenchTarget) *Engine {
	return &Engine{store: store, target: target,
		opts: Options{AccountID: "account", Now: time.Now, MaxAttempts: 5}}
}

func BenchmarkApplyMembers200(b *testing.B) {
	store := benchStore(b)
	const count = 200
	if _, err := store.db.Exec(`INSERT INTO rules(account_id,scope,album_id) VALUES('account','album:scope','album');
		INSERT INTO albums(account_id,scope) VALUES('account','album:scope')`); err != nil {
		b.Fatal(err)
	}
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO memberships(account_id,scope,node_id,owned,state)
		VALUES('account','album:scope',?,1,'add')`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range count {
		if _, err := stmt.Exec(fmt.Sprintf("node-%05d", i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(stmt.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
	target := &reconcileBenchTarget{latency: time.Millisecond, members: map[string]bool{}}
	e := reconcileBenchEngine(store, target)
	j := &albumJob{scope: "album:scope", target: "album", generation: 1, baseline: count, complete: true}
	actual := map[string]bool{}
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := store.db.Exec(`UPDATE memberships SET state='add',error_code=''`); err != nil {
			b.Fatal(err)
		}
		target.mu.Lock()
		target.members = map[string]bool{}
		target.mu.Unlock()
		b.StartTimer()
		if err := e.applyMembers(ctx, j, actual); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSweepFavorites64(b *testing.B) {
	store := benchStore(b)
	const count = 64
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	assetStmt, err := tx.Prepare(`INSERT INTO assets(account_id,id,metadata,state,md5,sha1,size,node_id,favorite)
		VALUES('account',?,?,?,?,?,?,?,1)`)
	if err != nil {
		b.Fatal(err)
	}
	favStmt, err := tx.Prepare(`INSERT INTO favorites(account_id,node_id,desired,state)
		VALUES('account',?,1,'pending')`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range count {
		id := fmt.Sprintf("node-%05d", i)
		asset := fmt.Sprintf("asset-%05d", i)
		if _, err := assetStmt.Exec(asset, `{"id":"`+asset+`","name":"`+asset+`.jpg","mimeType":"image/jpeg"}`,
			"confirmed", fmt.Sprintf("md5-%05d", i), "sha", int64(100+i), id); err != nil {
			b.Fatal(err)
		}
		if _, err := favStmt.Exec(id); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(assetStmt.Close(), favStmt.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
	target := &reconcileBenchTarget{latency: time.Millisecond, favs: map[string]bool{}}
	e := reconcileBenchEngine(store, target)
	e.opts.Favorites = "mirror"
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := store.db.Exec(`UPDATE favorites SET state='pending',applied=0,observed=0,
			attempts=0,next_at=0,error_code=''`); err != nil {
			b.Fatal(err)
		}
		target.mu.Lock()
		target.favs = map[string]bool{}
		target.mu.Unlock()
		b.StartTimer()
		if err := e.sweepFavorites(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSweepDeletions64(b *testing.B) {
	store := benchStore(b)
	const count = 64
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO assets(account_id,id,metadata,state,prior_state,md5,sha1,size,node_id)
		VALUES('account',?,?,?,?,?,?,?,?)`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range count {
		id := fmt.Sprintf("trash-%05d", i)
		if _, err := stmt.Exec(id, `{"id":"`+id+`","name":"`+id+`.jpg","mime":"image/jpeg"}`,
			"delete_pending", "confirmed", fmt.Sprintf("md5-%05d", i), "sha", int64(100+i), fmt.Sprintf("node-%05d", i)); err != nil {
			b.Fatal(err)
		}
	}
	for i := range count * 9 {
		id := fmt.Sprintf("keep-%05d", i)
		if _, err := stmt.Exec(id, `{"id":"`+id+`","name":"`+id+`.jpg","mime":"image/jpeg"}`,
			"confirmed", "", fmt.Sprintf("keep-md5-%05d", i), "sha", int64(100+i), fmt.Sprintf("keep-node-%05d", i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(stmt.Close(), tx.Commit()); err != nil {
		b.Fatal(err)
	}
	target := &reconcileBenchTarget{latency: time.Millisecond}
	e := reconcileBenchEngine(store, target)
	e.opts.Deletions = true
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := store.db.Exec(`UPDATE assets SET state='delete_pending',prior_state='confirmed',
			error_code='',attempts=0,next_at=0 WHERE id LIKE 'trash-%'`); err != nil {
			b.Fatal(err)
		}
		target.mu.Lock()
		target.trashed = 0
		target.mu.Unlock()
		b.StartTimer()
		if err := e.sweepDeletions(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

type reconcileBatchFailureTarget struct {
	bridge.Target
	mu      sync.Mutex
	members map[string]bool
}

func (t *reconcileBatchFailureTarget) AddMembers(_ context.Context, _ string, nodes []string) error {
	if slices.Contains(nodes, "bad") {
		return &bridge.Error{Code: bridge.Permission}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range nodes {
		t.members[id] = true
	}
	return nil
}

func (t *reconcileBatchFailureTarget) RemoveMembers(_ context.Context, _ string, nodes []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range nodes {
		delete(t.members, id)
	}
	return nil
}

func (t *reconcileBatchFailureTarget) AlbumMembers(context.Context, string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.members))
	for id := range t.members {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

func TestBatchMemberFailureFallsBackToPerRowAttribution(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.db.Exec(`INSERT INTO accounts(id) VALUES('account');
		INSERT INTO rules(account_id,scope,album_id) VALUES('account','album:scope','album');
		INSERT INTO albums(account_id,scope) VALUES('account','album:scope')`); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		id := fmt.Sprintf("good-%d", i)
		if i == 2 {
			id = "bad"
		}
		if _, err := store.db.Exec(`INSERT INTO memberships(account_id,scope,node_id,owned,state)
			VALUES('account','album:scope',?,1,'add')`, id); err != nil {
			t.Fatal(err)
		}
	}
	target := &reconcileBatchFailureTarget{members: map[string]bool{}}
	e := &Engine{store: store, target: target,
		opts: Options{AccountID: "account", Now: time.Now, MaxAttempts: 5}}
	j := &albumJob{scope: "album:scope", target: "album", generation: 1, baseline: 4, complete: true}
	err = e.applyMembers(context.Background(), j, map[string]bool{})
	if err == nil || err.Error() != bridge.Permission {
		t.Fatalf("apply error=%v", err)
	}
	rows, err := store.db.Query(`SELECT node_id,state,error_code FROM memberships ORDER BY node_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	states := map[string][2]string{}
	for rows.Next() {
		var id, state, code string
		if err := rows.Scan(&id, &state, &code); err != nil {
			t.Fatal(err)
		}
		states[id] = [2]string{state, code}
	}
	for i := range 4 {
		id := fmt.Sprintf("good-%d", i)
		if i == 2 {
			continue
		}
		if states[id] != [2]string{"present", ""} {
			t.Fatalf("%s state=%v all=%v", id, states[id], states)
		}
	}
	if states["bad"][0] != "unconfirmed_add" || states["bad"][1] != bridge.Permission {
		t.Fatalf("bad attribution=%v all=%v", states["bad"], states)
	}
}

type favoriteReadFailureTarget struct {
	*reconcileBenchTarget
}

func (t *favoriteReadFailureTarget) ReadFavorite(context.Context, bridge.Content, string) (bool, error) {
	return false, &bridge.Error{Code: bridge.Protocol}
}

func TestFavoriteFailurePreservesOwnershipEvidence(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.db.Exec(`INSERT INTO accounts(id) VALUES('account');
		INSERT INTO assets(account_id,id,metadata,state,md5,sha1,size,node_id,favorite)
		VALUES('account','asset','{"id":"asset","name":"asset.jpg","mime":"image/jpeg"}',
			'confirmed','md5','sha',100,'node',0);
		INSERT INTO favorites(account_id,node_id,desired,applied,observed,state)
		VALUES('account','node',0,1,1,'pending')`); err != nil {
		t.Fatal(err)
	}
	target := &favoriteReadFailureTarget{&reconcileBenchTarget{favs: map[string]bool{}}}
	e := &Engine{store: store, target: target,
		opts: Options{AccountID: "account", Now: time.Now, MaxAttempts: 5, Favorites: "mirror"}}
	if err := e.sweepFavorites(context.Background()); err == nil || err.Error() != bridge.Protocol {
		t.Fatalf("sweep error=%v", err)
	}
	var applied, observed int
	var state, code string
	if err := store.db.QueryRow(`SELECT applied,observed,state,error_code FROM favorites
		WHERE account_id='account' AND node_id='node'`).Scan(&applied, &observed, &state, &code); err != nil {
		t.Fatal(err)
	}
	if applied != 1 || observed != 1 {
		t.Fatalf("ownership evidence applied=%d observed=%d state=%s code=%s", applied, observed, state, code)
	}
	if state != favoriteFailed || code != bridge.Protocol {
		t.Fatalf("failure state=%s code=%s", state, code)
	}
}
