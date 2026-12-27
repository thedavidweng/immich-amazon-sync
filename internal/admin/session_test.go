package admin

import (
	"crypto/sha256"
	"fmt"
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

func fillWindow(table map[string]attempt, tracked string, now time.Time) {
	for i := range 1023 {
		table[fmt.Sprintf("192.0.%d.%d", i/256, i%256)] = attempt{Count: 1, Until: now.Add(time.Minute)}
	}
	table[tracked] = attempt{Count: 1, Until: now.Add(time.Minute)}
}

func TestSessionStoreIssuanceCapacityOnlyRejectsNewHosts(t *testing.T) {
	store := newSessionStore()
	tracked := "198.51.100.1"
	now := time.Now()
	store.mu.Lock()
	fillWindow(store.issuance, tracked, now)
	newHostErr := store.admitIssuance("203.0.113.1", now)
	trackedErr := store.admitIssuance(tracked, now)
	store.mu.Unlock()
	if newHostErr == nil || newHostErr.Error() != "login_rate_limited" {
		t.Fatalf("new host at capacity: %v", newHostErr)
	}
	if trackedErr != nil {
		t.Fatalf("tracked host at capacity: %v", trackedErr)
	}
}

func TestSessionStoreAttemptCapacityIncludesTrackedHosts(t *testing.T) {
	store := newSessionStore()
	tracked := "198.51.100.1"
	now := time.Now()
	fillWindow(store.attempts, tracked, now)
	if store.admitAttempt("203.0.113.1", now) {
		t.Fatal("new host admitted at capacity")
	}
	if store.admitAttempt(tracked, now) {
		t.Fatal("tracked host admitted at capacity")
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
