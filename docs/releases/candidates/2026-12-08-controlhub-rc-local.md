# ControlHub Release Candidate Evidence

## Candidate

| Field | Value |
|---|---|
| Candidate ID | 2026-12-08-controlhub-rc-local |
| Date | 2026-12-08 |
| Release | v0.2.0 |
| Backend commit | `4267a03aa9611782913f116d375dcd04ed06530a` (tree `eaf8e7770063b6c9e82a6dfe81dead90579f1a2f`) |
| Frontend commit | `ccf5ba44f0fb86f9317ddacf78b97e888b60fc22` (tree `23d1dc1a6b97a1904af2c5c25749d7124d401797`) |
| Backend worktree | CLEAN (isolated release clone at `4267a03a`) |
| Frontend worktree | CLEAN (isolated release clone at `ccf5ba44`) |
| Evaluator | Release automation + independent read-only verifier (GitHub Actions gate evidence) |
| Decision | GO |
| Decision reason | Both required gate pairs passed on these exact commits in GitHub Actions (backend `release-local-gates` + `release-docker-gates`, frontend `release-local` + all 6 parallel browser suites + `release-e2e`). The frontend E2E fixture pins backend commit `4267a03aa9611782913f116d375dcd04ed06530a` and tree `eaf8e7770063b6c9e82a6dfe81dead90579f1a2f`, matching the backend candidate byte-for-byte, and every Playwright shard asserted `PASS assembly.backendSha`. No unclassified failure. |

## Gate Policy

### Required Gates (must PASS for GO)

- Backend: `make release-readiness-gates`
- Frontend: `npm run release:check`

### Optional Gates (failure blocks GO only if run and failed)

- Frontend CDP smoke: `npm run release:smoke:cdp`

## Backend Gates

