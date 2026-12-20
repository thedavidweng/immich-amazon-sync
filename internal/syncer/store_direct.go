package syncer

import (
	"maps"

	"github.com/thedavidweng/immich-amazon-sync/internal/direct"
)

// DirectCounters reports read-only mount diagnostics for one account. Counters
// are process-local: they describe this process and reset on restart. No path,
// filename or remote payload is ever recorded. BytesAvoided counts originals
// read from an approved mount; APIBytes counts originals downloaded from the
// Immich API.
type DirectCounters struct {
	Reads        int            `json:"reads"`
	BytesAvoided int64          `json:"bytes_avoided"`
	APIBytes     int64          `json:"api_bytes"`
	Fallbacks    map[string]int `json:"fallbacks,omitempty"`
	Failures     map[string]int `json:"failures,omitempty"`
}

func (s *Store) directFor(account string) *DirectCounters {
	c := s.direct[account]
	if c == nil {
		c = &DirectCounters{Fallbacks: map[string]int{}, Failures: map[string]int{}}
		s.direct[account] = c
	}
	return c
}

func (s *Store) recordDirect(account string, n int64) {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	c := s.directFor(account)
	c.Reads++
	c.BytesAvoided += n
}

func (s *Store) recordAPI(account string, n int64) {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	s.directFor(account).APIBytes += n
}

func (s *Store) recordDirectFallback(account string, outcome direct.Outcome) {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	s.directFor(account).Fallbacks[string(outcome)]++
}

func (s *Store) recordDirectFailure(account string, outcome direct.Outcome) {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	s.directFor(account).Failures[string(outcome)]++
}

func (s *Store) directCounters(account string) DirectCounters {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	recorded := s.directFor(account)
	counters := DirectCounters{Reads: recorded.Reads, BytesAvoided: recorded.BytesAvoided,
		APIBytes:  recorded.APIBytes,
		Fallbacks: make(map[string]int, len(recorded.Fallbacks)),
		Failures:  make(map[string]int, len(recorded.Failures))}
	maps.Copy(counters.Fallbacks, recorded.Fallbacks)
	maps.Copy(counters.Failures, recorded.Failures)
	return counters
}
