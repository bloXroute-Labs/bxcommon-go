package sdnauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bloXroute-Labs/bxcommon-go/v2/sdnsdk"
	bxtypes "github.com/bloXroute-Labs/bxcommon-go/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccount bxtypes.AccountID = "7b0a3c2e-0000-4000-8000-000000000000"
	testSecret  string            = "the-right-secret"

	testPositiveTTL = time.Minute
	testNegativeTTL = 20 * time.Second
	testStaleGrace  = 5 * time.Minute
)

// testConfig is a Config with every lifetime set, for tests to adjust.
func testConfig() Config {
	return Config{PositiveTTL: testPositiveTTL, NegativeTTL: testNegativeTTL, StaleGrace: testStaleGrace}
}

// fakeVerifier answers from a function and counts calls.
type fakeVerifier struct {
	calls  atomic.Int32
	answer func(ctx context.Context, accountID bxtypes.AccountID, secret string) error
}

func (f *fakeVerifier) AuthorizeAccount(ctx context.Context, accountID bxtypes.AccountID, secret string) error {
	f.calls.Add(1)
	return f.answer(ctx, accountID, secret)
}

// secretChecker accepts testSecret for testAccount and rejects everything else, the way the
// SDN does.
func secretChecker() *fakeVerifier {
	return &fakeVerifier{answer: func(_ context.Context, accountID bxtypes.AccountID, secret string) error {
		if accountID == testAccount && secret == testSecret {
			return nil
		}
		return sdnsdk.ErrInvalidCredentials
	}}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type recordedMetrics struct {
	mu       sync.Mutex
	results  []Result
	sdnCalls []Verdict
}

func (m *recordedMetrics) Observe(r Result) {
	m.mu.Lock()
	m.results = append(m.results, r)
	m.mu.Unlock()
}

func (m *recordedMetrics) ObserveSDNCall(v Verdict, _ time.Duration) {
	m.mu.Lock()
	m.sdnCalls = append(m.sdnCalls, v)
	m.mu.Unlock()
}

func newTestClient(t *testing.T, v Verifier, clk *fakeClock, m Metrics) *Client {
	t.Helper()
	cfg := testConfig()
	cfg.Now, cfg.Metrics = clk.Now, m
	c, err := New(v, cfg)
	require.NoError(t, err)
	return c
}

func cacheLen(c *Client) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cache.Len()
}

func creds(secret string) Credentials { return Credentials{AccountID: testAccount, Secret: secret} }

func TestCredentialsNeverPrintTheSecret(t *testing.T) {
	c := creds(testSecret)
	for _, s := range []string{c.String(), fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c)} {
		assert.NotContains(t, s, testSecret)
		assert.Contains(t, s, string(testAccount))
	}
}

func statusError(code int) error {
	return &sdnsdk.StatusError{StatusCode: code, Status: http.StatusText(code)}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want Verdict
	}{
		{"ok", nil, Verified},
		{"rejected", sdnsdk.ErrInvalidCredentials, Invalid},
		{"rejected, wrapped", fmt.Errorf("wrapped: %w", sdnsdk.ErrInvalidCredentials), Invalid},
		{"429", statusError(http.StatusTooManyRequests), RateLimited},
		{"429, wrapped", fmt.Errorf("wrapped: %w", statusError(http.StatusTooManyRequests)), RateLimited},
		{"403", statusError(http.StatusForbidden), Failed},
		{"400", statusError(http.StatusBadRequest), Failed},
		{"302", statusError(http.StatusFound), Unavailable},
		{"500", statusError(http.StatusInternalServerError), Unavailable},
		{"503", sdnsdk.ErrSDNUnavailable, Unavailable},
		{"timeout", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), Unavailable},
		{"unreadable answer", errors.New("could not decode"), Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classify(tc.err)
			assert.Equal(t, tc.want, got)
			if tc.want == Verified || tc.want == Invalid {
				assert.NoError(t, err)
			} else {
				assert.Equal(t, tc.err, err)
			}
		})
	}
}

