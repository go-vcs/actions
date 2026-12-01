package tokenstore

// Regression tests of the security review of go-vcs/actions#20.

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEphemeralRunnersDoNotExhaustTheRunnerCap(t *testing.T) {
	s, c := newStore(Config{MaxRunners: 8, RegisterBurst: 1000, RegisterPerSec: 1000})
	for i := 0; i < 20; i++ {
		c.advance(time.Second)
		r, _, err := s.Register(RegisterRequest{Name: fmt.Sprintf("job-%d", i), Token: reg(t, s, "o/r", false)})
		if err != nil {
			live, _ := s.Len()
			t.Fatalf("registration %d refused with %v while %d runners are live", i, err, live)
		}
		if !s.TaskEnded(r.UUID) {
			t.Fatalf("runner %d was not ephemeral", i)
		}
	}
	if live, _ := s.Len(); live != 0 {
		t.Fatalf("%d runners kept after their tasks ended", live)
	}
}

func TestRevokedRunnerIsGoneAndFailsClosed(t *testing.T) {
	s, _ := newStore(Config{})
	r, tok, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", true)})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Revoke(r.UUID) {
		t.Fatal("not revoked")
	}
	if s.Revoke(r.UUID) || s.TaskEnded(r.UUID) {
		t.Fatal("a removed runner was removed twice")
	}
	if _, err := s.Rotate(r.UUID); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("rotate: %v", err)
	}
	if got, err := s.Authenticate(r.UUID, tok); !errors.Is(err, ErrUnauthenticated) || got.UUID != "" {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	if got, err := s.Declare(r.UUID, tok, "v", nil, nil); !errors.Is(err, ErrUnauthenticated) || got.UUID != "" {
		t.Fatalf("declare: %+v %v", got, err)
	}
	if live, _ := s.Len(); live != 0 {
		t.Fatalf("%d live", live)
	}
}

// refuses runs f and fails by assertion, not by a crash, when f panics: a
// removed guard must read as a wrong answer here.
func refuses(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("%s: panicked instead of refusing: %v", what, p)
		}
	}()
	f()
}

func TestRotateRefusesUnknownAndEphemeral(t *testing.T) {
	s, _ := newStore(Config{})
	r, _, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)})
	refuses(t, "rotate ephemeral", func() {
		if tok, err := s.Rotate(r.UUID); err != ErrUnauthenticated || tok != "" {
			t.Errorf("ephemeral: %q %v", tok, err)
		}
	})
	refuses(t, "rotate unknown", func() {
		if tok, err := s.Rotate(strings.Repeat("a", uuidLen)); err != ErrUnauthenticated || tok != "" {
			t.Errorf("unknown: %q %v", tok, err)
		}
	})
}

func TestAuthenticateAndDeclareRefuseWithTheRightError(t *testing.T) {
	s, _ := newStore(Config{})
	r, tok, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)})
	other := strings.Repeat("1", tokenHexLen)
	for name, call := range map[string]func() (Runner, error){
		"authenticate, wrong token": func() (Runner, error) { return s.Authenticate(r.UUID, other) },
		"authenticate, unknown":     func() (Runner, error) { return s.Authenticate(strings.Repeat("a", uuidLen), tok) },
		"declare, wrong token":      func() (Runner, error) { return s.Declare(r.UUID, other, "v", nil, nil) },
		"declare, unknown":          func() (Runner, error) { return s.Declare(strings.Repeat("a", uuidLen), tok, "v", nil, nil) },
	} {
		refuses(t, name, func() {
			if got, err := call(); err != ErrUnauthenticated || got.UUID != "" {
				t.Errorf("%s: %+v %v", name, got, err)
			}
		})
	}
	if got, err := s.Declare(r.UUID, tok, strings.Repeat("v", MaxVersionBytes+1), nil, nil); err != ErrInvalid || got.UUID != "" {
		t.Fatalf("oversized version: %+v %v", got, err)
	}
	if got, err := s.Authenticate(r.UUID, tok); err != nil || got.UUID != r.UUID || got.Declared {
		t.Fatalf("a refused declare changed the runner: %+v %v", got, err)
	}
}

