package admin

import (
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

type session struct {
	CSRF          string
	Credential    [32]byte
	Authenticated bool
	Expires       time.Time
}

type attempt struct {
	Count int
	Until time.Time
}

// sessionStore is the in-memory session, login-attempt and issuance state for
// one dashboard. All state is process-local: a restart ends every session,
// and no session survives a credential rotation.
type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]session
	attempts map[string]attempt
	issuance map[string]attempt
}

func newSessionStore() *sessionStore {
	return &sessionStore{
		sessions: make(map[string]session), attempts: make(map[string]attempt),
		issuance: make(map[string]attempt),
	}
}

// sweepExpired drops every session whose lifetime ended or whose credential no
// longer matches the mounted secret digest.
func (s *sessionStore) sweepExpired(now time.Time, digest [32]byte) {
	for key, existing := range s.sessions {
		if !existing.Expires.After(now) || existing.Credential != digest {
			delete(s.sessions, key)
		}
	}
}

// admitIssuance enforces the per-host anonymous-session rate limit. It must be
// called with the store locked.
func (s *sessionStore) admitIssuance(host string, now time.Time) error {
	for h, value := range s.issuance {
		if !value.Until.After(now) {
			delete(s.issuance, h)
		}
	}
	issued := s.issuance[host]
	if issued.Count >= 5 || (issued.Count == 0 && len(s.issuance) >= 1024) {
		return errors.New("login_rate_limited")
	}
	if issued.Count == 0 {
		issued.Until = now.Add(time.Minute)
	}
	issued.Count++
	s.issuance[host] = issued
	return nil
}

// put stores a new session under the given key, evicting the caller's previous
// cookie session and enforcing the capacity bounds. Anonymous entries have
// their own cap and can only displace anonymous state.
func (s *sessionStore) put(key string, entry session, r *http.Request, authenticated bool) error {
	if old, err := r.Cookie(cookieName); err == nil {
		delete(s.sessions, old.Value)
	}
	anonymous, oldest := 0, ""
	var earliest time.Time
	for key, existing := range s.sessions {
		if !existing.Authenticated {
			anonymous++
			if oldest == "" || existing.Expires.Before(earliest) {
				oldest, earliest = key, existing.Expires
			}
		}
	}
	if len(s.sessions) >= 256 || (!authenticated && anonymous >= 128) {
		if oldest == "" {
			return errors.New("session_capacity")
		}
		delete(s.sessions, oldest)
	}
	s.sessions[key] = entry
	return nil
}

func (s *sessionStore) get(key string) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.sessions[key]
	return entry, ok
}

func (s *sessionStore) delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, key)
}

// admitAttempt enforces the per-host password-attempt rate limit, returning
// false when the host is limited. It sweeps expired windows first.
func (s *sessionStore) admitAttempt(host string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for address, value := range s.attempts {
		if !value.Until.After(now) {
			delete(s.attempts, address)
		}
	}
	attempts := s.attempts[host]
	if attempts.Count >= 5 || len(s.attempts) >= 1024 {
		return false
	}
	if attempts.Count == 0 {
		attempts.Until = now.Add(time.Minute)
	}
	attempts.Count++
	s.attempts[host] = attempts
	return true
}

func (s *sessionStore) clearAttempts(host string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.attempts, host)
}

// issueLocked stores a freshly built session. The caller holds no lock; this
// method takes it, sweeping and rate-limiting in one critical section.
func (s *sessionStore) issueLocked(entry session, key string, r *http.Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.sweepExpired(now, entry.Credential)
	if !entry.Authenticated {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if err := s.admitIssuance(host, now); err != nil {
			return err
		}
	}
	return s.put(key, entry, r, entry.Authenticated)
}
