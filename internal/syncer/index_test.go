package syncer_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

// The eligibility probe runs per queued Asset; without an asset-keyed index it
// scans every scope membership and the dispatch loop becomes quadratic.
func TestEligibilityProbesUseAssetIndexes(t *testing.T) {
	dir := t.TempDir()
	store, err := syncer.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "sync.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"scope_assets", "signals"} {
		rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT 1 FROM ` + table + ` WHERE account_id='a' AND asset_id='x'`)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail)
		}
		rows.Close()
		if !strings.Contains(plan.String(), "asset_id=?") {
			t.Errorf("%s asset probe is not indexed: %s", table, plan.String())
		}
	}
}
