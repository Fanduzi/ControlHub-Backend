# ControlHub Release Candidate Evidence

> History rewritten on 2026-12-04 to strip AI co-author trailers. The commit
> SHAs, tree SHAs and archive digests recorded below describe the pre-rewrite
> objects; a local bundle of that history is kept outside the repository.

## Candidate

| Field | Value |
|---|---|
| Candidate ID | 2026-12-03-controlhub-rc-local |
| Date | 2026-12-03 |
| Release | v0.1.0 |
| Backend commit | `e410036d7413263a8f4d7c028e72a439d53d5928` (tree `7d67728b101b22c6dc2b78ed3aa8e2319a9c7837`) |
| Frontend commit | `428483b8c875bae9b0e7275943969331ce4c709a` (tree `002999b3db7809e6a09d16054e9f63c991024c2c`) |
| Backend worktree | CLEAN (isolated checkout, detached at candidate) |
| Frontend worktree | CLEAN (isolated checkout, detached at candidate) |
| Evaluator | Release worker (isolated worktrees, GitHub Actions gate evidence) |
| Decision | GO |
| Decision reason | Both required gate pairs passed on these exact commits in GitHub Actions (backend `release-local-gates` + `release-docker-gates`, frontend `release-local` + `release-e2e`). The frontend E2E fixture pins backend tree `7d67728b…`, which matches the backend candidate tree, so the pair is verified together. No unclassified failure. |

## Gate Policy

### Required Gates (must PASS for GO)

- Backend: `make release-readiness-gates`
- Frontend: `npm run release:check`

### Optional Gates (failure blocks GO only if run and failed)

- Frontend CDP smoke: `npm run release:smoke:cdp`

## Backend Gates

