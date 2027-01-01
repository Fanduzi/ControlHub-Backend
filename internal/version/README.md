# Release Version SSOT

`internal/version` is a leaf package (Go standard library only, zero internal repository imports) providing the single source of truth for ControlHub's release version across server and companion binaries, HTTP `User-Agent` headers, installer/config defaults, and Go tests.

## Exports

- `Version`: default release version string (bare semver or `v`-prefixed).
- `Bare()`: returns the release version without a leading `v` (e.g. `1.25.2`), falling back to `dev` when empty.
- `Tag()`: returns the `v`-prefixed release tag (e.g. `v1.25.2`), or `dev` for dev builds.
- `UserAgent(component)`: formats `<component>/<Bare()>` for outbound HTTP `User-Agent` headers.

## Release Build Stamping (`-ldflags`)

Release builds and Dockerfiles override `Version` at link time with either a bare semver or `v`-prefixed tag:

```bash
go build -ldflags="-X github.com/fan/controlhub/internal/version.Version=vX.Y.Z" ./cmd/server
```
