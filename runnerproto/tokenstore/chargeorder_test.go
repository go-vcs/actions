package tokenstore

import (
	"errors"
	"fmt"
	"testing"
)

// budgetOf is what the scope's rate bucket holds, read under the lock.
func budgetOf(s *Store, scope string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buckets[scope]
	if b == nil {
		return -1
	}
	return b.tokens
}

// A refused registration must leave the scope's rate budget unchanged: only
// an accepted one is charged, or a token holder drains its own scope's budget
// with registrations that fail anyway.
func TestRefusedRegistrationDoesNotChargeTheBudget(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want error
		req  string // name of the refused registration
	}{
		{"runner cap", Config{MaxRunners: 1}, ErrLimit, "b"},
		{"name in use", Config{}, ErrNameInUse, "a"},
		{"pending cap", Config{MaxPending: 1}, ErrLimit, "b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.RegisterBurst, tc.cfg.RegisterPerSec = 10, 1
			s, _ := newStore(tc.cfg)
			if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
				t.Fatal(err)
			}
			before := budgetOf(s, "o/r")
			for i := 0; i < 5; i++ {
				if _, _, err := s.Register(RegisterRequest{Name: tc.req, Token: reg(t, s, "o/r", false)}); !errors.Is(err, tc.want) {
					t.Fatalf("%d: %v, want %v", i, err, tc.want)
				}
			}
			if after := budgetOf(s, "o/r"); after != before {
				t.Fatalf("budget %v after refusals, was %v", after, before)
			}
		})
	}
}

// An accepted registration is charged exactly once.
func TestAcceptedRegistrationChargesTheBudgetOnce(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 10, RegisterPerSec: 1})
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatal(err)
	}
	if got := budgetOf(s, "o/r"); got != 9 {
		t.Fatalf("budget %v, want 9", got)
	}
}

// A registration that is over budget is refused with ErrRate, and an empty
// budget never answers ErrNameInUse: no name-existence oracle.
func TestEmptyBudgetAnswersRateBeforeTheNameCheck(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 1, RegisterPerSec: 1})
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "a"} {
		if _, _, err := s.Register(RegisterRequest{Name: name, Token: reg(t, s, "o/r", false)}); !errors.Is(err, ErrRate) {
			t.Fatalf("%q with an empty budget: %v", name, err)
		}
	}
}

// Ported from the #21 review: with a drained acceptance budget one unused token
// must not tell an existing name from an absent one.
func TestDrainedBudgetIsNoNameOracle(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 2, RegisterPerSec: 1})
	t1 := reg(t, s, "atk", false)
	for i := 0; i < 2; i++ { // first use, then one retry: both charged
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: t1}); err != nil {
			t.Fatal(err)
		}
	}
	t2 := reg(t, s, "atk", false)
	for i := 0; i < 1000; i++ {
		name := "a"
		if i%2 == 1 {
			name = fmt.Sprint("guess-", i)
		}
		if _, _, err := s.Register(RegisterRequest{Name: name, Token: t2}); !errors.Is(err, ErrRate) {
			t.Fatalf("%d: %v, want ErrRate", i, err)
		}
	}
}

// Ported from the #21 review: refused attempts with one unused token are
// bounded by the refusal budget, while the acceptance budget stays untouched.
func TestRefusedAttemptsAreMeteredAtThePendingCap(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 20, RegisterPerSec: 5, MaxPending: 1})
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "atk", false)}); err != nil {
		t.Fatal(err)
	}
	t2 := reg(t, s, "atk", false)
	before := budgetOf(s, "atk")
	inUse, limit, rate := 0, 0, 0
	for i := 0; i < 1000; i++ {
		name := "a"
		if i%2 == 1 {
			name = fmt.Sprint("guess-", i)
		}
		_, _, err := s.Register(RegisterRequest{Name: name, Token: t2})
		switch {
		case errors.Is(err, ErrNameInUse):
			inUse++
		case errors.Is(err, ErrLimit):
			limit++
		case errors.Is(err, ErrRate):
			rate++
		default:
			t.Fatalf("%d: %v", i, err)
		}
	}
	if inUse+limit != 20 || rate != 980 {
		t.Fatalf("refused answers: inUse=%d limit=%d rate=%d, want 20 in all then ErrRate", inUse, limit, rate)
	}
	if after := budgetOf(s, "atk"); after != before {
		t.Fatalf("acceptance budget %v after refusals, was %v", after, before)
	}
}