func TestUnauthenticatedGarbageDoesNotStarveRegister(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	garbage := strings.Repeat("0", tokenHexLen)
	for sec := 0; sec < 60; sec++ {
		c.advance(time.Second)
		for i := 0; i < 50; i++ {
			if _, _, err := s.Register(RegisterRequest{Name: "x", Token: garbage}); err != ErrUnauthenticated {
				t.Fatalf("garbage: %v", err)
			}
		}
	}
	if _, _, err := s.Register(RegisterRequest{Name: "legit", Token: tok}); err != nil {
		t.Fatalf("a valid token was refused after unauthenticated traffic: %v", err)
	}
}

func TestExpiredAndUsedTokensDoNotChargeTheLimiter(t *testing.T) {
	s, c := newStore(Config{RegisterBurst: 1, RegisterPerSec: 1})
	expired, _ := s.IssueRegistration("o/r", time.Minute, false)
	c.advance(2 * time.Minute)
	for i := 0; i < 5; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: expired}); err != ErrUnauthenticated {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatalf("the limiter was charged by an expired token: %v", err)
	}
}

func TestOneTenantsTokenCannotStarveOtherScopes(t *testing.T) {
	s, c := newStore(Config{})
	mallory := reg(t, s, "mallory/repo", false)
	victim := reg(t, s, "victim/repo", false)
	for sec := 0; sec < 60; sec++ {
		c.advance(time.Second)
		for i := 0; i < 50; i++ { // a valid token with an empty name, refused before any charge
			if _, _, err := s.Register(RegisterRequest{Name: "", Token: mallory}); err != ErrInvalid {
				t.Fatalf("drain: %v", err)
			}
		}
	}
	if _, _, err := s.Register(RegisterRequest{Name: "legit", Token: victim}); err != nil {
		t.Fatalf("another scope's token drained the limiter: %v", err)
	}
}

func TestOneScopeCannotSpendAnotherScopesBucket(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 2, RegisterPerSec: 1})
	for i := 0; i < 2; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: fmt.Sprintf("m-%d", i), Token: reg(t, s, "mallory/repo", true)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Register(RegisterRequest{Name: "m-2", Token: reg(t, s, "mallory/repo", true)}); err != ErrRate {
		t.Fatalf("mallory's third: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "v", Token: reg(t, s, "victim/repo", true)}); err != nil {
		t.Fatalf("victim shares mallory's bucket: %v", err)
	}
}

func TestConsumedTokenReplaysDoNotChargeTheLimiter(t *testing.T) {
	s, c := newStore(Config{})
	used := reg(t, s, "mallory/repo", false)
	victim := reg(t, s, "victim/repo", false)
	if _, _, err := s.Register(RegisterRequest{Name: "m", Token: used}); err != nil {
		t.Fatal(err)
	}
	c.advance(30 * time.Second) // inside the retry window: other names are refused
	for i := 0; i < 50; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: "other", Token: used}); err != ErrUnauthenticated {
			t.Fatalf("replay %d: %v", i, err)
		}
	}
	c.advance(5 * time.Minute) // past the window
	for i := 0; i < 50; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: "m", Token: used}); err != ErrUnauthenticated {
			t.Fatalf("late replay %d: %v", i, err)
		}
	}
	for i := 0; i < 20; i++ { // mallory's own scope is intact too
		if _, _, err := s.Register(RegisterRequest{Name: fmt.Sprintf("z-%d", i), Token: reg(t, s, "mallory/repo", true)}); err != nil {
			t.Fatalf("own scope drained by replays: %d %v", i, err)
		}
	}
	if _, _, err := s.Register(RegisterRequest{Name: "legit", Token: victim}); err != nil {
		t.Fatalf("replays of a consumed token emptied a bucket: %v", err)
	}
}

func TestRetryOfAReclaimedPendingRunnerIsRefused(t *testing.T) {
	s, c := newStore(Config{PendingTTL: 10 * time.Second})
	tok := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "ci", Token: tok}); err != nil {
		t.Fatal(err)
	}
	c.advance(30 * time.Second) // inside RetryWindow (60 s), past PendingTTL
	if _, nt, err := s.Register(RegisterRequest{Name: "ci", Token: tok}); err != ErrUnauthenticated || nt != "" {
		t.Fatalf("retry past PendingTTL: %q %v", nt, err)
	}
}