| Gate | Command | Required | Result | Notes |
|---|---|---|---|---|
| Backend local gates | `make release-local-gates` | Yes | PASS | [CI job 147438687830](https://github.com/Fanduzi/ControlHub-Backend/actions/runs/48055155940/job/147438687830) — `go test -race`, `go vet`, `go build`, `govulncheck`, `openapi-validate`, Argon2id verification-budget gate (2m56s) |
| Backend Docker gates | `make release-docker-gates` | Yes (when Docker available) | PASS | [CI job 147438687605](https://github.com/Fanduzi/ControlHub-Backend/actions/runs/48055155940/job/147438687605) — real Docker integration suites plus Schemathesis v4.15.2 `104 passed`, `4396 generated, 4396 passed`, `all checks passed` (12m46s) |

Run: <https://github.com/Fanduzi/ControlHub-Backend/actions/runs/48055155940> (commit `4267a03a`, attempt 1).

## Frontend Gates

| Gate | Command | Required | Result | Notes |
|---|---|---|---|---|
| Frontend local gates | `npm run release:local` | Yes | PASS | [CI job 147447516833](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147447516833) — runtime, preflight, E2E governance (30 specs), controlled error codes (70 codes), `tsc --noEmit`, ESLint `16.4.6`, `2654 passed` unit tests across `178` files, Next.js `16.4.6` build, `npm audit` clean (`0 allowlisted, 0 blocking`) (3m50s) |
| Frontend browser gates (Go Chromium core) | Go Chromium integration core suite | Yes | PASS | [CI job 147447516837](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147447516837) — governed worksheets, order triage, PG lock evidence, Redis/Mongo/AI workflows (8m43s) |
| Frontend browser gates (Go Chromium investigations) | Go Chromium M11/M12 investigations suite | Yes | PASS | [CI job 147447516299](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147447516299) — `TestM12TeamInvestigationBrowser` + `TestServiceInvestigationBrowser` |
| Frontend browser gates (Playwright 3 shards) | `npm run release:e2e` (`PLAYWRIGHT_SHARD=1..3/3`) | Yes | PASS | Shards [1/3](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147447516792) (`90 passed`), [2/3](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147447516708) (`90 passed`), [3/3](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147447516824) (`88 passed`) — `268/268 passed`, each confirming `PASS assembly.backendSha — 4267a03aa9611782913f116d375dcd04ed06530a` |
| Frontend browser gate aggregator | `release-e2e` | Yes | PASS | [CI job 147454377007](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607/job/147454377007) (total wall-clock 11m49s) |
| Frontend live smoke | `npm run release:smoke:cdp` | No | NOT RUN | Optional manual Chrome `--remote-debugging-port=9222` smoke; full live browser coverage exercised in the paired Chromium + Playwright CI jobs above |

Run: <https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48057737607> (commit `ccf5ba44`, attempt 1).

Pairing: `e2e/backend-fixture.env` pinned `CONTROLHUB_BACKEND_SHA=4267a03aa9611782913f116d375dcd04ed06530a` and `CONTROLHUB_BACKEND_TREE=eaf8e7770063b6c9e82a6dfe81dead90579f1a2f`, identical to the backend candidate commit and tree.

## Warning Classification

| Warning | Classification | Justification |
|---|---|---|
| Schemathesis `Schema validation mismatch: 38 operations mostly rejected generated data` | Follow-Up | All `4396/4396` generated test cases passed with zero response schema violations or server errors (`Schemathesis: all checks passed.`); indicates OpenAPI input schemas can be tightened further so fuzzer payloads generate more valid requests. Non-blocking. |
| Backend CI skips browser-paired subtests in backend-only workflow | Accepted | Browser-paired coverage runs in the frontend CI workflow (`release-e2e-integration-browsers-core` & `release-e2e-integration-browsers-investigations`), which passed on the exact paired candidate tree. |
| `npm audit` result | Accepted | `0 allowlisted, 0 blocking`. |

## Skipped Optional Gates

| Gate | Status | Reason |
|---|---|---|
| Frontend CDP smoke | NOT RUN | Optional manual Chrome remote-debugging session on port `9222`; all routes and interactive flows were verified in Chromium by `release-e2e` (`268` Playwright tests + Go Chromium suites) against the exact paired backend. |

## Known Gaps

- Release tags `v0.2.0` point directly at the verified candidate commits (`4267a03a` / `ccf5ba44`). This evidence file is merged afterwards as a docs-only commit, matching the `v0.1.0` release pattern.
- No production deploy pipeline, no production database access, and `#147` (PostgreSQL Production Rollout) remains human-gated.

## Failure Classification

| Failure | Classification | Evidence | Owner / Next Action |
|---|---|---|---|
| None recorded | — | Backend run `48055155940`, frontend run `48057737607` | — |

## Release

| Item | Backend | Frontend |
|---|---|---|
| Tag | `v0.2.0` | `v0.2.0` |
| Tag target | `4267a03aa9611782913f116d375dcd04ed06530a` | `ccf5ba44f0fb86f9317ddacf78b97e888b60fc22` |
| Tag points at | verified candidate commit (annotated tag `Release v0.2.0`) | verified candidate commit (annotated tag `Release v0.2.0`) |
| Release | https://github.com/Fanduzi/ControlHub-Backend/releases/tag/v0.2.0 | https://github.com/Fanduzi/ControlHub-Frontend/releases/tag/v0.2.0 |
| Source archive | `ControlHub-Backend-0.2.0.tar.gz`, sha256 `f7893b80502c548263e56ddd70eecc3c5942c87ff9a0d01d0088cbfde312b733` | `ControlHub-Frontend-0.2.0.tar.gz`, sha256 `4f5961a6f55840376d497394fec845f0636ef4f286be7b193a0626bbf4cc82ea` |
| Version in archive | `internal/openapi/openapi.yaml` `version: 0.2.0`, `internal/agentbridge/types.go` `BridgeVersion = "0.2.0"` | `package.json` `"version": "0.2.0"` |

## Go / No-Go Decision

Decision: **GO**

Reason: Both required gate suites passed on the exact tagged commits in GitHub Actions, the frontend browser suite verified the exact paired backend commit and tree across all shards, and all warnings and optional skips are classified with zero blocking items.
