package service

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUUIDv4Validator(t *testing.T) {
	for _, id := range []string{
		"33333333-3333-4333-8333-333333333333",
		"aaaaaaaa-aaaa-4aaa-baaa-aaaaaaaaaaaa",
		"AAAAAAAA-AAAA-4AAA-BAAA-AAAAAAAAAAAA",
	} {
		if !isUUIDv4(id) {
			t.Errorf("valid UUID rejected: %q", id)
		}
	}
	for _, id := range []string{
		"",
		"33333333-3333-3333-8333-333333333333",
		"33333333-3333-4333-c333-333333333333",
		"333333333-333-4333-8333-333333333333",
		"33333333-3333-4333-8333-33333333333g",
		"33333333_3333_4333_8333_333333333333",
	} {
		if isUUIDv4(id) {
			t.Errorf("invalid UUID accepted: %q", id)
		}
	}
}

func TestWriteHealthMatchesJSONEncoder(t *testing.T) {
	for _, value := range []string{"ok", "webhook_unavailable", `odd"<>&`, "line\n", "\u2028"} {
		w := httptest.NewRecorder()
		writeHealth(w, http.StatusAccepted, value)
		var want bytes.Buffer
		if err := json.NewEncoder(&want).Encode(map[string]string{"status": value}); err != nil {
			t.Fatal(err)
		}
		if w.Body.String() != want.String() {
			t.Errorf("health body = %q, want %q", w.Body.String(), want.String())
		}
	}
}
