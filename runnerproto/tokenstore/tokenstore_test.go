package tokenstore

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// counter is a deterministic, distinct-per-read random source.
type counter struct{ n uint64 }

func (c *counter) Read(p []byte) (int, error) {
	for i := range p {
		c.n++
		sum := sha256.Sum256([]byte(fmt.Sprint(c.n)))
		p[i] = sum[0]
	}
	return len(p), nil
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func newStore(cfg Config) (*Store, *clock) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	cfg.Now = c.now
	if cfg.Rand == nil {
		cfg.Rand = &counter{}
	}
	return New(cfg), c
}

func reg(t *testing.T, s *Store, scope string, persistent bool) string {
	t.Helper()
	tok, err := s.IssueRegistration(scope, 0, persistent)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestRegisterIsSingleUse(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err != nil {
		t.Fatal(err)
	}
	// another name: refused, inside and outside the retry window
	for _, d := range []time.Duration{0, 2 * time.Minute} {
		c.advance(d)
		if _, _, err := s.Register(RegisterRequest{Name: "b", Token: tok}); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("second use with another name after %v: %v", d, err)
		}
	}
	// the same name after the window: refused
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("same name after the window: %v", err)
	}
}

func TestRegistrationTTL(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	c.advance(time.Hour - time.Second)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err != nil {
		t.Fatalf("just before the TTL: %v", err)
	}
	tok2 := reg(t, s, "o/r", false)
	c.advance(time.Hour) // exactly the TTL
	if _, _, err := s.Register(RegisterRequest{Name: "b", Token: tok2}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("at the TTL: %v", err)
	}
}

func TestIssueBounds(t *testing.T) {
	s, _ := newStore(Config{})
	for name, f := range map[string]func() error{
		"empty scope":  func() error { _, e := s.IssueRegistration("", 0, false); return e },
		"long scope":   func() error { _, e := s.IssueRegistration(strings.Repeat("x", 257), 0, false); return e },
		"bad utf8":     func() error { _, e := s.IssueRegistration("\xff", 0, false); return e },
		"negative ttl": func() error { _, e := s.IssueRegistration("o/r", -1, false); return e },
		"ttl over max": func() error { _, e := s.IssueRegistration("o/r", 24*time.Hour+1, false); return e },
	} {
		if err := f(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.IssueRegistration("o/r", 24*time.Hour, false); err != nil {
		t.Errorf("max ttl: %v", err)
	}
	if _, err := s.IssueRegistration(strings.Repeat("x", 256), time.Second, false); err != nil {
		t.Errorf("max scope: %v", err)
	}
	bad := New(Config{Rand: failing{}})
	if _, err := bad.IssueRegistration("o/r", 0, false); err == nil {
		t.Error("a dead random source issued a token")
	}
}

func TestIdempotentRetry(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", true)
	r1, t1, err := s.Register(RegisterRequest{Name: "a", Token: tok, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	c.advance(60 * time.Second) // the window is inclusive of 60s
	r2, t2, err := s.Register(RegisterRequest{Name: "a", Token: tok, Version: "v1"})
	if err != nil {
		t.Fatalf("retry at 60s: %v", err)
	}
	if r1.ID != r2.ID || r1.UUID != r2.UUID || r1.Name != r2.Name {
		t.Fatalf("not the same runner: %+v %+v", r1, r2)
	}
	if t1 == t2 {
		t.Fatal("the retry repeated the first token: the store would have to hold it in plaintext")
	}
	if _, err := s.Authenticate(r1.UUID, t1); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("the replaced token still works: %v", err)
	}
	if _, err := s.Authenticate(r1.UUID, t2); err != nil {
		t.Fatalf("the new token: %v", err)
	}
	c.advance(time.Second)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("retry at 61s: %v", err)
	}
	if n, _ := s.Len(); n != 1 {
		t.Fatalf("%d runners after a retry", n)
	}
}

func TestRetryOfARevokedRunnerIsRefused(t *testing.T) {
	s, _ := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	r, _, _ := s.Register(RegisterRequest{Name: "a", Token: tok})
	s.Revoke(r.UUID)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("retry of a revoked runner: %v", err)
	}
}

func TestEphemeralIsEnforcedByTheServer(t *testing.T) {
	s, _ := newStore(Config{})
	// the runner asks for persistent (Ephemeral false); the token does not allow it
	r, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false), Ephemeral: false})
	if err != nil || !r.Ephemeral {
		t.Fatalf("a non-persistent token made a persistent runner: %+v %v", r, err)
	}
	// persistent opt-in, runner asks for ephemeral: honoured
	r, _, err = s.Register(RegisterRequest{Name: "b", Token: reg(t, s, "o/r", true), Ephemeral: true})
	if err != nil || !r.Ephemeral {
		t.Fatalf("runner's own ephemeral request ignored: %+v %v", r, err)
	}
	// persistent opt-in, runner asks persistent
	r, _, err = s.Register(RegisterRequest{Name: "c", Token: reg(t, s, "o/r", true)})
	if err != nil || r.Ephemeral {
		t.Fatalf("explicit opt-in did not make a persistent runner: %+v %v", r, err)
	}
}

