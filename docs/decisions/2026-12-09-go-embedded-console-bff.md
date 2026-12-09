# Go-Embedded Console BFF and Static SPA Hosting

Status: accepted

Updates the Console BFF deployment host documented in [CONTEXT.md](../../CONTEXT.md#console-bff) from a standalone Next.js runtime to an in-process Go boundary (`internal/consolebff`). Every Operator Session security invariant remains binding without relaxation.

## Decision

ControlHub moves the Console BFF boundary from a standalone Next.js Node.js runtime into the Go server process (`internal/consolebff`) and serves the Console UI as static SPA assets (mounted at runtime via `CONTROLHUB_CONSOLE_DIR` or bundled at build time via `go:embed` with `-tags console_embed`).

The two-repository topology (`ControlHub-Backend` and `ControlHub-Frontend`) stays intact: `ControlHub-Frontend` builds static assets (`dist/`), and `ControlHub-Backend` hosts both the REST API and the Console BFF on a single HTTP listener when Console assets are configured. Without Console assets configured, `cmd/server` continues to operate as a pure API server with unchanged behavior.

## Preserved Security Invariants

1. **Browser Credential Isolation**: Browser JavaScript never receives a Backend Bearer Credential. Login (`POST /api/operator-session`) authenticates in-process against `/auth/login`, seals the Backend Bearer Credential and operator identity into an AES-256-GCM cookie (`controlhub.operator-session`, wire format `v1.<kid>.<nonce>.<ciphertext>.<tag>`), and returns only identity metadata (`email`, optional `displayName`, `role`).
2. **Fixed Session Lifetime & Key Rotation**: Operator Sessions keep the fixed eight-hour maximum age (`28800s`) with no silent refresh. Key rotation uses `CONTROLHUB_BFF_SESSION_KEY` (active) and optional `CONTROLHUB_BFF_PREVIOUS_SESSION_KEY` with a fixed fifteen-minute (`900s`) previous-key issuance window.
3. **Fail-Closed BFF Configuration**: Both active and previous keys require strict 32-byte base64 material with repeating-pattern rejection. `CONTROLHUB_BFF_CONSOLE_ORIGIN` accepts exactly one normalized HTTP(S) origin. Unless `CONTROLHUB_ENVIRONMENT=nonproduction`, production requires an `https://` Console Origin and rejects `CONTROLHUB_BFF_SECURE_COOKIES=false`. Startup fails closed before binding a listener if Console hosting is enabled with invalid BFF configuration.
4. **Origin & Header Hardening**: Unsafe methods (`!GET && !HEAD && !OPTIONS`) on `/api/operator-session` and `/api/proxy/*` require an exact `Origin` match against `CONTROLHUB_BFF_CONSOLE_ORIGIN`. `/api/proxy/*` rejects client-supplied `Authorization` and `Proxy-Authorization` headers (`400 forbidden_header`), blocks `auth`, `docs`, `openapi.yaml`, and test-only prefixes (`404 not_found`), rejects path traversal segments, enforces bounded request (`10 MiB`) and response (`16 MiB`) sizes and a 30-second backstop timeout composed with client cancellation (`499`), refuses `text/html` / `application/xhtml+xml` upstream responses (`502`), clears the session cookie on invalid session or upstream `401`, and passes upstream `403` bodies through without clearing the session.
5. **In-Process Auth & Audit Parity**: In-process dispatch to `api.NewRouter` preserves `RemoteAddr` for the per-process Login Attempt Budget, Argon2id verification concurrency budget, `AuthAuditEmitter`, real-time Authorization Version checks, and cancellation-durable Execution Evidence Pairs while eliminating cross-process TCP loopback overhead.
6. **Single-Port API vs Console Disambiguation**: Direct programmatic clients (non-`GET`/`HEAD` requests, any request carrying `Authorization`, `/health`, `/openapi.yaml`, `/docs`, and API requests without `Accept: text/html` on overlapping paths `/resources`, `/resources/{id}`, `/investigations`, `/investigations/{id}`) always route directly to the REST API router. Browser navigations to Console routes pass through the server-side Operator Session page gate (`307 /login?from=...` when unauthenticated; `307 /overview` on `/login` when authenticated) and receive the Console security header set (`X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: strict-origin-when-cross-origin`, `Permissions-Policy: camera=(), microphone=(), geolocation=()`, `Content-Security-Policy: frame-ancestors 'none'`).

## Considered Options

- **Keep Next.js standalone Node.js BFF**: rejected because maintaining a second long-lived Node.js runtime adds resident memory, cross-process HTTP loopback latency, streaming SSR/hydration fragility, and two-process deployment overhead without adding security value beyond an in-process Go BFF.
- **Browser-held Bearer Token (eliminating BFF)**: rejected because it violates browser credential isolation and exposes Backend Bearer Credentials to any script-injection defect.
- **Merge Frontend into Backend monorepo**: rejected to preserve clean language, CI, and ownership boundaries while still enabling single-binary release distribution via build-time `go:embed`.
