# ControlHub Release Candidate Evidence

## Candidate

| Field | Value |
|---|---|
| Candidate ID | 2026-12-09-controlhub-rc-local |
| Date | 2026-12-09 |
| Release | v0.3.0 |
| Backend commit | `e65c1c0a484688dd199eb1da6cdc20790842e00d` (tree `675e8b81b8989a29ee7e0696ab201d1a99aa2eaf`) |
| Frontend commit | `988ef591008aa93d3a08f23c2bef65c489f20c1d` (tree `0f723400f84c2403804a3473692d72d596ee9df6`) |
| Backend worktree | CLEAN (isolated release clone at `e65c1c0a`) |
| Frontend worktree | CLEAN (isolated release clone at `988ef591`) |
| Evaluator | Release automation + independent read-only verifier (GitHub Actions gate evidence) |
| Decision | GO |
| Decision reason | Both required gate pairs passed on these exact commits in GitHub Actions (backend `release-local-gates` + `release-docker-gates`, frontend `release-local` + all 6 parallel browser suites + `release-e2e`). The frontend E2E fixture pins backend commit `e65c1c0a484688dd199eb1da6cdc20790842e00d` and tree `675e8b81b8989a29ee7e0696ab201d1a99aa2eaf`, matching the backend candidate byte-for-byte, and every Playwright shard asserted `PASS assembly.backendSha`. No unclassified failure. |

## Gate Policy

### Required Gates (must PASS for GO)

- Backend: `make release-readiness-gates`
- Frontend: `npm run release:check`

### Optional Gates (failure blocks GO only if run and failed)

- Frontend CDP smoke: `npm run release:smoke:cdp`

## Backend Gates

