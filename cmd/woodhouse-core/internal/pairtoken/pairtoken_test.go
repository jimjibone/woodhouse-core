package pairtoken

import (
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestStore() (*Store, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	return NewWithClock(c.now), c
}

func TestIssueGet(t *testing.T) {
	s, c := newTestStore()
	tok, exp, err := s.Issue("a", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, Prefix) || len(tok) != len(Prefix)+43 {
		t.Errorf("unexpected token shape %q", tok)
	}
	if !exp.Equal(c.now().Add(time.Hour)) {
		t.Errorf("expires = %s", exp)
	}
	got, ok := s.Get("a")
	if !ok || got != tok {
		t.Fatalf("Get = %q, %v", got, ok)
	}
	if _, ok := s.Get("b"); ok {
		t.Error("token for unknown client")
	}
	if _, _, err := s.Issue("", time.Hour); err == nil {
		t.Error("empty client id accepted")
	}
}

func TestIssueReplaces(t *testing.T) {
	s, _ := newTestStore()
	t1, _, _ := s.Issue("a", time.Hour)
	t2, _, _ := s.Issue("a", time.Hour)
	if t1 == t2 {
		t.Fatal("tokens repeat")
	}
	if s.Spend("a", t1) {
		t.Error("old token spent")
	}
	if !s.Spend("a", t2) {
		t.Error("new token not spent")
	}
}

func TestExpiry(t *testing.T) {
	s, c := newTestStore()
	tok, _, _ := s.Issue("a", time.Hour)
	c.advance(time.Hour - time.Second)
	if _, ok := s.Get("a"); !ok {
		t.Fatal("expired early")
	}
	c.advance(time.Second)
	if _, ok := s.Get("a"); ok {
		t.Error("token valid at expiry")
	}
	if s.Spend("a", tok) {
		t.Error("expired token spent")
	}
}

func TestSpendSingleUse(t *testing.T) {
	s, _ := newTestStore()
	tok, _, _ := s.Issue("a", time.Hour)
	if s.Spend("a", "whpt_wrong") {
		t.Error("wrong token spent")
	}
	if s.Spend("b", tok) {
		t.Error("token spent for another client")
	}
	if !s.Spend("a", tok) {
		t.Fatal("token not spent")
	}
	if s.Spend("a", tok) {
		t.Error("token spent twice")
	}
	if _, ok := s.Get("a"); ok {
		t.Error("token still present after spend")
	}
}

func TestRevoke(t *testing.T) {
	s, _ := newTestStore()
	tok, _, _ := s.Issue("a", time.Hour)
	s.Revoke("a")
	if s.Spend("a", tok) {
		t.Error("revoked token spent")
	}
	s.Revoke("a") // no-op
}

func TestFailureLimit(t *testing.T) {
	s, c := newTestStore()
	for i := 0; i < MaxFailures; i++ {
		if !s.AllowAttempt("a") {
			t.Fatalf("attempt %d refused", i)
		}
		s.Fail("a")
		c.advance(time.Minute)
	}
	if s.AllowAttempt("a") {
		t.Fatal("attempts allowed after the limit")
	}
	if !s.AllowAttempt("b") {
		t.Error("other client limited")
	}
	// The oldest failure was at t0; the window passes for it first.
	c.advance(FailureWindow - MaxFailures*time.Minute + time.Second)
	if !s.AllowAttempt("a") {
		t.Error("still limited after the window")
	}
}

func TestConcurrent(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				tok, _, _ := s.Issue("a", time.Hour)
				s.Get("a")
				s.Spend("a", tok)
				s.Fail("a")
				s.AllowAttempt("a")
				s.Revoke("a")
			}
		}()
	}
	wg.Wait()
}
