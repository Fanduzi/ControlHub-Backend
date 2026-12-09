# OIDC Module

Pure-Go, zero-external-dependency OpenID Connect relying-party client for the Go-embedded Console BFF (`internal/consolebff`).

## Files
| File | Responsibility |
|------|----------------|
| oidc.go | Fail-closed `ParseConfig`, PKCE `S256` generator, cached OIDC discovery (`/.well-known/openid-configuration`), cached JWKS key-rotation lookup (`RS256` & `ES256`), authorization code exchange, and strict ID Token verification (`iss`, `aud`, `exp`, `nbf`, `iat`, `nonce`, `email_verified`) |
| oidc_test.go | End-to-end tests against an in-process mock OIDC IdP covering `RS256`, `ES256`, JWKS key rotation, unverified email/nonce/alg=none/expiry rejection, and fail-closed config validation |

## Security Invariants
- Disabled by default when `CONTROLHUB_OIDC_ISSUER` is unset; partial config fails closed at startup.
- Production requires `https://` issuer URLs; loopback `http://` is permitted only under `CONTROLHUB_ENVIRONMENT=nonproduction`.
- Rejects `alg=none`, requires `email_verified: true`, follows zero HTTP redirects on discovery/JWKS/token requests, and never returns raw OIDC tokens to callers.