// Both budgets are checked before the runner scans: once either is empty a
// refused attempt answers ErrRate without walking the runners.
func TestEmptyBudgetsAreAnsweredWithoutScanning(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 5, RegisterPerSec: 1, MaxPending: 100})
	tok := reg(t, s, "o/r", false)
	s.mu.Lock()
	s.regs[hashOf(tok)].refusals = &bucket{tokens: 0, last: s.cfg.Now()} // refusal budget empty
	s.runners["x"] = nil                                                 // a scan would dereference this
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.runners, "x")
		s.mu.Unlock()
	}()
	if _, _, err := s.Register(RegisterRequest{Name: "n", Token: tok}); !errors.Is(err, ErrRate) {
		t.Fatalf("empty refusal budget: %v", err)
	}
	s.mu.Lock()
	s.regs[hashOf(tok)].refusals = nil
	s.buckets["o/r"] = &bucket{tokens: 0, last: s.cfg.Now()} // acceptance budget empty
	s.mu.Unlock()
	if _, _, err := s.Register(RegisterRequest{Name: "n", Token: tok}); !errors.Is(err, ErrRate) {
		t.Fatalf("empty acceptance budget: %v", err)
	}
}

// A failed random draw does not cost the scope a registration.
func TestRandomFailureRefundsTheCharge(t *testing.T) {
	for nth := 1; nth <= 2; nth++ { // Register draws a token, then a uuid
		src := &failOnce{src: &counter{}}
		s, _ := newStore(Config{Rand: src, RegisterBurst: 10, RegisterPerSec: 1})
		tok := reg(t, s, "o/r", false)
		src.arm(nth)
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err == nil {
			t.Fatalf("draw %d: no error", nth)
		}
		if got := budgetOf(s, "o/r"); got != 10 {
			t.Fatalf("draw %d: budget %v after a failed draw, want 10", nth, got)
		}
	}
}

// Ported from the #21 review: a token refused in a loop drains only its own
// refusal budget. Another token of the same scope still registers.
func TestRefusedLoopOfOneTokenDoesNotBlockAnotherToken(t *testing.T) {
	s, _ := newStore(Config{}) // default budgets
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatal(err)
	}
	a, b := reg(t, s, "o/r", false), reg(t, s, "o/r", false)
	for i := 0; i < 600; i++ {
		s.Register(RegisterRequest{Name: "a", Token: a}) // name in use, every time
	}
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: a}); !errors.Is(err, ErrRate) {
		t.Fatalf("the looping token is not metered: %v", err)
	}
	served := 0
	for i := 0; i < 5; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: fmt.Sprint("ok", i), Token: reg(t, s, "o/r", false)}); err == nil {
			served++
		}
	}
	if _, _, err := s.Register(RegisterRequest{Name: "fresh", Token: b}); err != nil {
		t.Fatalf("another token of the scope was blocked by the loop: %v", err)
	}
	if served != 5 {
		t.Fatalf("served %d of 5 other registrations while one token was refused in a loop", served)
	}
}

// The retry path refunds its charge when the random source fails.
func TestRetryRefundsTheChargeOnAFailedDraw(t *testing.T) {
	src := &failOnce{src: &counter{}}
	s, _ := newStore(Config{Rand: src, RegisterBurst: 10, RegisterPerSec: 1})
	tok := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err != nil {
		t.Fatal(err)
	}
	before := budgetOf(s, "o/r")
	src.arm(1)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err == nil {
		t.Fatal("the retry survived a dead source")
	}
	if got := budgetOf(s, "o/r"); got != before {
		t.Fatalf("budget %v after a failed retry draw, was %v", got, before)
	}
}
