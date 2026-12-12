# Netprobe Module

Dependency-free, pure-Go network probing, dial-time SSRF enforcement, and
handshake-only TLS certificate inspection shared by both `internal/opscli`
(`controlhub collect health`) and `internal/service` (built-in HA scheduler).

## Files

| File | Responsibility |
|---|---|
| `ssrf.go` | Dial-time `SSRFPolicy` (`net.Dialer.Control`), fail-closed `AllowPrivate=false` default, CIDR allowlist parsing, metadata/loopback/NAT64/tunneling/zoned-IPv6 denylists |
| `probe.go` | Governed target resolution (`resource_probe_configs.target_host` + safe CMDB profile extraction), per-host concurrency limiter, and hardened TCP/HTTP/HTTPS/DNS/TLS active health probes |
| `tls_inspect.go` | Pure-Go handshake-only `crypto/tls` certificate inspector (`MinVersion: TLS 1.2`, zero application bytes) with mandatory explicit `x509.Verify` so expired and self-signed certs still yield complete expiry metadata |

## Dependencies

- Imports ONLY Go standard library and `internal/model` (zero import cycle with `internal/service` or `internal/opscli`).