func TestTaskEndedRevokesOnlyEphemeral(t *testing.T) {
	s, _ := newStore(Config{})
	e, et, _ := s.Register(RegisterRequest{Name: "e", Token: reg(t, s, "o/r", false)})
	p, pt, _ := s.Register(RegisterRequest{Name: "p", Token: reg(t, s, "o/r", true)})
	if !s.TaskEnded(e.UUID) {
		t.Fatal("ephemeral runner not revoked")
	}
	if s.TaskEnded(e.UUID) {
		t.Fatal("revoked twice")
	}
	if _, err := s.Authenticate(e.UUID, et); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked ephemeral token works: %v", err)
	}
	if s.TaskEnded(p.UUID) {
		t.Fatal("persistent runner revoked by a task end")
	}
	if _, err := s.Authenticate(p.UUID, pt); err != nil {
		t.Fatalf("persistent token: %v", err)
	}
	if s.TaskEnded("no-such-runner") {
		t.Fatal("unknown uuid revoked")
	}
}

func TestRevokeAndRotate(t *testing.T) {
	s, _ := newStore(Config{})
	p, pt, _ := s.Register(RegisterRequest{Name: "p", Token: reg(t, s, "o/r", true)})
	e, _, _ := s.Register(RegisterRequest{Name: "e", Token: reg(t, s, "o/r", false)})

	if _, err := s.Rotate(e.UUID); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("rotating an ephemeral runner: %v", err)
	}
	if _, err := s.Rotate("nobody"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("rotating an unknown runner: %v", err)
	}
	nt, err := s.Rotate(p.UUID)
	if err != nil || nt == pt {
		t.Fatalf("rotate: %q %v", nt, err)
	}
	if _, err := s.Authenticate(p.UUID, pt); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("old token after rotation: %v", err)
	}
	if _, err := s.Authenticate(p.UUID, nt); err != nil {
		t.Fatalf("new token: %v", err)
	}
	if !s.Revoke(p.UUID) || s.Revoke(p.UUID) || s.Revoke("nobody") {
		t.Fatal("Revoke results")
	}
	if _, err := s.Authenticate(p.UUID, nt); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked persistent token: %v", err)
	}
	if _, err := s.Rotate(p.UUID); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("rotating a revoked runner: %v", err)
	}
	if _, err := New(Config{Rand: failing{}}).Rotate("x"); err == nil {
		t.Fatal("dead random source")
	}
}