func TestVerifyCachesVerifiedForPositiveTTL(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	v := secretChecker()
	m := &recordedMetrics{}
	c := newTestClient(t, v, clk, m)

	verdict, err := c.Verify(t.Context(), creds(testSecret))
	require.NoError(t, err)
	assert.Equal(t, Verified, verdict)

	clk.Advance(testPositiveTTL - time.Second)
	verdict, _ = c.Verify(t.Context(), creds(testSecret))
	assert.Equal(t, Verified, verdict)
	assert.EqualValues(t, 1, v.calls.Load(), "second call inside the TTL must come from the cache")

	clk.Advance(2 * time.Second)
	verdict, _ = c.Verify(t.Context(), creds(testSecret))
	assert.Equal(t, Verified, verdict)
	assert.EqualValues(t, 2, v.calls.Load(), "after the TTL the SDN is asked again")

	assert.Equal(t, []Result{{Verdict: Verified}, {Verdict: Verified, Cached: true}, {Verdict: Verified}}, m.results)
	assert.Equal(t, []Verdict{Verified, Verified}, m.sdnCalls)
}

func TestVerifyCachesInvalidForNegativeTTL(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	v := secretChecker()
	c := newTestClient(t, v, clk, nil)

	for range 3 {
		verdict, err := c.Verify(t.Context(), creds("wrong"))
		require.NoError(t, err)
		assert.Equal(t, Invalid, verdict)
	}
	assert.EqualValues(t, 1, v.calls.Load())

	clk.Advance(testNegativeTTL)
	_, _ = c.Verify(t.Context(), creds("wrong"))
	assert.EqualValues(t, 2, v.calls.Load(), "an Invalid verdict expires after the negative TTL")

	// A wrong secret never shadows the right one: they are different cache keys.
	verdict, _ := c.Verify(t.Context(), creds(testSecret))
	assert.Equal(t, Verified, verdict)
}

func TestVerifyDoesNotCacheTransientVerdicts(t *testing.T) {
	cases := map[Verdict]error{
		RateLimited: statusError(http.StatusTooManyRequests),
		Unavailable: sdnsdk.ErrSDNUnavailable,
		Failed:      statusError(http.StatusForbidden),
	}
	for want, sdnErr := range cases {
		t.Run(want.String(), func(t *testing.T) {
			clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
			v := &fakeVerifier{answer: func(context.Context, bxtypes.AccountID, string) error { return sdnErr }}
			c := newTestClient(t, v, clk, nil)

			for range 2 {
				verdict, err := c.Verify(t.Context(), creds(testSecret))
				assert.Equal(t, want, verdict)
				assert.Equal(t, sdnErr, err)
			}
			assert.EqualValues(t, 2, v.calls.Load(), "%v must not be cached", want)
			assert.Zero(t, cacheLen(c))
		})
	}
}

// switchableVerifier checks secrets like the SDN until fail is set, then answers with fail.
type switchableVerifier struct {
	fakeVerifier
	mu   sync.Mutex
	fail error
}

func newSwitchableVerifier() *switchableVerifier {
	sv := &switchableVerifier{}
	checker := secretChecker()
	sv.answer = func(ctx context.Context, accountID bxtypes.AccountID, secret string) error {
		sv.mu.Lock()
		fail := sv.fail
		sv.mu.Unlock()
		if fail != nil {
			return fail
		}
		return checker.answer(ctx, accountID, secret)
	}
	return sv
}

func (sv *switchableVerifier) failWith(err error) {
	sv.mu.Lock()
	sv.fail = err
	sv.mu.Unlock()
}

