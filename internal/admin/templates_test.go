package admin

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/syncer"
)

func TestCountFormatsIntegerThousands(t *testing.T) {
	for value, want := range map[any]string{
		0:                 "0",
		999:               "999",
		1000:              "1,000",
		1234567:           "1,234,567",
		int64(-123):       "-123",
		int64(-1234567):   "-1,234,567",
		uint64(1<<64 - 1): "18,446,744,073,709,551,615",
		"1234":            "1,234",
	} {
		if got := count(value); got != want {
			t.Errorf("count(%v) = %q, want %q", value, got, want)
		}
	}
}

// The dashboard must show the same scheduling hint as the CLI and HTTP status:
// the next attempt, or an explicit "none scheduled".
func TestDashboardRendersNextAttempt(t *testing.T) {
	next := time.Date(2026, 10, 22, 23, 0, 0, 0, time.UTC)
	pages := parsePages()
	for _, test := range []struct {
		name   string
		status syncer.Status
		want   string
	}{
		{"scheduled", syncer.Status{NextAttempt: &next}, "2026-10-22 23:00:00 UTC"},
		{"none", syncer.Status{}, "<dt>Next attempt</dt><dd>none scheduled</dd>"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := pages.ExecuteTemplate(&out, "index", overview{
				Accounts: []accountView{{Status: test.status}},
			}); err != nil {
				t.Fatal(err)
			}
			if body := out.String(); !strings.Contains(body, "<dt>Next attempt</dt>") ||
				!strings.Contains(body, test.want) {
				t.Fatalf("dashboard omitted %q", test.want)
			}
		})
	}
}
