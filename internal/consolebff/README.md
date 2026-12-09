# Console BFF Module

Go-embedded Operator Session BFF and static SPA host for the ControlHub browser console. See [ADR 2026-12-09](../../docs/decisions/2026-12-09-go-embedded-console-bff.md).

## Files
| File | Responsibility |
|------|---------------|
| config.go | Fail-closed loading and validation of `CONTROLHUB_BFF_*` environment variables (32-byte base64 key material with repeating-pattern check, single normalized Console Origin, production HTTPS and Secure-cookie enforcement) |
| seal.go | AES-256-GCM sealing/unsealing (`v1.<kid>.<nonce>.<ciphertext>.<authTag>`), fixed 8-hour lifetime, 15-minute previous-key rotation window |
| handler.go | `/api/operator-session` (`POST`/`GET`/`DELETE`), `/api/operator-session/auth-methods`, `/api/operator-session/oidc/{start,callback}`, `/api/proxy/*` in-process dispatch to `api.NewRouter`, Origin/header/path/body/response hardening, client-cancellation `499` classification |
| oidc.go | Optional OIDC/SSO Authorization Code + PKCE BFF flow, single-use AES-256-GCM `controlhub.oidc-tx` cookie (`SameSite=Lax`), open-redirect sanitization, pre-provisioned active-user binding, and `auth.oidc.login` audit emission |
| oidc_test.go | End-to-end BFF OIDC tests covering disabled mode, auth-methods advertisement, PKCE/state/nonce flow, open-redirect sanitization, replay/state-mismatch rejection, and unprovisioned account denial |
| spa.go | Single-port REST API vs Console SPA disambiguation, static asset serving with immutable caching for `/assets/*`, server-side page gate (`307` redirects), Console security headers |
| gzip.go | Outgoing wire gzip compression (`gzip.BestSpeed`, `>= 1 KiB`) for `/api/proxy/*` JSON and compressible static SPA assets |
| consolebff_test.go | Unit and `-race` tests covering config validation, sealing/rotation, login/logout/identity, proxy security boundaries, cancellation/timeouts, page gate, and single-port API vs SPA routing |

## Exports
- `Config`, `LoadConfig(getenv)`, `LoadConfigFromEnv()`
- `SessionCookieName`, `SessionMaxAgeSeconds`, `PreviousKeyWindowSeconds`, `SessionPayload`, `UnsealReason`, `Seal`, `Unseal`
- `NewHandler(apiHandler, consoleFS, cfg, opts...)` with `WithNow`, `WithProxyTimeout`, `WithLoginTimeout`, `WithConfigProvider`

## Dependencies
- Upstream: Go standard library only (`crypto/*`, `encoding/*`, `net/http`, `io/fs`, `compress/gzip`)
- Downstream: `cmd/server`, `cmd/e2e-pg-server`, `internal/integration`

## Update Rule
If Operator Session invariants, BFF environment variables, or Console route disambiguation rules change, update this file and `docs/decisions/2026-12-09-go-embedded-console-bff.md`.