func TestAuthenticateRefusals(t *testing.T) {
	s, _ := newStore(Config{})
	r, tok, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", true)})
	other, otherTok, _ := s.Register(RegisterRequest{Name: "b", Token: reg(t, s, "o/r", true)})
	good := func() error { _, err := s.Authenticate(r.UUID, tok); return err }
	if err := good(); err != nil {
		t.Fatal(err)
	}
	flip := tok[:63] + map[bool]string{true: "1", false: "0"}[tok[63] == '0']
	for name, tc := range map[string][2]string{
		"empty":         {"", ""},
		"wrong token":   {r.UUID, flip},
		"short token":   {r.UUID, tok[:63]},
		"long token":    {r.UUID, tok + "0"},
		"empty token":   {r.UUID, ""},
		"unknown uuid":  {"00000000-0000-4000-8000-000000000000", tok},
		"short uuid":    {r.UUID[:35], tok},
		"long uuid":     {r.UUID + "0", tok},
		"other's token": {r.UUID, otherTok},
		"swapped":       {other.UUID, tok},
	} {
		if _, err := s.Authenticate(tc[0], tc[1]); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTokensAreKeptHashed(t *testing.T) {
	s, _ := newStore(Config{})
	rt := reg(t, s, "o/r", false)
	r, tok, _ := s.Register(RegisterRequest{Name: "a", Token: rt})
	if len(rt) != 64 || len(tok) != 64 {
		t.Fatalf("token lengths %d %d", len(rt), len(tok))
	}
	dump := fmt.Sprintf("%+v %#v", s.regs, s.runners)
	for name, secret := range map[string]string{"registration": rt, "runner": tok} {
		if strings.Contains(dump, secret) {
			t.Errorf("the %s token is in the store in plaintext", name)
		}
	}
	if strings.Contains(fmt.Sprintf("%+v", r), tok) {
		t.Error("Runner carries the token")
	}
	if s.runners[r.UUID].tokenHash != sha256.Sum256([]byte(tok)) {
		t.Error("runner token is not stored as sha256")
	}
}

func TestRegisterValidation(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	list := func(n, each int) []string {
		l := make([]string, n)
		for i := range l {
			l[i] = long(each)
		}
		return l
	}
	ok := RegisterRequest{Name: long(MaxNameBytes), Version: long(MaxVersionBytes),
		Labels: list(MaxLabels, MaxLabelBytes), Caps: list(MaxCapabilities, MaxCapabilityLen)}
	cases := map[string]func(*RegisterRequest){
		"empty name":     func(r *RegisterRequest) { r.Name = "" },
		"long name":      func(r *RegisterRequest) { r.Name = long(MaxNameBytes + 1) },
		"control name":   func(r *RegisterRequest) { r.Name = "a\nb" },
		"del name":       func(r *RegisterRequest) { r.Name = "a\x7fb" },
		"utf8 name":      func(r *RegisterRequest) { r.Name = "\xff" },
		"long version":   func(r *RegisterRequest) { r.Version = long(MaxVersionBytes + 1) },
		"many labels":    func(r *RegisterRequest) { r.Labels = list(MaxLabels+1, 1) },
		"long label":     func(r *RegisterRequest) { r.Labels = list(1, MaxLabelBytes+1) },
		"control label":  func(r *RegisterRequest) { r.Labels = []string{"a\x00"} },
		"many caps":      func(r *RegisterRequest) { r.Caps = list(MaxCapabilities+1, 1) },
		"long cap":       func(r *RegisterRequest) { r.Caps = list(1, MaxCapabilityLen+1) },
		"control cap":    func(r *RegisterRequest) { r.Caps = []string{"\t"} },
		"control vers.":  func(r *RegisterRequest) { r.Version = "v\r" },
		"utf8 in a list": func(r *RegisterRequest) { r.Caps = []string{"\xc3"} },
	}
	s, _ := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	for name, mut := range cases {
		req := ok
		req.Token = tok
		mut(&req)
		if _, _, err := s.Register(req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// refused requests do not consume the token
	req := ok
	req.Token = tok
	if _, _, err := s.Register(req); err != nil {
		t.Fatalf("limits as they are: %v", err)
	}
	// non-ASCII printable text is fine
	r, _, err := s.Register(RegisterRequest{Name: "runner-é", Token: reg(t, s, "o/r", false), Labels: []string{"ubuntu-latest:host"}})
	if err != nil || r.Name != "runner-é" {
		t.Fatalf("unicode name: %v", err)
	}
}

func TestNameUniquePerScope(t *testing.T) {
	s, _ := newStore(Config{})
	a, _, _ := s.Register(RegisterRequest{Name: "n", Token: reg(t, s, "o/r1", false)})
	if _, _, err := s.Register(RegisterRequest{Name: "n", Token: reg(t, s, "o/r1", false)}); !errors.Is(err, ErrNameInUse) {
		t.Fatalf("same scope: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "n", Token: reg(t, s, "o/r2", false)}); err != nil {
		t.Fatalf("other scope: %v", err)
	}
	s.Revoke(a.UUID)
	if _, _, err := s.Register(RegisterRequest{Name: "n", Token: reg(t, s, "o/r1", false)}); err != nil {
		t.Fatalf("name of a revoked runner: %v", err)
	}
}

func TestPendingCapPerScope(t *testing.T) {
	s, _ := newStore(Config{MaxPending: 2, RegisterBurst: 100})
	for i := 0; i < 2; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: fmt.Sprint("n", i), Token: reg(t, s, "o/r", false)}); err != nil {
			t.Fatal(err)
		}
	}
	tok := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "n2", Token: tok}); !errors.Is(err, ErrLimit) {
		t.Fatalf("third pending: %v", err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "x", Token: reg(t, s, "o/other", false)}); err != nil {
		t.Fatalf("another scope shares the cap: %v", err)
	}
	// declaring one frees a slot; the refused token was not consumed
	rs := s.runnersOf("o/r")
	if _, err := s.Declare(rs[0][0], rs[0][1], "v", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "n2", Token: tok}); err != nil {
		t.Fatalf("after a declare: %v", err)
	}
}

