# Console Assets Module

Optional compile-time embedding seam for static Console SPA assets built by `ControlHub-Frontend`.

## Files
| File | Responsibility |
|------|---------------|
| assets.go | Default build (`!console_embed`): returns `nil` so standard builds stay API-only unless `CONTROLHUB_CONSOLE_DIR` is set |
| embed.go | Embedded build (`console_embed`): embeds `dist/` via `go:embed all:dist` and exposes it as `fs.FS` |

## Exports
- `FS() fs.FS` — returns the embedded SPA root filesystem when built with `-tags console_embed`, or `nil` otherwise.

## Usage
Copy the built frontend `dist/` directory into `internal/consoleassets/dist/` (git-ignored) and build with `go build -tags console_embed ./cmd/server`, or use `make build-single-binary CONSOLE_DIST=/path/to/dist`.

## Dependencies
- Upstream: Go stdlib (`embed`, `io/fs`)
- Downstream: `cmd/server`

## Update Rule
If build tags or asset root layout change, update this file and `Makefile`.
