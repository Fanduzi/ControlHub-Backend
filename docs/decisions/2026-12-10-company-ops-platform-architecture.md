# Company-Level Operations Platform Architecture and Production Graduation Boundaries

Status: accepted

Establishes the three-phase architecture guiding ControlHub's evolution from a v1.0.0 CMDB + Multi-Engine Governed Query Workbench into a unified Company-Level Operations Platform while preserving every fail-closed security, audit, and isolation invariant.

## Decision

ControlHub adopts a **three-phase Company-Level Operations Platform architecture**:

### Phase 1 (v1.1.0 Foundation — Production Graduation & DB-Managed Vault Workbooks)

1. **Production Capability Graduation**:
   - Graduate previously `nonproduction`-gated opt-in capabilities so production deployments (`CONTROLHUB_ENVIRONMENT` unset or `production`) can activate them explicitly without setting `CONTROLHUB_ENVIRONMENT=nonproduction`:
     - `CONTROLHUB_DEPLOYMENT_INVESTIGATION=on` (preserving strict Prometheus URL, HTTPS bearer-token, and metric-name validation)
     - `CONTROLHUB_PERSONAL_QUERY_TOKENS=on` (preserving strict non-production target eligibility, per-owner call/row budgets, raw-copy disclosure gates, and machine-attributed audits — personal tokens can NEVER bypass `non_prod_only` or disabled targets)
     - `CONTROLHUB_CATALOG_COLLECTOR_ID` (preserving positive principal ID and exclusive `inventory:catalog-sync` scope checks)
     - `CONTROLHUB_PG_LOCK_EVIDENCE=on` (preserving `CONTROLHUB_PG_HTTP_ENTRIES=on` prerequisite)
     - `CONTROLHUB_CH_PREVIEW_DIR`, `CONTROLHUB_REDIS_WORKSHEET_CONFIG`, `CONTROLHUB_MONGO_WORKSHEET_CONFIG` (preserving absolute-path validation and per-target environment policy enforcement)
   - **Retained Production Hard Blocks**:
     - `CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on` remains **strictly rejected** outside `CONTROLHUB_ENVIRONMENT=nonproduction` (SSRF protection invariant).
     - Console BFF (`https://` origin + `Secure` cookies) and OIDC issuer (`https://`) continue to fail closed in production.
2. **DB-Managed Multi-Engine Workbook Configurations (`workbook_engine_configs`)**:
   - ClickHouse, Redis, and MongoDB governed workbook targets can be configured declaratively in MySQL via fresh-admin operator-session-only endpoints (`/admin/workbook-engines*`) alongside existing file-based manifests.
   - Non-secret target configuration (`address`, `database`, `user`, TLS `remoteTLS`/`serverName`/`caPem`, approved `users`, `tables`/`keys`/`collections`, run `limits`) is strictly separated from credentials. Embedded passwords, DSNs, secrets, and PEM private keys are rejected at the write boundary.
   - Target DSNs resolve exclusively through `CompositeCredentialResolver` (AES-256-GCM Managed Credential Vault first, process environment fallback second). Every config write/delete commits atomically with an `audit_events` row and immediately invalidates cached target pools (`TargetPoolCache.InvalidateAll()`).
   - Target-level `environment_policy` (`disabled`, `non_prod_only`, `all_environments`) is enforced fail-closed on discovery, diagnostics, and execution; `all_environments` allows governed production worksheets for explicitly approved human operators with full disclosure masking, run limits, TLS, and atomic Execution Evidence Pairs.

### Phase 2 (Company-Wide Infrastructure, Alerting & Observability Plane)

1. **Kubernetes & VM/Bare-Metal Estate**:
   - Extend Inventory collectors and typed profiles across Kubernetes clusters/workloads and VM/Bare-Metal host fleets using the existing scoped collector ingestion (`inventory:ingest`), bounded per-principal collector presence, and non-mutating Health Observation (`health:write`) boundaries.
2. **Prometheus, Alertmanager, Grafana & CloudMonitor Correlation**:
   - Ingest structured Prometheus/Alertmanager alerts and correlate active incidents with Inventory topology, Deployment Receipts, and Service Investigations.
   - Provide governed, read-only metric snapshots and deep-links to Grafana dashboards and CloudMonitor telemetry inside Service/Deployment Investigations without turning ControlHub into a raw time-series storage engine.
3. **Enterprise ChatOps & Incident Delivery**:
   - Build on the SSRF-guarded outbound governance webhook engine (`governance_webhooks` + persisted delivery/replay logs) to deliver actionable operational and alert notifications across **Feishu**, **DingTalk**, **WeCom**, and **Slack**.

### Phase 3 (Strictly Governed Operational Runbooks — NO Raw SSH Bastion)

1. **Governed Runbooks**:
   - Operational diagnostics and pre-approved remediation workflows are modeled as typed, versioned, parameterized Runbooks with explicit target eligibility, role/approval gates, bounded output, dry-run/preview semantics, and atomic audit trails.
2. **Explicit Non-Goal — Zero Raw SSH Bastion / Arbitrary Shell**:
   - ControlHub **MUST NEVER** embed an interactive SSH bastion, web PTY terminal, or arbitrary shell-execution proxy.
   - Providing raw shell access collapses ControlHub's least-privilege, disclosure-policy, and deterministic audit guarantees and introduces lateral-movement blast radius incompatible with a governed control plane. Every operational action must cross a typed, validated, policy-checked, and atomically audited boundary.

## Consequences

- Production operators can adopt Deployment Investigations, Personal Query Tokens (strictly scoped to non-production targets), Git Service Catalog Sync, PostgreSQL Lock Evidence, and DB-managed ClickHouse/Redis/MongoDB Vault workbooks through Helm values and Admin APIs without weakening production BFF, OIDC, or SSRF guardrails.
- Multi-engine workbook onboarding no longer requires host-mounted JSON files or pod restarts when using DB-managed configs + Managed Credential Vault.
- Future Phase 2 and Phase 3 workstreams inherit one consistent governance contract: atomic audited mutations, scoped machine principals, encrypted secret separation, SSRF-safe outbound delivery, and zero raw shell exposure.