func TestRetryChargesTheScopeLimiter(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 2, RegisterPerSec: 1})
	tok := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "ci", Token: tok}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "ci", Token: tok}); err != nil {
		t.Fatalf("first retry: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "ci", Token: tok}); err != ErrRate {
		t.Fatalf("a retry storm is not limited: %v", err)
	}
}

func TestRevokeRegistrationToken(t *testing.T) {
	s, _ := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	if s.RevokeRegistrationToken("short") || s.RevokeRegistrationToken(strings.Repeat("0", tokenHexLen)) {
		t.Fatal("an unknown token was revoked")
	}
	if !s.RevokeRegistrationToken(tok) || s.RevokeRegistrationToken(tok) {
		t.Fatal("revoke is once")
	}
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err != ErrUnauthenticated {
		t.Fatalf("revoked token registered: %v", err)
	}
	used := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "b", Token: used}); err != nil {
		t.Fatal(err)
	}
	if s.RevokeRegistrationToken(used) {
		t.Fatal("a used token was withdrawn (its runner is revoked with Revoke)")
	}
}

func TestRevokeOfAMalformedRegistrationTokenTakesNoLock(t *testing.T) {
	s, _ := newStore(Config{})
	s.mu.Lock()
	done := make(chan bool, 1)
	go func() { done <- s.RevokeRegistrationToken("short") }()
	select {
	case got := <-done:
		s.mu.Unlock()
		if got {
			t.Fatal("a malformed token was revoked")
		}
	case <-time.After(2 * time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("a malformed token waited for the store's lock")
	}
}

func TestIdleLimiterBucketsArePruned(t *testing.T) {
	s, c := newStore(Config{})
	for i := 0; i < 5; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, fmt.Sprintf("o/r%d", i), true)}); err != nil {
			t.Fatal(err)
		}
	}
	c.advance(time.Minute)
	reg(t, s, "o/x", false)
	if n := len(s.buckets); n != 0 {
		t.Fatalf("%d refilled buckets kept", n)
	}
}

