# bxcommon-go
This is a public library which contains common packages used by multiple projects within bloXroute Labs.

`sdnsdk/message.Account` reads both `secret_hash` and `secret_hash_old` from bxapi.
`ValidateSecret` rejects empty secrets and accepts a match against either hash.

`sdnsdk.SDNHTTP.AuthorizeAccount` verifies a supplied secret with SDN without
fetching account credentials. An SDN denial or request failure returns an error.

Use `sdnsdk.AccountVerifier` for the same check with connection reuse and your own HTTP client.
Both return `ErrInvalidCredentials` for a rejected secret and a `*StatusError` for a non-2xx answer.

`sdnsdk/sdnauth` adds an in-memory credential cache and a clear verdict per check, for services that
authenticate customers. See its package documentation.
