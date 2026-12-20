package admin

import (
	"crypto/sha256"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSessionStoreIssuanceRateLimit(t *testing.T) {
	store := newSessionStore()
	digest := sha256.Sum256([]byte("credential"))
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	for i := range 5 {
		entry := session{CSRF: "csrf", Credential: digest, Expires: time.Now().Add(time.Minute)}
		if err := store.issueLocked(entry, "key-"+string(rune('a'+i)), r); err != nil {
			t.Fatalf("issue %d: %v", i, err)
		}
	}
	entry := session{CSRF: "csrf", Credential: digest, Expires: time.Now().Add(time.Minute)}
	if err := store.issueLocked(entry, "key-over", r); err == nil || err.Error() != "login_rate_limited" {
		t.Fatalf("sixth anonymous issue: %v", err)
	}
	authenticated := session{CSRF: "csrf", Credential: digest, Authenticated: true, Expires: time.Now().Add(time.Hour)}
	if err := store.issueLocked(authenticated, "key-auth", r); err != nil {
		t.Fatalf("authenticated issuance is not rate limited: %v", err)
	}
}

func TestSessionStoreSweepExpired(t *testing.T) {
	store := newSessionStore()
	digest := sha256.Sum256([]byte("credential"))
	other := sha256.Sum256([]byte("rotated"))
	live := session{CSRF: "a", Credential: digest, Authenticated: true, Expires: time.Now().Add(time.Hour)}
	stale := session{CSRF: "b", Credential: digest, Authenticated: true, Expires: time.Now().Add(-time.Minute)}
	rotated := session{CSRF: "c", Credential: other, Authenticated: true, Expires: time.Now().Add(time.Hour)}
	store.mu.Lock()
	for key, entry := range map[string]session{"live": live, "stale": stale, "rotated": rotated} {
		store.sessions[key] = entry
	}
	store.mu.Unlock()
	store.mu.Lock()
	store.sweepExpired(time.Now(), digest)
	store.mu.Unlock()
	if _, ok := store.get("live"); !ok {
		t.Fatal("live session dropped")
	}
	for _, key := range []string{"stale", "rotated"} {
		if _, ok := store.get(key); ok {
			t.Fatalf("%s session kept", key)
		}
	}
}

func TestSessionStoreCapacityDisplacesAnonymous(t *testing.T) {
	store := newSessionStore()
	digest := sha256.Sum256([]byte("credential"))
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	now := time.Now()
	store.mu.Lock()
	for i := range 256 {
		store.sessions[string(rune(i)+1000)] = session{
			CSRF: "x", Credential: digest, Authenticated: true, Expires: now.Add(time.Hour),
		}
	}
	store.sessions["anon"] = session{CSRF: "x", Credential: digest, Expires: now.Add(time.Minute)}
	store.mu.Unlock()
	entry := session{CSRF: "x", Credential: digest, Authenticated: true, Expires: now.Add(time.Hour)}
	if err := store.issueLocked(entry, "fresh", r); err != nil {
		t.Fatalf("authenticated issue at capacity: %v", err)
	}
	if _, ok := store.get("anon"); ok {
		t.Fatal("oldest anonymous session not displaced")
	}
	if _, ok := store.get("fresh"); !ok {
		t.Fatal("fresh session missing")
	}
}

func TestSessionStoreAttemptLimit(t *testing.T) {
	store := newSessionStore()
	host := "192.0.2.9"
	now := time.Now()
	for range 5 {
		if !store.admitAttempt(host, now) {
			t.Fatal("attempt under limit refused")
		}
	}
	if store.admitAttempt(host, now) {
		t.Fatal("sixth attempt admitted")
	}
	store.clearAttempts(host)
	if !store.admitAttempt(host, now) {
		t.Fatal("attempt after clear refused")
	}
}