func TestStaleGraceServesARecentlyVerifiedSecretWhileTheSDNIsInTrouble(t *testing.T) {
	trouble := map[string]error{
		"unavailable":  sdnsdk.ErrSDNUnavailable,
		"rate_limited": statusError(http.StatusTooManyRequests),
	}
	for name, sdnErr := range trouble {
		t.Run(name, func(t *testing.T) {
			clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
			v := newSwitchableVerifier()
			m := &recordedMetrics{}
			c := newTestClient(t, v, clk, m)

			verdict, _ := c.Verify(t.Context(), creds(testSecret))
			require.Equal(t, Verified, verdict)
			v.failWith(sdnErr)
			clk.Advance(testPositiveTTL)

			// Past the TTL the SDN is asked again; it cannot answer, so the verified secret is
			// served stale, with the SDN's error for logging.
			verdict, err := c.Verify(t.Context(), creds(testSecret))
			assert.Equal(t, Verified, verdict)
			assert.Equal(t, sdnErr, err)
			assert.EqualValues(t, 2, v.calls.Load())
			assert.Equal(t, Result{Verdict: Verified, Cached: true, Stale: true}, m.results[len(m.results)-1])

			// The stale serve holds for staleRetryInterval, so the SDN is not asked on every request.
			verdict, err = c.Verify(t.Context(), creds(testSecret))
			assert.Equal(t, Verified, verdict)
			assert.NoError(t, err)
			assert.EqualValues(t, 2, v.calls.Load())
			clk.Advance(staleRetryInterval)
			_, _ = c.Verify(t.Context(), creds(testSecret))
			assert.EqualValues(t, 3, v.calls.Load(), "after the retry interval the SDN is asked again")

			// A wrong secret is never helped by the stale entry: it is a different key.
			verdict, _ = c.Verify(t.Context(), creds("wrong"))
			assert.NotEqual(t, Verified, verdict)

			// Once the grace runs out, the SDN's verdict stands.
			clk.Advance(testStaleGrace)
			verdict, _ = c.Verify(t.Context(), creds(testSecret))
			assert.NotEqual(t, Verified, verdict)
		})
	}
}

func TestStaleGraceNeverOutlivesARealAnswer(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
		v := newSwitchableVerifier()
		c := newTestClient(t, v, clk, nil)
		_, _ = c.Verify(t.Context(), creds(testSecret))
		v.failWith(statusError(http.StatusForbidden))
		clk.Advance(testPositiveTTL)
		verdict, _ := c.Verify(t.Context(), creds(testSecret))
		assert.Equal(t, Failed, verdict, "a misconfiguration fails closed, stale entry or not")

		// The Failed answer ended the grace: a later outage does not bring the entry back.
		v.failWith(sdnsdk.ErrSDNUnavailable)
		verdict, _ = c.Verify(t.Context(), creds(testSecret))
		assert.Equal(t, Unavailable, verdict)
	})

	t.Run("invalid", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
		v := newSwitchableVerifier()
		c := newTestClient(t, v, clk, nil)
		_, _ = c.Verify(t.Context(), creds(testSecret))
		v.failWith(sdnsdk.ErrInvalidCredentials)
		clk.Advance(testPositiveTTL)
		verdict, _ := c.Verify(t.Context(), creds(testSecret))
		assert.Equal(t, Invalid, verdict)

		// The Invalid verdict replaced the stale entry, so a later outage does not revive it.
		v.failWith(sdnsdk.ErrSDNUnavailable)
		clk.Advance(testNegativeTTL)
		verdict, _ = c.Verify(t.Context(), creds(testSecret))
		assert.Equal(t, Unavailable, verdict)
	})

	t.Run("evicted", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
		v := newSwitchableVerifier()
		c := newTestClient(t, v, clk, nil)
		_, _ = c.Verify(t.Context(), creds(testSecret))
		c.Evict(testAccount) // the SDN pushed an account update
		v.failWith(sdnsdk.ErrSDNUnavailable)
		clk.Advance(testPositiveTTL)
		verdict, _ := c.Verify(t.Context(), creds(testSecret))
		assert.Equal(t, Unavailable, verdict)
	})
}

