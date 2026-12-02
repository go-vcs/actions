package tokenstore

import (
	"errors"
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

// A registration that is rate limited is refused with ErrRate even when it
// would otherwise be accepted, and a refusal by the caps wins over it.
func TestRateRefusalStillAppliesToAnAcceptableRegistration(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 1, RegisterPerSec: 1})
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "b", Token: reg(t, s, "o/r", false)}); !errors.Is(err, ErrRate) {
		t.Fatalf("acceptable but over budget: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); !errors.Is(err, ErrNameInUse) {
		t.Fatalf("name in use is reported before the rate: %v", err)
	}
}
