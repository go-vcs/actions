// Package tokenstore holds the credentials of the runner protocol: registration
// tokens and runner tokens (design m5-runner-protocol.md, section 2).
//
// Every token is 256 random bits, handed out once, and kept only as its SHA-256
// hash. SHA-256 rather than a slow password hash because a token is not a
// password: it is uniformly random and as long as the hash, so there is no
// dictionary to slow a guesser down over, and a salt would add nothing. What
// the hash buys is that a read of the store (a dump, a log, a core file) does
// not hand out a usable credential. A presented token is hashed and compared
// with the stored hash in constant time (crypto/subtle).
//
// The rules are stricter than Gitea's:
//
//   - a registration token is single use and expires (Gitea checks neither);
//   - a runner is ephemeral unless the registration token was issued with the
//     explicit persistent opt-in, whatever the runner asks for (the runner only
//     logs a mismatch: gitea.com/gitea/runner v6.0.1 internal/app/cmd/register.go:397-400);
//   - an ephemeral runner's token is revoked when its task ends (TaskEnded);
//   - a runner is only ever read or changed through its own uuid and token.
//
// A Store is safe for concurrent use.
package tokenstore

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"
)

// Errors. Their text is fixed: nothing a caller sent is echoed.
var (
	// ErrUnauthenticated is every failure of a credential: unknown, malformed,
	// used, expired or revoked. One answer, so it is no oracle for which.
	ErrUnauthenticated = errors.New("invalid credentials")
	// ErrNameInUse: a live runner of the scope already has this name.
	ErrNameInUse = errors.New("runner name already in use")
	// ErrLimit: a cap of the store (pending runners, runners, tokens) is reached.
	ErrLimit = errors.New("limit reached")
	// ErrRate: Register is called faster than the store allows.
	ErrRate = errors.New("too many registrations")
	// ErrInvalid: a field of the request is out of bounds.
	ErrInvalid = errors.New("invalid request")
)

// Bounds on what a runner may send (checked by Register and Declare).
const (
	MaxNameBytes     = 128
	MaxVersionBytes  = 64
	MaxLabels        = 64
	MaxLabelBytes    = 256
	MaxCapabilities  = 16
	MaxCapabilityLen = 64
	TokenBytes       = 32 // random bytes of every token
	tokenHexLen      = 2 * TokenBytes
	uuidLen          = 36
)

// Config bounds the store. The zero value of a field is replaced by its default.
type Config struct {
	Now  func() time.Time // default time.Now
	Rand io.Reader        // default crypto/rand.Reader

	DefaultTTL     time.Duration // registration token lifetime when none is asked: 1h
	MaxTTL         time.Duration // longest lifetime an admin may ask for: 24h
	RetryWindow    time.Duration // a lost Register response may be retried this long: 60s
	PendingTTL     time.Duration // a registered runner that has not declared is reclaimed after: 1h
	MaxPending     int           // registered, not yet declared runners per scope: 64
	MaxRunners     int           // live runners in all: 4096
	MaxRegTokens   int           // unexpired, unused registration tokens in all: 4096
	RegisterBurst  int           // Register calls allowed at once: 20
	RegisterPerSec int           // and sustained: 5
}

func (c Config) withDefaults() Config {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Rand == nil {
		c.Rand = rand.Reader
	}
	def := func(p *int, v int) {
		if *p <= 0 {
			*p = v
		}
	}
	defd := func(p *time.Duration, v time.Duration) {
		if *p <= 0 {
			*p = v
		}
	}
	defd(&c.DefaultTTL, time.Hour)
	defd(&c.MaxTTL, 24*time.Hour)
	defd(&c.RetryWindow, 60*time.Second)
	defd(&c.PendingTTL, time.Hour)
	def(&c.MaxPending, 64)
	def(&c.MaxRunners, 4096)
	def(&c.MaxRegTokens, 4096)
	def(&c.RegisterBurst, 20)
	def(&c.RegisterPerSec, 5)
	return c
}

type hash [sha256.Size]byte

func hashOf(token string) hash { return sha256.Sum256([]byte(token)) }

func equal(a, b hash) bool { return subtle.ConstantTimeCompare(a[:], b[:]) == 1 }

type regToken struct {
	hash       hash
	scope      string
	expires    time.Time
	persistent bool
	// refusals meters the refusals (a cap or the name) of THIS token, so a token
	// refused in a loop drains only its own budget, never the scope's acceptance
	// budget or another token's. It dies with the token.
	refusals *bucket
	// set when consumed
	used       bool
	usedAt     time.Time
	runnerUUID string
	name       string
}

