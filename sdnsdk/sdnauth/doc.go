// Package sdnauth verifies customer credentials with the SDN and caches the answers for a short
// time. A service that uses it never compares a secret itself and never needs an account's secret
// hashes.
//
// Client.Verify answers one question, "does the SDN accept this secret?", with a Verdict. The SDN is
// asked through sdnsdk.AccountVerifier.
//
// # Cache
//
// Verified and Invalid verdicts are cached in memory, keyed by an HMAC of the account id and secret
// under a random per-process key; the secret itself is never stored. The cache is a bounded LRU.
// Other verdicts are never cached. Concurrent misses for the same credentials share one SDN call.
//
// With Config.StaleGrace set, a Verified entry outlives its TTL as a fallback while the SDN is
// unavailable or rate-limiting (reported as Result.Stale). A Failed call, an Invalid answer and
// Client.Evict all end the grace at once.
//
// Call Client.Evict when an account changes: its next request asks the SDN again, and the answer of a
// call already in flight is dropped.
//
// # What stays in the service
//
// Parsing the request, resolving the account and checking what it may use, limiting clients, and
// what to do when there is no verdict. Anything but Verified should normally be refused.
//
//	verifier := sdnsdk.NewAccountVerifier(httpClient, sdnURL)
//	client, err := sdnauth.New(verifier, sdnauth.Config{PositiveTTL: ..., NegativeTTL: ...})
//	...
//	switch verdict, sdnErr := client.Verify(ctx, creds); verdict {
//	case sdnauth.Verified:    // the secret is right; now check the account
//	case sdnauth.Invalid:     // 401
//	case sdnauth.RateLimited: // 429
//	default:                  // Unavailable or Failed: 503, log sdnErr
//	}
package sdnauth