// The answer of an SDN call that started before an Evict must not be cached or reported, and a request after the Evict must not join it.
func TestEvictWinsOverAnSDNCallInFlight(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var answers atomic.Int32
	v := &fakeVerifier{answer: func(context.Context, bxtypes.AccountID, string) error {
		started <- struct{}{}
		<-release
		return nil
	}}
	c, err := New(v, Config{PositiveTTL: testPositiveTTL, NegativeTTL: testNegativeTTL, Now: clk.Now, OnSDNAnswer: func(Credentials, Verdict) { answers.Add(1) }})
	require.NoError(t, err)

	first := make(chan Verdict, 1)
	go func() { verdict, _ := c.Verify(context.Background(), creds(testSecret)); first <- verdict }()
	<-started
	c.Evict(testAccount) // the SDN pushed an update while the call was out

	second := make(chan Verdict, 1)
	go func() { verdict, _ := c.Verify(context.Background(), creds(testSecret)); second <- verdict }()
	<-started // a new call: the request after the Evict did not join the old one
	close(release)
	assert.Equal(t, Verified, <-first)
	assert.Equal(t, Verified, <-second)

	assert.EqualValues(t, 2, v.calls.Load())
	assert.EqualValues(t, 1, answers.Load(), "only the post-eviction answer is reported")
	assert.Equal(t, 1, cacheLen(c), "only the post-eviction answer is cached")
}

func TestEvictDropsEveryVerdictForTheAccount(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	v := secretChecker()
	c := newTestClient(t, v, clk, nil)
	other := Credentials{AccountID: "7b0a3c2e-0000-4000-8000-000000000001", Secret: "x"}

	_, _ = c.Verify(t.Context(), creds(testSecret))
	_, _ = c.Verify(t.Context(), creds("wrong"))
	_, _ = c.Verify(t.Context(), other)
	require.Equal(t, 3, cacheLen(c))

	c.Evict(testAccount)
	assert.Equal(t, 1, cacheLen(c), "only the other account's verdict is left")

	_, _ = c.Verify(t.Context(), creds(testSecret))
	assert.EqualValues(t, 4, v.calls.Load(), "an evicted verdict is asked of the SDN again")

	c.Evict("never-cached") // no-op
}

func TestLRUBoundKeepsTheIndexInStep(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c, err := New(secretChecker(), Config{PositiveTTL: testPositiveTTL, NegativeTTL: testNegativeTTL, Now: clk.Now, MaxEntries: 2})
	require.NoError(t, err)

	for i := range 5 {
		_, _ = c.Verify(t.Context(), Credentials{AccountID: bxtypes.AccountID(fmt.Sprintf("acct-%d", i)), Secret: "s"})
	}
	assert.Equal(t, 2, cacheLen(c))
	c.mu.Lock()
	assert.Len(t, c.byAccount, 2, "entries pushed out of the LRU leave the per-account index too")
	c.mu.Unlock()
}