// runnersOf is a test helper: uuid and a fresh token of each runner of scope,
// in name order. Rotation is not allowed for ephemeral runners, so it sets one.
func (s *Store) runnersOf(scope string) [][2]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][2]string
	for _, name := range []string{"n0", "n1"} {
		for _, r := range s.runners {
			if r.Scope == scope && r.Name == name {
				tok := strings.Repeat("ab", TokenBytes)
				r.tokenHash = hashOf(tok)
				out = append(out, [2]string{r.UUID, tok})
			}
		}
	}
	return out
}

func TestRunnerAndTokenCaps(t *testing.T) {
	s, _ := newStore(Config{MaxRunners: 1, RegisterBurst: 100})
	tok := reg(t, s, "o/r", false)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Register(RegisterRequest{Name: "b", Token: tok}); !errors.Is(err, ErrLimit) {
		t.Fatalf("runner cap: %v", err)
	}

	s, c := newStore(Config{MaxRegTokens: 2})
	reg(t, s, "o/r", false)
	reg(t, s, "o/r", false)
	if _, err := s.IssueRegistration("o/r", 0, false); !errors.Is(err, ErrLimit) {
		t.Fatalf("token cap: %v", err)
	}
	c.advance(time.Hour) // both expired: purged on the next issue
	if _, err := s.IssueRegistration("o/r", 0, false); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	if _, n := s.Len(); n != 1 {
		t.Fatalf("%d tokens held after the purge", n)
	}
}

func TestUsedTokensArePurgedAfterTheWindow(t *testing.T) {
	s, c := newStore(Config{})
	tok := reg(t, s, "o/r", false)
	s.Register(RegisterRequest{Name: "a", Token: tok})
	c.advance(61 * time.Second)
	reg(t, s, "o/r", false)
	if _, n := s.Len(); n != 1 {
		t.Fatalf("used token kept: %d", n)
	}
	// but inside the window it is kept
	s, c = newStore(Config{})
	tok = reg(t, s, "o/r", false)
	s.Register(RegisterRequest{Name: "a", Token: tok})
	c.advance(60 * time.Second)
	reg(t, s, "o/r", false)
	if _, n := s.Len(); n != 2 {
		t.Fatalf("used token purged inside the window: %d", n)
	}
}

func TestRegisterRateLimit(t *testing.T) {
	s, c := newStore(Config{RegisterBurst: 3, RegisterPerSec: 2})
	// The limiter is charged by VALID tokens only; an empty name is refused
	// after the charge and leaves the token unused.
	bad := RegisterRequest{Name: "", Token: reg(t, s, "o/r", false)}
	for i := 0; i < 3; i++ {
		if _, _, err := s.Register(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if _, _, err := s.Register(bad); !errors.Is(err, ErrRate) {
		t.Fatalf("over the burst: %v", err)
	}
	c.advance(500 * time.Millisecond) // one token
	if _, _, err := s.Register(bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("after 0.5s: %v", err)
	}
	if _, _, err := s.Register(bad); !errors.Is(err, ErrRate) {
		t.Fatalf("one token only: %v", err)
	}
	c.advance(time.Hour)                // refill is capped at the burst
	bad.Token = reg(t, s, "o/r", false) // the first token has expired
	for i := 0; i < 3; i++ {
		if _, _, err := s.Register(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("after refill, call %d: %v", i, err)
		}
	}
	if _, _, err := s.Register(bad); !errors.Is(err, ErrRate) {
		t.Fatalf("the refill exceeded the burst: %v", err)
	}
}

func TestMalformedRegistrationTokenIsRefusedBeforeTheRateLimit(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 1})
	for i := 0; i < 5; i++ {
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: "short"}); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%d: %v", i, err)
		}
	}
}

