package sdnauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/bloXroute-Labs/bxcommon-go/v2/sdnsdk"
	bxtypes "github.com/bloXroute-Labs/bxcommon-go/v2/types"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"golang.org/x/sync/singleflight"
)

// Verdict is the outcome of verifying one set of credentials.
type Verdict int

const (
	// Unavailable means the SDN could not answer: timeout, network error, 5xx or an
	// unreadable response. What to do then is the caller's decision. It is the zero
	// value, so a Verdict nobody set never reads as Verified.
	Unavailable Verdict = iota
	// Verified means the SDN accepted the secret.
	Verified
	// Invalid means the account does not exist, the secret is wrong, or the SDN considers the
	// account invalid. Answer 401.
	Invalid
	// RateLimited means the SDN answered 429. Answer 429, retry later.
	RateLimited
	// Failed means the SDN refused the call itself with a 4xx other than 429: a bug or a
	// misconfiguration. Fail closed.
	Failed
)

func (v Verdict) String() string {
	switch v {
	case Verified:
		return "verified"
	case Invalid:
		return "invalid"
	case RateLimited:
		return "rate_limited"
	case Unavailable:
		return "unavailable"
	case Failed:
		return "failed"
	default:
		return "unknown"
	}
}

// Credentials are the account id and secret a client presented. Secret is sensitive: never log
// it, never store it.
type Credentials struct {
	AccountID bxtypes.AccountID
	Secret    string
}

// String hides the secret, so printing Credentials by accident does not leak it.
func (c Credentials) String() string {
	return fmt.Sprintf("Credentials{AccountID: %s, Secret: <redacted>}", c.AccountID)
}

// GoString hides the secret from %#v as well.
func (c Credentials) GoString() string { return c.String() }

// Verifier asks the SDN whether a secret is right; sdnsdk.AccountVerifier is the one to use. It
// returns nil when the secret is right, sdnsdk.ErrInvalidCredentials when it is not, and any other
// error when there is no verdict (a *sdnsdk.StatusError is classified by its status code).
type Verifier interface {
	AuthorizeAccount(ctx context.Context, accountID bxtypes.AccountID, secretHash string) error
}

// Result describes one Verify call, for metrics.
type Result struct {
	Verdict Verdict
	// Cached is true when the verdict came from the credential cache, with no SDN call.
	Cached bool
	// Stale is true when Verified was served from an expired positive entry because the SDN
	// call to refresh it came back Unavailable or RateLimited (see Config.StaleGrace).
	Stale bool
}

// Metrics is told about every Verify call and, separately, about every SDN call actually made
// (concurrent misses share one). Implementations must be cheap and must not block.
type Metrics interface {
	// Observe is called once per Verify.
	Observe(Result)
	// ObserveSDNCall is called once per SDN call, with its verdict and how long it took.
	ObserveSDNCall(verdict Verdict, duration time.Duration)
}

// Defaults for the optional Config fields.
const (
	DefaultMaxEntries  = 100_000
	DefaultCallTimeout = 2 * time.Second
)

// Config tunes a Client. PositiveTTL and NegativeTTL are required: how long a verdict may be reused
// is each service's decision.
type Config struct {
	// PositiveTTL is how long a Verified verdict is reused.
	PositiveTTL time.Duration
	// NegativeTTL is how long an Invalid verdict is reused.
	NegativeTTL time.Duration
	// StaleGrace is how long past PositiveTTL a Verified verdict may still be served, and only
	// while the SDN cannot give a fresh answer (Unavailable, RateLimited, or the caller gave up
	// waiting). Invalid verdicts are never served stale, a Failed call never serves one (that is a
	// misconfiguration to fail on), and Evict drops stale entries too. Zero, the default,
	// turns it off.
	StaleGrace time.Duration
	// MaxEntries bounds the cache; the least recently used entry goes first.
	MaxEntries int
	// CallTimeout bounds one SDN call. It applies even when the caller's context has no
	// deadline, and it is not shortened by a caller whose request is cancelled while others
	// wait on the same call.
	CallTimeout time.Duration
	// Metrics is optional.
	Metrics Metrics
	// OnSDNAnswer, if set, is called after every SDN call that returned a definite answer
	// (Verified or Invalid) - not on cache hits, so it runs at most once per credential per TTL.
	// It runs on the request path with the Client's lock held, so that an answer
	// overtaken by Evict is never reported: it must be quick, must not block, and must not call
	// back into the Client.
	OnSDNAnswer func(creds Credentials, verdict Verdict)
	// Now is for tests; nil means time.Now.
	Now func() time.Time
}