| Gate | Command | Required | Result | Notes |
|---|---|---|---|---|
| Backend local gates | `make release-local-gates` | Yes | PASS | [CI job 143966165087](https://github.com/Fanduzi/ControlHub-Backend/actions/runs/47022119910/job/143966165087) — go test, vet, build, openapi-validate |
| Backend Docker gates | `make release-docker-gates` | Yes (when Docker available) | PASS | [CI job 143966165525](https://github.com/Fanduzi/ControlHub-Backend/actions/runs/47022119910/job/143966165525) — integration suite plus Schemathesis `3694 generated, 3694 passed`, `all checks passed` |

Run: <https://github.com/Fanduzi/ControlHub-Backend/actions/runs/47022119910> (commit `e410036`, attempt 1).

## Frontend Gates

| Gate | Command | Required | Result | Notes |
|---|---|---|---|---|
| Frontend local gates | `npm run release:local` | Yes | PASS | [CI job 143966226571](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/47022137494/job/143966226571) — preflight, governance, typecheck, lint, `2312 passed` unit tests across `148` files, build, `npm audit` clean (0 allowlisted, 0 blocking) |
| Frontend browser gates | `npm run release:e2e` | Yes | PASS | [CI job 143966227066](https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/47022137494/job/143966227066) — `259 passed (17.4m)`, including `PASS assembly.backendSha — 8455662e002fe23607faa6f216d2c06c051b90ab` |
| Frontend live smoke | `npm run release:smoke:cdp` | No | NOT RUN | Requires a manually started Chrome with `--remote-debugging-port=9222`; the equivalent six-page check was executed instead (see Live Browser Smoke) |

Run: <https://github.com/Fanduzi/ControlHub-Frontend/actions/runs/47022137494> (commit `428483b`, attempt 1).

Pairing: the E2E fixture pinned `CONTROLHUB_BACKEND_TREE=7d67728b101b22c6dc2b78ed3aa8e2319a9c7837`, identical to the backend candidate tree, so the browser gates ran against this exact backend tree.

## Live Browser Smoke

Executed with the repository's Playwright/Chromium against an isolated non-production fixture (backend candidate built from `e410036`, MySQL `8.0.46`, frontend candidate served by Next dev), because no Chrome CDP session was available for `release:smoke:cdp`. Every page was loaded after a real UI login; console errors, page errors and HTTP >= 400 responses were recorded per page and none occurred.

| URL | Expected | Result | Notes |
|---|---|---|---|
| `/overview?environment=prod` | Attention queue loads | PASS | HTTP 200, "Operational posture" rendered |
| `/databases?environment=prod` | Database list controls usable | PASS | HTTP 200, "Database clusters and instances" rendered |
| `/resources/19` | Abnormal cluster detail loads | PASS | Fixture has no resource `14`; used its own ClickHouse cluster record. "Identity and ownership" rendered |
| `/resources/27` | Healthy instance detail loads | PASS | Fixture has no resource `22`; used its own node record. "Identity and ownership" rendered |
| `/resources?page=1&pageSize=1` | Resource pagination loads | PASS | HTTP 200, "Rows per page" control present |
| `/audits?page=1&pageSize=1` | Audit pagination loads | PASS | HTTP 200, heading is "Baseline audit events"; "Rows per page" control present |

Raw result: isolated run `smoke/page-check.json` (kept outside the repository).

## Warning Classification

| Warning | Classification | Justification |
|---|---|---|
| Backend CI skips browser-paired subtests (`TestDeploymentInvestigationHTTP/chromium`, `/chromium_truncated`, `TestPGLockEvidenceHTTP/chromium`, `TestFirstQueryOnboardingHTTP`, `TestCrossEngineOrderTriageHTTP`) | Accepted | Browser-paired coverage runs in the frontend main browser suite, which passed on the paired candidate (`259 passed`, assembly pin matched). |
| Backend CI skips `TestPGKeyedHTTP_VersionMatrix/postgres:14,15,17` | Accepted | Optional PostgreSQL version probes; the default matrix engine passed and the probes were verified locally on the same candidate during M10 delivery. |
| `npm audit` result | Accepted | `0 allowlisted, 0 blocking`. |

No Schemathesis `validation_mismatch` warning occurred in this run (`3694 generated, 3694 passed`).

## Skipped Optional Gates

| Gate | Status | Reason |
|---|---|---|
| Frontend CDP smoke | NOT RUN | Requires a manually started Chrome remote debugging session on port 9222. The same six URLs were checked with Playwright/Chromium against the isolated fixture; all PASS. |

## Known Gaps

- Release tags point at the verified candidate commits. This evidence file is merged afterwards as a docs-only commit, so the tagged archives do not contain it.
- The Live Browser Smoke used fixture-owned resource IDs because a freshly migrated fixture has no resources `14`/`22`; both pages exercised the full detail route and its identity/ownership section.
- No deploys, no production access, no data writes outside the disposable fixture.

## Failure Classification

| Failure | Classification | Evidence | Owner / Next Action |
|---|---|---|---|
| None recorded | — | Backend run `47022119910`, frontend run `47022137494`, local browser smoke | — |

## Release

| Item | Backend | Frontend |
|---|---|---|
| Tag | `v0.1.0` | `v0.1.0` |
| Tag target | `e410036d7413263a8f4d7c028e72a439d53d5928` | `428483b8c875bae9b0e7275943969331ce4c709a` |
| Tag points at | the verified candidate commit (lightweight tag resolved to `commit`) | the verified candidate commit (lightweight tag resolved to `commit`) |
| Release | https://github.com/Fanduzi/ControlHub-Backend/releases/tag/v0.1.0 | https://github.com/Fanduzi/ControlHub-Frontend/releases/tag/v0.1.0 |
| Source archive | `ControlHub-Backend-0.1.0.tar.gz`, sha256 `dab4511f19e734197d3f7ad0bfeda462e5295f7b1d5aefd42dc6959f14a13e19` | `ControlHub-Frontend-0.1.0.tar.gz`, sha256 `bcd0686ce9273b54541895cc68506f6e1062180d1213b9b151e298a07df77bd8` |
| Version in archive | `internal/openapi/openapi.yaml` `version: 0.1.0` | `package.json` `"version": "0.1.0"` |

## Go / No-Go Decision

Decision: **GO**

Reason: Both required gates passed on the recorded commits, the frontend browser gates ran against the same backend tree, and the optional six-page browser smoke passed locally. Every warning and skip is classified Accepted; nothing is Blocking.