| Gate | Command | Required | Result | Notes |
|---|---|---|---|---|
| Backend local gates | `make release-local-gates` | Yes | PASS | [CI job 147982478044](https://github.com/Fanduzi/ControlHub-Backend/actions/runs/48209703783/job/147982478044) — `go test -race`, `go vet`, `go build`, `govulncheck`, `openapi-validate`, Argon2id verification-budget gate (3m19s) |
| Backend Docker gates | `make release-docker-gates` | Yes (when Docker available) | PASS | [CI job 147982477675](https://github.com/Fanduzi/ControlHub-Backend/actions/runs/48209703783/job/147982477675) — real Docker integration suites plus Schemathesis v4.15.2 `106 passed`, `4496 generated, 4496 passed`, `Schemathesis: all checks passed.` (14m29s) |

Run: <https://github.com/Fanduzi/ControlHub-Backend/actions/runs/48209703783> (commit `e65c1c0a`, attempt 1).

## Frontend Gates

| Gate | Command | Required | Result | Notes |
|---|---|---|---|---|
| Frontend local gates | `npm run release:local` | Yes | PASS | [CI job 148010039300](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148010039300) — runtime, preflight, E2E governance (30 specs), controlled error codes (70 codes), `tsc --noEmit`, ESLint `16.4.6`, `2661 passed` unit tests across `179` files, Next.js `16.4.6` build, `npm audit` clean (`0 allowlisted, 0 blocking`) (4m10s) |
| Frontend browser gates (Go Chromium core) | Go Chromium integration core suite | Yes | PASS | [CI job 148009981161](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148009981161) — governed worksheets, order triage, PG lock evidence, Redis/Mongo/AI workflows (attempt 2 after transient `next dev` hydration timeout on `pg-lock-evidence.mjs:52`; also passed attempt 1 on PR #163 run `48214776807` on identical tree `0f723400`) |
| Frontend browser gates (Go Chromium investigations) | Go Chromium M11/M12 investigations suite | Yes | PASS | [CI job 148009982815](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148009982815) — `TestM12TeamInvestigationBrowser` + `TestServiceInvestigationBrowser` (6m19s) |
| Frontend browser gates (Playwright 3 shards) | `npm run release:e2e` (`PLAYWRIGHT_SHARD=1..3/3`) | Yes | PASS | Shards [1/3](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148010024043) (`90 passed`), [2/3](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148009983954) (`90 passed`), [3/3](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148010047706) (`88 passed`) — `268/268 passed`, each confirming `PASS assembly.backendSha — e65c1c0a484688dd199eb1da6cdc20790842e00d` |
| Frontend browser gate aggregator | `release-e2e` | Yes | PASS | [CI job 148012635915](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148012635915) |
| Frontend live smoke | `npm run release:smoke:cdp` | No | NOT RUN | Optional manual Chrome `--remote-debugging-port=9222` smoke; full live browser coverage exercised in the paired Chromium + Playwright CI jobs above |

Run: <https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030> (commit `988ef591`, attempt 2).

Pairing: `e2e/backend-fixture.env` pinned `CONTROLHUB_BACKEND_SHA=e65c1c0a484688dd199eb1da6cdc20790842e00d` and `CONTROLHUB_BACKEND_TREE=675e8b81b8989a29ee7e0696ab201d1a99aa2eaf`, identical to the backend candidate commit and tree.

## Warning Classification

| Warning | Classification | Justification |
|---|---|---|
| Schemathesis `Schema validation mismatch: 38 operations mostly rejected generated data` | Follow-Up | All `4496/4496` generated test cases across `106` operations passed with zero response schema violations or server errors (`Schemathesis: all checks passed.`); indicates OpenAPI input schemas can be tightened further so fuzzer payloads generate more valid requests. Non-blocking. |
| Backend CI skips browser-paired subtests in backend-only workflow | Accepted | Browser-paired coverage runs in the frontend CI workflow (`release-e2e-integration-browsers-core` & `release-e2e-integration-browsers-investigations`), which passed on the exact paired candidate tree. |
| `npm audit` result | Accepted | `0 allowlisted, 0 blocking`. |

## Skipped Optional Gates

| Gate | Status | Reason |
|---|---|---|
| Frontend CDP smoke | NOT RUN | Optional manual Chrome remote-debugging session on port `9222`; all routes and interactive flows were verified in Chromium by `release-e2e` (`268` Playwright tests + Go Chromium suites) against the exact paired backend. |

## Known Gaps

- Release tags `v0.3.0` point directly at the verified candidate commits (`e65c1c0a` / `988ef591`). This evidence file is merged afterwards as a docs-only commit, matching the `v0.1.0` and `v0.2.0` release pattern.
- No production deploy pipeline, no production database access, and `#147` (PostgreSQL Production Rollout) remains human-gated.

## Failure Classification

| Failure | Classification | Evidence | Owner / Next Action |
|---|---|---|---|
| Frontend `browsers-core` attempt 1 (`pg-lock-evidence.mjs:52` `next dev` hydration timeout) | Transient / Non-blocking | Passed on attempt 2 ([job 148009981161](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/48216190030/job/148009981161)) and on PR #163 attempt 1 (`48214776807`) on identical tree `0f723400` | Follow-up: wait for workspace query-param hydration before clicking Query history tab in `scripts/e2e/pg-lock-evidence.mjs` |

## Release

| Item | Backend | Frontend |
|---|---|---|
| Tag | `v0.3.0` | `v0.3.0` |
| Tag target | `e65c1c0a484688dd199eb1da6cdc20790842e00d` | `988ef591008aa93d3a08f23c2bef65c489f20c1d` |
| Tag points at | verified candidate commit (annotated tag `Release v0.3.0`) | verified candidate commit (annotated tag `Release v0.3.0`) |
| Release | https://github.com/Fanduzi/ControlHub-Backend/releases/tag/v0.3.0 | https://github.com/Fanduzi/ControlHub-Frontend/releases/tag/v0.3.0 |
| Source archive | `ControlHub-Backend-0.3.0.tar.gz`, sha256 `cc6e2273338af1cc6f250156a0c4f74b524aa36e950034487b5de7483819bd9b` | `ControlHub-Frontend-0.3.0.tar.gz`, sha256 `d4aaacdbc7e1c844cc0a67ce42347f06fd35c7fd780bd82036f040be1fb0ecbc` |
| Version in archive | `internal/openapi/openapi.yaml` `version: 0.3.0`, `internal/agentbridge/types.go` `BridgeVersion = "0.3.0"` | `package.json` `"version": "0.3.0"` |

## Go / No-Go Decision

Decision: **GO**

Reason: Both required gate suites passed on the exact tagged commits in GitHub Actions, the frontend browser suite verified the exact paired backend commit and tree across all shards, and all warnings and optional skips are classified with zero blocking items.