func TestDeclareStoresOnlyForTheOwner(t *testing.T) {
	s, _ := newStore(Config{})
	a, at, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false), Labels: []string{"old"}})
	b, bt, _ := s.Register(RegisterRequest{Name: "b", Token: reg(t, s, "o/r", false), Labels: []string{"keep"}})
	r, err := s.Declare(a.UUID, at, "v2", []string{"x", "y"}, []string{"c"})
	if err != nil {
		t.Fatal(err)
	}
	if r.UUID != a.UUID || r.Version != "v2" || len(r.Labels) != 2 || r.Caps[0] != "c" || !r.Declared {
		t.Fatalf("%+v", r)
	}
	got, _ := s.Authenticate(b.UUID, bt)
	if got.Version != "" || got.Labels[0] != "keep" || got.Declared {
		t.Fatalf("declare for a changed another runner: %+v", got)
	}
	// someone else's token cannot declare for a
	if _, err := s.Declare(a.UUID, bt, "evil", nil, nil); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("declare with another's token: %v", err)
	}
	// refused input leaves the runner unchanged
	if _, err := s.Declare(a.UUID, at, strings.Repeat("v", MaxVersionBytes+1), nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("long version: %v", err)
	}
	if _, err := s.Declare(a.UUID, at, "v", make([]string, MaxLabels+1), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("many labels: %v", err)
	}
	if _, err := s.Declare(a.UUID, at, "v", nil, make([]string, MaxCapabilities+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("many caps: %v", err)
	}
	now, _ := s.Authenticate(a.UUID, at)
	if now.Version != "v2" {
		t.Fatalf("refused declare changed the runner: %+v", now)
	}
}

func TestReturnedRunnersAreCopies(t *testing.T) {
	s, _ := newStore(Config{})
	r, tok, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false), Labels: []string{"l"}, Caps: []string{"c"}})
	r.Labels[0], r.Caps[0] = "mut", "mut"
	got, _ := s.Authenticate(r.UUID, tok)
	if got.Labels[0] != "l" || got.Caps[0] != "c" {
		t.Fatalf("a caller changed the store: %+v", got)
	}
	got.Labels[0] = "mut"
	again, _ := s.Authenticate(r.UUID, tok)
	if again.Labels[0] != "l" {
		t.Fatal("Authenticate shares the slice")
	}
	in := []string{"l"}
	s2, _ := newStore(Config{})
	r2, tok2, _ := s2.Register(RegisterRequest{Name: "a", Token: reg(t, s2, "o/r", false), Labels: in})
	in[0] = "mut"
	got2, _ := s2.Authenticate(r2.UUID, tok2)
	if got2.Labels[0] != "l" {
		t.Fatal("the store kept the caller's slice")
	}
	declared := []string{"d"}
	if _, err := s2.Declare(r2.UUID, tok2, "v", declared, declared); err != nil {
		t.Fatal(err)
	}
	declared[0] = "mut"
	got2, _ = s2.Authenticate(r2.UUID, tok2)
	if got2.Labels[0] != "d" || got2.Caps[0] != "d" {
		t.Fatal("Declare kept the caller's slice")
	}
}

func TestUUIDAndTokensAreDistinctAndWellFormed(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 100, MaxPending: 100})
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		r, tok, err := s.Register(RegisterRequest{Name: fmt.Sprint("n", i), Token: reg(t, s, "o/r", false)})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.UUID) != 36 || r.UUID[14] != '4' || !strings.Contains("89ab", string(r.UUID[19])) {
			t.Fatalf("uuid %q", r.UUID)
		}
		for _, k := range []string{r.UUID, tok} {
			if seen[k] {
				t.Fatalf("repeated %q", k)
			}
			seen[k] = true
		}
		if r.ID != int64(i+1) {
			t.Fatalf("id %d", r.ID)
		}
	}
}

func TestRandomFailureRegistersNothing(t *testing.T) {
	// the registration token is issued with a good source; the runner's draws fail
	good := &counter{}
	r := &switchable{src: good}
	s, _ := newStore(Config{Rand: r})
	tok := reg(t, s, "o/r", false)
	r.src = failing{}
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("dead source: %v", err)
	}
	if n, _ := s.Len(); n != 0 {
		t.Fatal("a runner was made without randomness")
	}
	r.src = good
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err != nil {
		t.Fatalf("the token was consumed by a failed attempt: %v", err)
	}
}

type switchable struct{ src io.Reader }

func (s *switchable) Read(p []byte) (int, error) { return s.src.Read(p) }

// failOnce is a random source that fails on exactly one read: the nth from
// the moment it is armed.
type failOnce struct {
	src          io.Reader
	calls, onNth int
}

func (f *failOnce) arm(nth int) { f.calls, f.onNth = 0, nth }

func (f *failOnce) Read(p []byte) (int, error) {
	f.calls++
	if f.calls == f.onNth {
		return 0, io.ErrUnexpectedEOF
	}
	return f.src.Read(p)
}