func TestConcurrentMissesShareOneSDNCall(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	release := make(chan struct{})
	v := &fakeVerifier{answer: func(context.Context, bxtypes.AccountID, string) error {
		<-release
		return nil
	}}
	m := &recordedMetrics{}
	c := newTestClient(t, v, clk, m)

	const callers = 20
	var wg sync.WaitGroup
	verdicts := make([]Verdict, callers)
	for i := range callers {
		wg.Go(func() { verdicts[i], _ = c.Verify(t.Context(), creds(testSecret)) })
	}
	// Let every caller reach the shared call before it returns.
	require.Eventually(t, func() bool { return v.calls.Load() == 1 }, time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	for _, verdict := range verdicts {
		assert.Equal(t, Verified, verdict)
	}
	assert.EqualValues(t, 1, v.calls.Load())
	assert.Len(t, m.sdnCalls, 1, "the SDN call's latency is recorded once")
	assert.Len(t, m.results, callers, "every Verify is recorded")
}

func TestCallerCancellationDoesNotFailTheSharedCall(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	release := make(chan struct{})
	var sawCancel atomic.Bool
	v := &fakeVerifier{answer: func(ctx context.Context, _ bxtypes.AccountID, _ string) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			sawCancel.Store(true)
			return ctx.Err()
		}
	}}
	c := newTestClient(t, v, clk, nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan Verdict)
	go func() {
		verdict, _ := c.Verify(ctx, creds(testSecret))
		done <- verdict
	}()
	require.Eventually(t, func() bool { return v.calls.Load() == 1 }, time.Second, time.Millisecond)
	cancel()
	assert.Equal(t, Unavailable, <-done, "the caller that gave up is told Unavailable")

	close(release)
	require.Eventually(t, func() bool { return cacheLen(c) == 1 }, time.Second, time.Millisecond,
		"the call carries on without the caller and still fills the cache")
	assert.False(t, sawCancel.Load(), "the SDN call is not cancelled with the caller")

	verdict, _ := c.Verify(t.Context(), creds(testSecret))
	assert.Equal(t, Verified, verdict)
	assert.EqualValues(t, 1, v.calls.Load())
}

func TestCallTimeoutBoundsTheSDNCall(t *testing.T) {
	v := &fakeVerifier{answer: func(ctx context.Context, _ bxtypes.AccountID, _ string) error {
		<-ctx.Done()
		return fmt.Errorf("could not authorize account with SDN: %w", ctx.Err())
	}}
	c, err := New(v, Config{PositiveTTL: testPositiveTTL, NegativeTTL: testNegativeTTL, CallTimeout: 20 * time.Millisecond})
	require.NoError(t, err)

	verdict, sdnErr := c.Verify(context.Background(), creds(testSecret)) // no deadline of its own
	assert.Equal(t, Unavailable, verdict)
	assert.ErrorIs(t, sdnErr, context.DeadlineExceeded)
}

func TestCacheKeyIsPerProcessAndHidesTheSecret(t *testing.T) {
	a, err := New(secretChecker(), testConfig())
	require.NoError(t, err)
	b, err := New(secretChecker(), testConfig())
	require.NoError(t, err)

	assert.NotEqual(t, a.key(creds(testSecret)), b.key(creds(testSecret)), "each client has its own random HMAC key")
	assert.NotEqual(t, a.key(creds(testSecret)), a.key(creds("other")))
	// Shifting the boundary between account id and secret must not collide.
	assert.NotEqual(t,
		a.key(Credentials{AccountID: "ab", Secret: "c"}),
		a.key(Credentials{AccountID: "a", Secret: "bc"}))
}

func TestNewValidatesConfig(t *testing.T) {
	_, err := New(nil, testConfig())
	assert.Error(t, err)

	for name, breakIt := range map[string]func(*Config){
		"no PositiveTTL":       func(c *Config) { c.PositiveTTL = 0 },
		"no NegativeTTL":       func(c *Config) { c.NegativeTTL = 0 },
		"negative StaleGrace":  func(c *Config) { c.StaleGrace = -time.Second },
		"negative MaxEntries":  func(c *Config) { c.MaxEntries = -1 },
		"negative CallTimeout": func(c *Config) { c.CallTimeout = -time.Second },
	} {
		cfg := testConfig()
		breakIt(&cfg)
		_, err = New(secretChecker(), cfg)
		assert.Error(t, err, name)
	}
}

func TestNoStaleGraceByDefault(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	v := newSwitchableVerifier()
	c, err := New(v, Config{PositiveTTL: testPositiveTTL, NegativeTTL: testNegativeTTL, Now: clk.Now})
	require.NoError(t, err)

	verdict, _ := c.Verify(t.Context(), creds(testSecret))
	require.Equal(t, Verified, verdict)
	v.failWith(sdnsdk.ErrSDNUnavailable)
	clk.Advance(testPositiveTTL)
	verdict, err = c.Verify(t.Context(), creds(testSecret))
	assert.Equal(t, Unavailable, verdict)
	assert.Error(t, err)
}

