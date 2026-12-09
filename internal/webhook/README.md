# Webhook Package

Pure-Go governed outbound webhook primitives with zero external dependencies:

- `crypto.go`: AES-256-GCM signing-secret encryption at rest (`wh1.` versioned envelope with domain-separated key derivation).
- `ssrf.go`: URL validation and `net.Dialer.Control` dial-time SSRF guard blocking loopback, private, link-local, CGNAT, multicast, unspecified, and IPv4-mapped private IPv6 destinations, plus zero HTTP redirect following (`http.ErrUseLastResponse`). Private/HTTP destinations are allowed only when `CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on` in `nonproduction`.
- `format.go`: Outbound payload formatters for `controlhub` (default JSON envelope), `slack` (Incoming Webhook Block Kit), `feishu` (interactive card), and `dingtalk` (markdown bot) with deterministic sorted summary fields and zero secret leakage.
- `dispatcher.go`: Non-blocking bounded async queue (256 slots, 4 workers, 5s per-attempt timeout, up to 3 attempts with backoff), `HMAC-SHA256` signing (`X-ControlHub-Signature-256`), persistent delivery log recording, synchronous `webhook.test` ping, SSRF-guarded manual replay with fresh delivery UUID & HMAC, bounded queue-drop counters for `/metrics`, and graceful drain on `Close()`.
