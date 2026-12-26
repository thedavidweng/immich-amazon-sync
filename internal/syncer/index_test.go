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
	explain := func(query string) string {
		t.Helper()
		rows, err := db.Query(`EXPLAIN QUERY PLAN ` + query)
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
		if err = rows.Close(); err != nil {
			t.Fatal(err)
		}
		return plan.String()
	}
	for _, table := range []string{"scope_assets", "signals"} {
		plan := explain(`SELECT 1 FROM ` + table + ` WHERE account_id='a' AND asset_id='x'`)
		if !strings.Contains(plan, "asset_id=?") {
			t.Errorf("%s asset probe is not indexed: %s", table, plan)
		}
	}
	for query, index := range map[string]string{
		`SELECT node_id FROM assets WHERE account_id='a' AND md5='m' AND size=1`:                                                                                                                                                                  "assets_md5_size",
		`SELECT 1 FROM assets WHERE account_id='a' AND node_id='n' AND state IN ('confirmed','existing')`:                                                                                                                                         "assets_node_state",
		`SELECT exclusion FROM assets WHERE account_id='a' AND state='skipped' AND exclusion='media_type_excluded'`:                                                                                                                               "assets_exclusion",
		`SELECT 1 FROM live_pairs WHERE account_id='a' AND companion_id='c'`:                                                                                                                                                                      "live_pairs_companion",
		`SELECT id FROM assets a WHERE account_id='a' AND state IN ('pending','staged','deferred','unconfirmed','failed') AND next_at<=0 AND a.attempts<5 AND error_code!='source_changed' ORDER BY priority DESC,id LIMIT 64`:                    "assets_dispatch_order",
		`SELECT id FROM assets a WHERE account_id='a' AND state IN ('pending','staged','deferred','unconfirmed','failed') AND next_at<=0 AND a.attempts<5 AND error_code!='source_changed' AND stage_name!='' ORDER BY priority DESC,id LIMIT 64`: "assets_staged_dispatch",
		`SELECT id FROM assets a WHERE account_id='a' AND state IN ('pending','staged','deferred','unconfirmed','failed') AND next_at<=0 AND a.attempts<5 AND error_code!='source_changed' AND stage_name='' ORDER BY priority DESC,id LIMIT 64`:  "assets_dispatch_order",
	} {
		if plan := explain(query); !strings.Contains(plan, index) {
			t.Errorf("query does not use %s: %s", index, plan)
		}
	}
}