// Runner is what the store knows of a runner; it never holds the token.
type Runner struct {
	ID         int64
	UUID       string
	Name       string
	Scope      string
	Version    string
	Labels     []string
	Caps       []string
	Ephemeral  bool
	Declared   bool
	Registered time.Time
}

type runner struct {
	Runner
	tokenHash hash
}

// Store is the token store. Create one with New.
type Store struct {
	cfg Config

	mu      sync.Mutex
	regs    map[hash]*regToken
	runners map[string]*runner // by uuid
	nextID  int64
	buckets map[string]*bucket // acceptance budget, by scope
}

// New returns an empty store.
func New(cfg Config) *Store {
	cfg = cfg.withDefaults()
	return &Store{
		cfg:     cfg,
		regs:    map[hash]*regToken{},
		runners: map[string]*runner{},
		buckets: map[string]*bucket{},
	}
}

func (s *Store) newToken() (string, error) {
	var b [TokenBytes]byte
	if _, err := io.ReadFull(s.cfg.Rand, b[:]); err != nil {
		return "", fmt.Errorf("tokenstore: random source: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Store) newUUID() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(s.cfg.Rand, b[:]); err != nil {
		return "", fmt.Errorf("tokenstore: random source: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// IssueRegistration makes a registration token for scope (a repository or an
// organization, opaque to the store) valid for ttl (0 = DefaultTTL, at most
// MaxTTL). persistent is the admin's explicit opt-in for a runner that keeps
// serving jobs; without it the runner is ephemeral. The token is returned
// once; the store keeps its hash.
func (s *Store) IssueRegistration(scope string, ttl time.Duration, persistent bool) (string, error) {
	if scope == "" || len(scope) > 256 || !utf8.ValidString(scope) || ttl < 0 || ttl > s.cfg.MaxTTL {
		return "", ErrInvalid
	}
	if ttl == 0 {
		ttl = s.cfg.DefaultTTL
	}
	tok, err := s.newToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	for h, r := range s.regs { // expired and long-used entries go; amortised by the cap below
		if !now.Before(r.expires) || (r.used && now.Sub(r.usedAt) > s.cfg.RetryWindow) {
			delete(s.regs, h)
		}
	}
	for sc, b := range s.buckets { // a bucket that has refilled is the same as none
		if s.refilled(b, now) >= float64(s.cfg.RegisterBurst) {
			delete(s.buckets, sc)
		}
	}
	if len(s.regs) >= s.cfg.MaxRegTokens {
		return "", ErrLimit
	}
	h := hashOf(tok)
	s.regs[h] = &regToken{hash: h, scope: scope, expires: now.Add(ttl), persistent: persistent}
	return tok, nil
}

// RevokeRegistrationToken withdraws a registration token that has not been
// used (the admin's way to cancel one that leaked or was issued by mistake). It
// reports whether a live token was removed. A token already used is left alone:
// its runner is revoked with Revoke.
func (s *Store) RevokeRegistrationToken(token string) bool {
	if len(token) != tokenHexLen {
		return false
	}
	h := hashOf(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	if reg, ok := s.regs[h]; ok && !reg.used {
		delete(s.regs, h)
		return true
	}
	return false
}

// RegisterRequest is what the runner sends to Register.
type RegisterRequest struct {
	Name      string
	Token     string
	Version   string
	Labels    []string
	Ephemeral bool // what the runner asks for; ignored unless the token allows persistent
	Caps      []string
}

func validText(s string, max int) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r < 0x20, r >= 0x7f && r <= 0x9f, // C0, DEL, C1
			r == 0x2028, r == 0x2029, // line and paragraph separators
			r >= 0x202a && r <= 0x202e, // bidi embeddings and overrides
			r >= 0x2066 && r <= 0x2069: // bidi isolates
			return false
		}
	}
	return true
}

func validList(l []string, n, each int) bool {
	if len(l) > n {
		return false
	}
	for _, s := range l {
		if !validText(s, each) {
			return false
		}
	}
	return true
}

// bucket is the token bucket of one scope.
type bucket struct {
	tokens float64
	last   time.Time
}

// refilled is what the bucket holds at now, capped at the burst.
func (s *Store) refilled(b *bucket, now time.Time) float64 {
	t := b.tokens + now.Sub(b.last).Seconds()*float64(s.cfg.RegisterPerSec)
	if burst := float64(s.cfg.RegisterBurst); t > burst {
		t = burst
	}
	return t
}

// empty reports, without charging, that b (nil = untouched = full) holds less
// than one registration.
func (s *Store) empty(b *bucket, now time.Time) bool {
	return b != nil && s.refilled(b, now) < 1
}

// refund gives back one charge taken by take in the same locked step.
func (s *Store) refund(scope string) {
	if b := s.buckets[scope]; b != nil {
		b.tokens++
	}
}

// allow charges the scope's acceptance bucket: one scope cannot take another's share.
func (s *Store) allow(scope string, now time.Time) bool {
	b := s.buckets[scope]
	if b == nil {
		b = &bucket{tokens: float64(s.cfg.RegisterBurst), last: now}
		s.buckets[scope] = b
	}
	return s.take(b, now)
}

// take charges one registration to b.
func (s *Store) take(b *bucket, now time.Time) bool {
	b.tokens, b.last = s.refilled(b, now), now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Register consumes a registration token and makes a runner. It returns the
// runner and its token, in plaintext, this once.
//
// A token is single use. The one exception is the retry of a lost response:
// the same token with the same name, within RetryWindow of the first use,
// answers with the same runner (same id and uuid) and a NEW runner token,
// replacing the first, which nobody received. A store that kept the token in
// plaintext could repeat it; this one cannot, and need not. Anyone who holds
// the registration token and the name inside that window could do the same, and
// would invalidate the first runner's token, which then fails closed.
func (s *Store) Register(req RegisterRequest) (Runner, string, error) {
	if len(req.Token) != tokenHexLen {
		return Runner{}, "", ErrUnauthenticated // not one of ours: no need to hash it
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	// The token is validated, and so are the request and the single-use rule,
	// BEFORE anything is charged: a caller with no credential (or one that only
	// replays a spent token or sends a bad name) drains nothing. Two budgets
	// follow. The acceptance budget is per scope, charged only for a registration
	// that is accepted (or a retry), so one tenant cannot drain another's and a
	// refused attempt cannot drain it. The refusal budget is per TOKEN, charged by
	// each cap or name refusal, so a token refused in a loop meters only itself and
	// is answered ErrRate without the runner scans once it is empty. The lookup is
	// by the hash of the presented value, so its time depends on nothing secret.
	h := hashOf(req.Token)
	reg, ok := s.regs[h]
	if !ok || !equal(reg.hash, h) || !now.Before(reg.expires) {
		return Runner{}, "", ErrUnauthenticated
	}
	if req.Name == "" || !validText(req.Name, MaxNameBytes) || !validText(req.Version, MaxVersionBytes) ||
		!validList(req.Labels, MaxLabels, MaxLabelBytes) || !validList(req.Caps, MaxCapabilities, MaxCapabilityLen) {
		return Runner{}, "", ErrInvalid
	}
	if reg.used {
		r := s.runners[reg.runnerUUID]
		// Once the runner has Declared its first response provably arrived, so
		// the retry exception is closed; a runner past PendingTTL is gone.
		if r == nil || r.Declared || s.pendingExpired(r, now) || reg.name != req.Name || now.Sub(reg.usedAt) > s.cfg.RetryWindow {
			return Runner{}, "", ErrUnauthenticated
		}
		if !s.allow(reg.scope, now) {
			return Runner{}, "", ErrRate
		}
		tok, err := s.newToken()
		if err != nil {
			s.refund(reg.scope)
			return Runner{}, "", err
		}
		r.tokenHash = hashOf(tok)
		return r.Runner.clone(), tok, nil
	}
	// An empty budget, the scope's acceptance budget or this token's refusal
	// budget, is answered before the scans and before the name check: no scan
	// under the store-wide lock, and no name-existence oracle. The refusal budget
	// belongs to the token, so draining it blocks only that token.
	if s.empty(s.buckets[reg.scope], now) || s.empty(reg.refusals, now) {
		return Runner{}, "", ErrRate
	}
	for id, r := range s.runners { // reclaim runners that never declared in time
		if s.pendingExpired(r, now) {
			delete(s.runners, id)
		}
	}
	// A refusal by a cap or the name is charged to the token's own refusal budget,
	// never to the scope's acceptance budget nor to another token's: refused
	// attempts are bounded per token, and they cannot drain the budget of
	// registrations that would succeed.
	refuse := func(err error) (Runner, string, error) {
		if reg.refusals == nil {
			reg.refusals = &bucket{tokens: float64(s.cfg.RegisterBurst), last: now}
		}
		s.take(reg.refusals, now)
		return Runner{}, "", err
	}
	if len(s.runners) >= s.cfg.MaxRunners {
		return refuse(ErrLimit)
	}
	pending := 0
	for _, r := range s.runners {
		if r.Scope != reg.scope {
			continue
		}
		if r.Name == req.Name {
			return refuse(ErrNameInUse)
		}
		if !r.Declared {
			pending++
		}
	}
	if pending >= s.cfg.MaxPending {
		return refuse(ErrLimit)
	}
	// The acceptance charge sits in this same locked step as the checks above and
	// the insertion below: no window between check and charge. It is refunded if
	// the random source fails, so nothing is charged for a registration not made.
	if !s.allow(reg.scope, now) {
		return Runner{}, "", ErrRate
	}
	tok, err := s.newToken()
	if err != nil {
		s.refund(reg.scope)
		return Runner{}, "", err
	}
	id, err := s.newUUID()
	if err != nil {
		s.refund(reg.scope)
		return Runner{}, "", err
	}
	s.nextID++
	r := &runner{
		Runner: Runner{
			ID: s.nextID, UUID: id, Name: req.Name, Scope: reg.scope, Version: req.Version,
			Labels: append([]string(nil), req.Labels...), Caps: append([]string(nil), req.Caps...),
			Ephemeral:  req.Ephemeral || !reg.persistent,
			Registered: now,
		},
		tokenHash: hashOf(tok),
	}
	s.runners[id] = r
	reg.used, reg.usedAt, reg.runnerUUID, reg.name = true, now, id, req.Name
	return r.Runner.clone(), tok, nil
}

func (r Runner) clone() Runner {
	r.Labels = append([]string(nil), r.Labels...)
	r.Caps = append([]string(nil), r.Caps...)
	return r
}

// dummy is compared against when the uuid is unknown, so a miss costs what a
// hit costs.
var dummy hash

// pendingExpired: a runner registered and never declared within PendingTTL.
func (s *Store) pendingExpired(r *runner, now time.Time) bool {
	return !r.Declared && now.Sub(r.Registered) > s.cfg.PendingTTL
}

func (s *Store) auth(uuid, token string) (*runner, error) {
	if len(uuid) != uuidLen || len(token) != tokenHexLen {
		return nil, ErrUnauthenticated
	}
	h := hashOf(token)
	r := s.runners[uuid]
	want := dummy
	if r != nil {
		want = r.tokenHash
	}
	// A revoked or reclaimed runner is not in the map, so it fails closed here.
	if !equal(want, h) || r == nil {
		return nil, ErrUnauthenticated
	}
	if s.pendingExpired(r, s.cfg.Now()) {
		delete(s.runners, uuid)
		return nil, ErrUnauthenticated
	}
	return r, nil
}

// Authenticate checks a runner's uuid and token (the x-runner-uuid and
// x-runner-token headers) and returns that runner.
func (s *Store) Authenticate(uuid, token string) (Runner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.auth(uuid, token)
	if err != nil {
		return Runner{}, err
	}
	return r.Runner.clone(), nil
}

// Declare sets the version, labels and capabilities of the runner that owns
// uuid and token, and nothing else: the runner is named by its credentials, never
// by the request, so it can only declare for itself.
func (s *Store) Declare(uuid, token, version string, labels, caps []string) (Runner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.auth(uuid, token)
	if err != nil {
		return Runner{}, err
	}
	if !validText(version, MaxVersionBytes) || !validList(labels, MaxLabels, MaxLabelBytes) || !validList(caps, MaxCapabilities, MaxCapabilityLen) {
		return Runner{}, ErrInvalid
	}
	r.Version = version
	r.Labels = append([]string(nil), labels...)
	r.Caps = append([]string(nil), caps...)
	r.Declared = true
	return r.Runner.clone(), nil
}

// TaskEnded is called when the runner's task ends: an ephemeral runner's token
// is revoked, so its next call is Unauthenticated, which the runner treats as
// fatal (gitea.com/gitea/runner v6.0.1 internal/app/poll/poller.go:385). A
// persistent runner is untouched. It reports whether the runner was revoked.
func (s *Store) TaskEnded(uuid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runners[uuid]; r != nil && r.Ephemeral {
		delete(s.runners, uuid) // gone, so it no longer counts against MaxRunners and its token fails closed
		return true
	}
	return false
}

// Revoke is the admin's removal of a runner of either kind.
func (s *Store) Revoke(uuid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runners[uuid]; ok {
		delete(s.runners, uuid)
		return true
	}
	return false
}

// Rotate gives a persistent runner a new token and kills the old one. An
// ephemeral runner is not rotated: it is revoked when its task ends.
func (s *Store) Rotate(uuid string) (string, error) {
	tok, err := s.newToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runners[uuid]
	if r == nil || r.Ephemeral {
		return "", ErrUnauthenticated
	}
	r.tokenHash = hashOf(tok)
	return tok, nil
}

// Len reports the live runners and the registration tokens held, for tests and metrics.
func (s *Store) Len() (runners, regTokens int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runners), len(s.regs)
}