func TestRetryIsRefusedOnceTheRunnerDeclared(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	r, rt, err := s.Register(RegisterRequest{Name: "ci-1", Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Declare(r.UUID, rt, "v6.0.1", []string{"linux"}, nil); err != nil {
		t.Fatal(err)
	}
	c.advance(30 * time.Second)
	if _, stolen, err := s.Register(RegisterRequest{Name: "ci-1", Token: tok}); err != ErrUnauthenticated || stolen != "" {
		t.Fatalf("retry after Declare: %q %v", stolen, err)
	}
	if _, err := s.Authenticate(r.UUID, rt); err != nil {
		t.Fatalf("the declared runner's token was replaced: %v", err)
	}
}

// The retry's semantics, pinned: same id and uuid, a new token, the first token
// dead, the first request's version and labels kept, refused after the window
// and after a revoke.
func TestRetrySemantics(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	r1, t1, err := s.Register(RegisterRequest{Name: "ci-1", Token: tok, Version: "v1", Labels: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	c.advance(59 * time.Second)
	r2, t2, err := s.Register(RegisterRequest{Name: "ci-1", Token: tok, Version: "v2", Labels: []string{"b"}})
	if err != nil {
		t.Fatalf("retry inside the window: %v", err)
	}
	if r2.ID != r1.ID || r2.UUID != r1.UUID || t2 == t1 {
		t.Fatalf("retry: %+v %+v same token=%v", r1, r2, t1 == t2)
	}
	if r2.Version != "v1" || len(r2.Labels) != 1 || r2.Labels[0] != "a" {
		t.Fatalf("a retry changed the runner: %+v", r2)
	}
	if _, err := s.Authenticate(r1.UUID, t1); err != ErrUnauthenticated {
		t.Fatalf("first token after a retry: %v", err)
	}
	if _, err := s.Authenticate(r1.UUID, t2); err != nil {
		t.Fatalf("second token: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "other", Token: tok}); err != ErrUnauthenticated {
		t.Fatalf("retry under another name: %v", err)
	}
	s.Revoke(r1.UUID)
	if _, _, err := s.Register(RegisterRequest{Name: "ci-1", Token: tok}); err != ErrUnauthenticated {
		t.Fatalf("retry after revoke: %v", err)
	}
	c.advance(2 * time.Second)
	if _, _, err := s.Register(RegisterRequest{Name: "ci-1", Token: tok}); err != ErrUnauthenticated {
		t.Fatalf("retry after the window: %v", err)
	}
}

func TestPendingRunnersExpireAndAreReclaimed(t *testing.T) {
	s, c := newStore(Config{MaxPending: 4, PendingTTL: time.Hour, RegisterBurst: 1000, RegisterPerSec: 1000})
	var uuid, token string
	for i := 0; i < 4; i++ {
		r, tk, err := s.Register(RegisterRequest{Name: fmt.Sprintf("dead-%d", i), Token: reg(t, s, "o/r", false)})
		if err != nil {
			t.Fatal(err)
		}
		uuid, token = r.UUID, tk
	}
	if _, _, err := s.Register(RegisterRequest{Name: "fresh", Token: reg(t, s, "o/r", false)}); err != ErrLimit {
		t.Fatalf("scope not closed by 4 pending: %v", err)
	}
	c.advance(time.Hour) // exactly the TTL: still pending
	if _, err := s.Authenticate(uuid, token); err != nil {
		t.Fatalf("pending runner refused at the TTL: %v", err)
	}
	c.advance(time.Second)
	if _, err := s.Authenticate(uuid, token); err != ErrUnauthenticated {
		t.Fatalf("pending runner past the TTL: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "fresh", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatalf("names and slots not reclaimed: %v", err)
	}
	if live, _ := s.Len(); live != 1 {
		t.Fatalf("%d live, want only the fresh one", live)
	}
}

func TestDeclaredRunnerNeverExpiresAsPending(t *testing.T) {
	s, c := newStore(Config{PendingTTL: time.Minute})
	r, tok, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", true)})
	if _, err := s.Declare(r.UUID, tok, "v", nil, nil); err != nil {
		t.Fatal(err)
	}
	c.advance(24 * time.Hour)
	if _, err := s.Authenticate(r.UUID, tok); err != nil {
		t.Fatalf("declared runner expired: %v", err)
	}
}

func TestValidTextRefusesControlsAndBidi(t *testing.T) {
	bad := []rune{0, 0x1f, 0x7f, 0x80, 0x85, 0x9f, 0x2028, 0x2029,
		0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069}
	for _, r := range bad {
		if validText("a"+string(r)+"b", 64) {
			t.Errorf("U+%04X accepted", r)
		}
	}
	for _, r := range []rune{' ', '~', 0xa0, 0xa1, 0x2027, 0x202f, 0x2065, 0x206a, 'é', '世'} {
		if !validText("a"+string(r)+"b", 64) {
			t.Errorf("U+%04X refused", r)
		}
	}
	s, _ := newStore(Config{})
	if _, _, err := s.Register(RegisterRequest{Name: "a‮b", Token: reg(t, s, "o/r", false)}); err != ErrInvalid {
		t.Fatalf("bidi override in a name: %v", err)
	}
}

// A token that cannot be one of ours is refused before the store's lock is
// taken, so malformed traffic never contends with the registrations that matter.
func TestMalformedTokenIsRefusedWithoutTheLock(t *testing.T) {
	s, _ := newStore(Config{})
	s.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, _, err := s.Register(RegisterRequest{Name: "a", Token: "short"})
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("a malformed token waited for the store's lock")
	}
	s.mu.Unlock()
	if err != ErrUnauthenticated {
		t.Fatalf("%v", err)
	}
}

func TestConcurrentRegisterOfOneTokenMakesOneRunner(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 1000, RegisterPerSec: 1000})
	tok := reg(t, s, "o/r", false)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := s.Register(RegisterRequest{Name: fmt.Sprintf("n-%d", i), Token: tok}); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if live, _ := s.Len(); won != 1 || live != 1 {
		t.Fatalf("won=%d live=%d, want 1 and 1", won, live)
	}
}