// Every draw is checked: a failure of any one of them, alone, is an error and
// leaves nothing half done.
func TestEveryRandomDrawIsChecked(t *testing.T) {
	for nth := 1; nth <= 2; nth++ { // Register draws a token, then a uuid
		src := &failOnce{src: &counter{}}
		s, _ := newStore(Config{Rand: src})
		tok := reg(t, s, "o/r", false)
		src.arm(nth)
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err == nil || errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("draw %d failed: %v", nth, err)
		}
		if n, _ := s.Len(); n != 0 {
			t.Fatalf("draw %d: a runner was made", nth)
		}
		if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err != nil {
			t.Fatalf("draw %d: the token was spent by the failure: %v", nth, err)
		}
	}
	// the retry draws one token
	src := &failOnce{src: &counter{}}
	s, _ := newStore(Config{Rand: src})
	tok := reg(t, s, "o/r", false)
	r, t1, _ := s.Register(RegisterRequest{Name: "a", Token: tok})
	src.arm(1)
	if _, _, err := s.Register(RegisterRequest{Name: "a", Token: tok}); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("retry draw failed: %v", err)
	}
	if _, err := s.Authenticate(r.UUID, t1); err != nil {
		t.Fatalf("a failed retry replaced the token: %v", err)
	}
	// so does a rotation
	p := reg(t, s, "o/r", true)
	pr, pt, _ := s.Register(RegisterRequest{Name: "p", Token: p})
	src.arm(1)
	if _, err := s.Rotate(pr.UUID); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("rotate draw failed: %v", err)
	}
	if _, err := s.Authenticate(pr.UUID, pt); err != nil {
		t.Fatalf("a failed rotation replaced the token: %v", err)
	}
}

// A credential of the wrong length is refused before it is hashed: an attacker
// does not get a 64 KiB SHA-256 per request for free.
func TestWrongLengthCredentialsAreNotHashed(t *testing.T) {
	s, _ := newStore(Config{})
	r, tok, _ := s.Register(RegisterRequest{Name: "a", Token: reg(t, s, "o/r", false)})
	long := strings.Repeat("0", 4096)
	for name, args := range map[string][2]string{
		"long token": {r.UUID, long},
		"long uuid":  {long, tok},
	} {
		if n := testing.AllocsPerRun(20, func() { s.Authenticate(args[0], args[1]) }); n != 0 {
			t.Errorf("%s: %v allocations: the credential was hashed", name, n)
		}
		if _, err := s.Authenticate(args[0], args[1]); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConcurrentRegisterConsumesOnce(t *testing.T) {
	s, _ := newStore(Config{RegisterBurst: 1000, RegisterPerSec: 1000})
	tok := reg(t, s, "o/r", false)
	const n = 32
	res := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			_, _, err := s.Register(RegisterRequest{Name: fmt.Sprint("n", i), Token: tok})
			res <- err
		}(i)
	}
	ok := 0
	for i := 0; i < n; i++ {
		if <-res == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d registrations from one token", ok)
	}
}

func TestDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.Now == nil || c.Rand == nil || c.DefaultTTL != time.Hour || c.MaxTTL != 24*time.Hour ||
		c.RetryWindow != time.Minute || c.MaxPending != 64 || c.MaxRunners != 4096 ||
		c.MaxRegTokens != 4096 || c.RegisterBurst != 20 || c.RegisterPerSec != 5 {
		t.Fatalf("%+v", c)
	}
	k := Config{DefaultTTL: 1, MaxTTL: 2, RetryWindow: 3, MaxPending: 4, MaxRunners: 5, MaxRegTokens: 6, RegisterBurst: 7, RegisterPerSec: 8}.withDefaults()
	if k.DefaultTTL != 1 || k.MaxTTL != 2 || k.RetryWindow != 3 || k.MaxPending != 4 || k.MaxRunners != 5 ||
		k.MaxRegTokens != 6 || k.RegisterBurst != 7 || k.RegisterPerSec != 8 {
		t.Fatalf("%+v", k)
	}
}

// With the real clock and the real random source (the defaults) a store works.
func TestDefaultSourcesWork(t *testing.T) {
	s := New(Config{})
	tok, err := s.IssueRegistration("o/r", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	r, rt, err := s.Register(RegisterRequest{Name: "a", Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(r.UUID, rt); err != nil {
		t.Fatal(err)
	}
}