func (c *Config) setDefaults() {
	if c.MaxEntries == 0 {
		c.MaxEntries = DefaultMaxEntries
	}
	if c.CallTimeout == 0 {
		c.CallTimeout = DefaultCallTimeout
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

func (c *Config) validate() error {
	if c.PositiveTTL <= 0 {
		return fmt.Errorf("sdnauth: PositiveTTL %v is not positive", c.PositiveTTL)
	}
	if c.NegativeTTL <= 0 {
		return fmt.Errorf("sdnauth: NegativeTTL %v is not positive", c.NegativeTTL)
	}
	if c.StaleGrace < 0 {
		return fmt.Errorf("sdnauth: StaleGrace %v is negative", c.StaleGrace)
	}
	if c.MaxEntries < 0 {
		return fmt.Errorf("sdnauth: MaxEntries %d is negative", c.MaxEntries)
	}
	if c.CallTimeout < 0 {
		return fmt.Errorf("sdnauth: CallTimeout %v is negative", c.CallTimeout)
	}
	return nil
}

type cacheKey [sha256.Size]byte

type cacheEntry struct {
	accountID bxtypes.AccountID
	verdict   Verdict // Verified or Invalid
	expires   time.Time
	// staleUntil is when a Verified entry stops being usable even as a fallback; it equals
	// expires for Invalid entries.
	staleUntil time.Time
}

type flightResult struct {
	verdict Verdict
	err     error
	cached  bool // answered from the cache by the flight's own re-check, with no SDN call
}

// Client verifies credentials against the SDN and caches the verdicts. It is safe for
// concurrent use.
type Client struct {
	verifier Verifier
	cfg      Config
	hmacKey  []byte
	flights  singleflight.Group

	mu        sync.Mutex
	cache     *simplelru.LRU[cacheKey, cacheEntry]
	byAccount map[bxtypes.AccountID]map[cacheKey]struct{}
	// gens counts Evict calls per account. An SDN call started before an Evict must not write its
	// answer afterwards, so each call carries the generation it
	// started under and its answer is dropped if that has moved on.
	gens map[bxtypes.AccountID]uint64
}

// New returns a Client that verifies through v.
func New(v Verifier, cfg Config) (*Client, error) {
	if v == nil {
		return nil, errors.New("sdnauth: nil Verifier")
	}
	cfg.setDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("sdnauth: could not generate the cache key: %w", err)
	}

	c := &Client{
		verifier:  v,
		cfg:       cfg,
		hmacKey:   key,
		byAccount: make(map[bxtypes.AccountID]map[cacheKey]struct{}),
		gens:      make(map[bxtypes.AccountID]uint64),
	}
	// The eviction callback runs with c.mu held: every cache call below is made under it.
	lru, err := simplelru.NewLRU[cacheKey, cacheEntry](cfg.MaxEntries, c.onEvictLocked)
	if err != nil {
		return nil, fmt.Errorf("sdnauth: %w", err)
	}
	c.cache = lru
	return c, nil
}

// Verify reports whether creds are valid, from the cache when it can. The error is the SDN
// call's error, for logging, and is nil whenever the verdict came from the cache or the SDN gave
// a definite answer. It never contains the secret.
func (c *Client) Verify(ctx context.Context, creds Credentials) (Verdict, error) {
	key := c.key(creds)

	if verdict, ok := c.lookup(key); ok {
		c.observe(Result{Verdict: verdict, Cached: true})
		return verdict, nil
	}

	// Callers that miss on the same credentials at the same time share one SDN call. The call
	// gets its own deadline, detached from any one caller's cancellation, so a client that hangs
	// up does not fail the call for everyone waiting on it. The flight is keyed by the account's
	// generation too, so a request after an Evict never joins a call that started before it.
	gen := c.generation(creds.AccountID)
	var flightKey [len(key) + 8]byte
	copy(flightKey[:], key[:])
	binary.BigEndian.PutUint64(flightKey[len(key):], gen)
	ch := c.flights.DoChan(string(flightKey[:]), func() (any, error) {
		// Another flight may have filled the cache between this caller's miss and now: re-check
		// before spending an SDN call (and the SDN's rate limit) on it. Only a verdict from the
		// same generation counts, so an Evict in between still forces a fresh call.
		if verdict, ok := c.lookupCurrent(key, creds.AccountID, gen); ok {
			return flightResult{verdict: verdict, cached: true}, nil
		}

		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.CallTimeout)
		defer cancel()

		start := c.cfg.Now()
		err := c.verifier.AuthorizeAccount(callCtx, creds.AccountID, creds.Secret)
		duration := c.cfg.Now().Sub(start)
		var res flightResult
		res.verdict, res.err = classify(err)
		c.settle(key, creds, res.verdict, gen)
		if c.cfg.Metrics != nil {
			c.cfg.Metrics.ObserveSDNCall(res.verdict, duration)
		}
		return res, nil
	})

	var res flightResult
	select {
	case <-ctx.Done():
		// The caller gave up; the shared call carries on for the others and still fills the
		// cache. The caller's own outcome is Unavailable.
		res = flightResult{verdict: Unavailable, err: ctx.Err()}
	case out := <-ch:
		res = out.Val.(flightResult) //nolint:forcetypeassert // the only type this Group returns
	}

	// The SDN could not give a fresh answer: fall back to a recently verified secret. Checked
	// after the call, under the lock, so an Evict that ran meanwhile is honoured.
	if (res.verdict == Unavailable || res.verdict == RateLimited) && c.lookupStale(key) {
		c.observe(Result{Verdict: Verified, Cached: true, Stale: true})
		return Verified, res.err
	}
	c.observe(Result{Verdict: res.verdict, Cached: res.cached})
	return res.verdict, res.err
}

