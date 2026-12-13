// Package pairtoken holds the single-use install tokens that let a client
// installed by core pair without a user step. Tokens live in memory only.
package pairtoken

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"sync"
	"time"
)

const (
	// Prefix marks a token so it is easy to spot in logs and secret scanners.
	Prefix = "whpt_"

	// MaxFailures is the number of failed proofs allowed per client id within
	// FailureWindow.
	MaxFailures = 5
	// FailureWindow is how long failures are counted for.
	FailureWindow = 10 * time.Minute

	tokenBytes = 32
)

type entry struct {
	token   string
	expires time.Time
}

// Store issues and checks install tokens. It is safe for concurrent use.
type Store struct {
	now func() time.Time

	mu       sync.Mutex
	tokens   map[string]entry       // key: client id
	failures map[string][]time.Time // key: client id
}

// New returns an empty Store using the real clock.
func New() *Store {
	return NewWithClock(time.Now)
}

// NewWithClock returns an empty Store that reads time from now.
func NewWithClock(now func() time.Time) *Store {
	return &Store{
		now:      now,
		tokens:   make(map[string]entry),
		failures: make(map[string][]time.Time),
	}
}

// Issue creates a token for the client id, valid for ttl, replacing any
// previous token for that client.
func (s *Store) Issue(clientID string, ttl time.Duration) (string, time.Time, error) {
	if clientID == "" {
		return "", time.Time{}, fmt.Errorf("client id not set")
	}
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	token := Prefix + base64.RawURLEncoding.EncodeToString(b)
	expires := s.now().Add(ttl)

	s.mu.Lock()
	s.tokens[clientID] = entry{token: token, expires: expires}
	s.mu.Unlock()
	return token, expires, nil
}

// Get returns the client's token if there is one and it has not expired.
func (s *Store) Get(clientID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.valid(clientID)
	return e.token, ok
}

// Spend deletes the client's token if it matches.
func (s *Store) Spend(clientID, token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.valid(clientID)
	if !ok || subtle.ConstantTimeCompare([]byte(e.token), []byte(token)) != 1 {
		return false
	}
	delete(s.tokens, clientID)
	return true
}

// Revoke deletes the client's token, if any.
func (s *Store) Revoke(clientID string) {
	s.mu.Lock()
	delete(s.tokens, clientID)
	s.mu.Unlock()
}

// AllowAttempt reports whether the client id is under its failure limit.
func (s *Store) AllowAttempt(clientID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.recent(clientID)) < MaxFailures
}

// Fail records a failed proof for the client id.
func (s *Store) Fail(clientID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[clientID] = append(s.recent(clientID), s.now())
}

// valid returns the client's unexpired entry, dropping an expired one. The
// caller holds mu.
func (s *Store) valid(clientID string) (entry, bool) {
	e, ok := s.tokens[clientID]
	if !ok {
		return entry{}, false
	}
	if !s.now().Before(e.expires) {
		delete(s.tokens, clientID)
		return entry{}, false
	}
	return e, true
}

// recent returns the failures inside the window and stores the pruned list.
// The caller holds mu.
func (s *Store) recent(clientID string) []time.Time {
	cutoff := s.now().Add(-FailureWindow)
	old := s.failures[clientID]
	kept := old[:0]
	for _, t := range old {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(s.failures, clientID)
		return nil
	}
	s.failures[clientID] = kept
	return kept
}