func TestOnSDNAnswerRunsOnlyForDefiniteSDNAnswers(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	type call struct {
		secret  string
		verdict Verdict
	}
	var mu sync.Mutex
	var calls []call
	v := newSwitchableVerifier()
	c, err := New(v, Config{PositiveTTL: testPositiveTTL, NegativeTTL: testNegativeTTL, Now: clk.Now, OnSDNAnswer: func(cr Credentials, verdict Verdict) {
		mu.Lock()
		calls = append(calls, call{cr.Secret, verdict})
		mu.Unlock()
	}})
	require.NoError(t, err)

	_, _ = c.Verify(t.Context(), creds(testSecret))
	_, _ = c.Verify(t.Context(), creds(testSecret)) // cache hit
	_, _ = c.Verify(t.Context(), creds("wrong"))
	v.failWith(sdnsdk.ErrSDNUnavailable)
	_, _ = c.Verify(t.Context(), creds("another"))

	assert.Equal(t, []call{{testSecret, Verified}, {"wrong", Invalid}}, calls)
}

// The verdict follows the real status code whatever the body holds: an empty-bodied 429
// or a proxy's HTML 403 must not read as an outage.
func TestAccountVerifierVerdictFollowsTheStatusCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   Verdict
	}{
		{"verified", http.StatusOK, `{"status": true}`, Verified},
		{"invalid", http.StatusOK, `{"status": false}`, Invalid},
		{"429 json", http.StatusTooManyRequests, `{"message":"slow down"}`, RateLimited},
		{"429 empty", http.StatusTooManyRequests, ``, RateLimited},
		{"403 html", http.StatusForbidden, `<html><body>Forbidden</body></html>`, Failed},
		{"400 empty", http.StatusBadRequest, ``, Failed},
		{"502 html", http.StatusBadGateway, `<html>bad gateway</html>`, Unavailable},
		{"503", http.StatusServiceUnavailable, ``, Unavailable},
		{"200 garbage", http.StatusOK, `<html>`, Unavailable},
		{"200 without status", http.StatusOK, `{}`, Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got struct {
				AccountID  string `json:"account_id"`
				SecretHash string `json:"secret_hash"`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/accounts/auth", r.URL.Path)
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			err := sdnsdk.NewAccountVerifier(srv.Client(), srv.URL+"/").AuthorizeAccount(t.Context(), testAccount, testSecret)
			verdict, _ := classify(err)
			assert.Equal(t, tc.want, verdict, "%v", err)
			assert.Equal(t, string(testAccount), got.AccountID)
			assert.Equal(t, testSecret, got.SecretHash)
			if err != nil {
				assert.NotContains(t, err.Error(), testSecret)
			}
		})
	}
}

func TestAccountVerifierUnreachableIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	verdict, err := classify(sdnsdk.NewAccountVerifier(http.DefaultClient, url).AuthorizeAccount(t.Context(), testAccount, testSecret))
	assert.Equal(t, Unavailable, verdict)
	assert.Error(t, err)
}

// A flight re-checks the cache before calling the SDN, so a caller that missed just before
// another caller's answer landed does not spend an SDN call on it - unless an Evict came between.
func TestFlightRechecksTheCacheWithinTheGeneration(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newTestClient(t, secretChecker(), clk, nil)
	key := c.key(creds(testSecret))
	gen := c.generation(testAccount)
	c.settle(key, creds(testSecret), Verified, gen) // another caller's answer lands

	verdict, ok := c.lookupCurrent(key, testAccount, gen)
	assert.True(t, ok)
	assert.Equal(t, Verified, verdict)

	c.Evict(testAccount)
	c.settle(key, creds(testSecret), Verified, c.generation(testAccount))
	_, ok = c.lookupCurrent(key, testAccount, gen)
	assert.False(t, ok, "a flight from before the Evict must ask the SDN, not reuse a newer verdict")
}