// Evict drops every cached verdict for accountID, so its next request asks the SDN. Call it when the
// SDN pushes an update for the account.
func (c *Client) Evict(accountID bxtypes.AccountID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gens[accountID]++
	for key := range c.byAccount[accountID] {
		c.cache.Remove(key) // onEvictLocked updates byAccount
	}
}

func (c *Client) key(creds Credentials) cacheKey {
	mac := hmac.New(sha256.New, c.hmacKey)
	// Length-prefix the account id so (id, secret) pairs can never collide by shifting a
	// boundary character between the two parts.
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(creds.AccountID))) //nolint:gosec // an account id is far below 4 GiB
	mac.Write(n[:])
	mac.Write([]byte(creds.AccountID))
	mac.Write([]byte(creds.Secret))
	var k cacheKey
	copy(k[:], mac.Sum(nil))
	return k
}

func (c *Client) lookup(key cacheKey) (Verdict, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.cache.Get(key)
	if !ok {
		return 0, false
	}
	now := c.cfg.Now()
	if now.Before(entry.expires) {
		return entry.verdict, true
	}
	if !now.Before(entry.staleUntil) {
		c.cache.Remove(key)
	}
	// Still within the stale grace: kept for lookupStale, but a miss here.
	return 0, false
}

// lookupStale reports whether key holds a Verified entry that is past its TTL but still within
// the stale grace. If so it makes the entry fresh again for staleRetryInterval (never past the
// grace), so that while the SDN is in trouble each credential retries it at most that often and
// its other requests do not each wait out a call.
func (c *Client) lookupStale(key cacheKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.cache.Peek(key)
	now := c.cfg.Now()
	if !ok || entry.verdict != Verified || !now.Before(entry.staleUntil) {
		return false
	}
	entry.expires = now.Add(staleRetryInterval)
	if entry.expires.After(entry.staleUntil) {
		entry.expires = entry.staleUntil
	}
	c.cache.Add(key, entry) // same key: replaces in place, no eviction callback
	return true
}

// staleRetryInterval is how long a stale-served Verified verdict counts as fresh before the
// next attempt to refresh it from the SDN.
const staleRetryInterval = 5 * time.Second

// lookupCurrent is lookup for a flight: a hit counts only while the account is still at gen.
func (c *Client) lookupCurrent(key cacheKey, accountID bxtypes.AccountID, gen uint64) (Verdict, bool) {
	verdict, ok := c.lookup(key)
	if !ok {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return verdict, c.gens[accountID] == gen
}

func (c *Client) generation(accountID bxtypes.AccountID) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gens[accountID]
}

// settle applies one SDN answer to the cache, unless the account was evicted since the call
// started (gen): a definite answer is cached and reported to OnSDNAnswer, and Failed drops any
// cached entry for the credentials, which ends their stale grace.
func (c *Client) settle(key cacheKey, creds Credentials, verdict Verdict, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gens[creds.AccountID] != gen {
		return
	}
	switch verdict {
	case Verified, Invalid:
	case Failed:
		c.cache.Remove(key) // onEvictLocked updates byAccount
		return
	default:
		return
	}

	now := c.cfg.Now()
	entry := cacheEntry{accountID: creds.AccountID, verdict: verdict}
	if verdict == Invalid {
		entry.expires = now.Add(c.cfg.NegativeTTL)
		entry.staleUntil = entry.expires
	} else {
		entry.expires = now.Add(c.cfg.PositiveTTL)
		entry.staleUntil = entry.expires.Add(c.cfg.StaleGrace)
	}
	c.cache.Add(key, entry)
	keys := c.byAccount[creds.AccountID]
	if keys == nil {
		keys = make(map[cacheKey]struct{})
		c.byAccount[creds.AccountID] = keys
	}
	keys[key] = struct{}{}
	if c.cfg.OnSDNAnswer != nil {
		c.cfg.OnSDNAnswer(creds, verdict)
	}
}

// onEvictLocked keeps byAccount in step with the LRU. It runs with c.mu held.
func (c *Client) onEvictLocked(key cacheKey, entry cacheEntry) {
	keys := c.byAccount[entry.accountID]
	delete(keys, key)
	if len(keys) == 0 {
		delete(c.byAccount, entry.accountID)
	}
}

func (c *Client) observe(r Result) {
	if c.cfg.Metrics != nil {
		c.cfg.Metrics.Observe(r)
	}
}

// classify maps a Verifier error to a verdict. The returned error is nil for a definite
// answer and the original error otherwise.
func classify(err error) (Verdict, error) {
	if err == nil {
		return Verified, nil
	}
	if errors.Is(err, sdnsdk.ErrInvalidCredentials) {
		return Invalid, nil
	}
	var statusErr *sdnsdk.StatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.StatusCode == http.StatusTooManyRequests:
			return RateLimited, err
		case statusErr.StatusCode >= 400 && statusErr.StatusCode < 500:
			return Failed, err
		}
	}
	// Timeouts, network errors, 5xx and responses that could not be decoded.
	return Unavailable, err
}
