# ControlHub v1.22.0 — 5-Minute 6-Engine Local Playground

> [!CAUTION]
> **LOCAL PLAYGROUND / DEMO ONLY — NOT FOR PRODUCTION.**
> This stack enables `CONTROLHUB_ENVIRONMENT=nonproduction`, binds ControlHub to `127.0.0.1:18780` over local HTTP, generates ephemeral self-signed TLS certificates under `./.demo-state/`, and uses demo operator passwords. For production deployments, use [`deploy/compose/`](../compose/), [`charts/controlhub/`](../../charts/controlhub/), or [`deploy/systemd/`](../systemd/) and follow [`docs/company-onboarding.md`](../../docs/company-onboarding.md).

## What Runs Out of the Box

One script (`./seed.sh`) launches ControlHub (`ghcr.io/fanduzi/controlhub:v1.22.0`), its metadata MySQL 8.0, and **all 6 real database engines** pre-wired with Managed Vault credentials, DB-managed workbook configs, column disclosure policies, live diagnostics, Data Dictionary business notes, pending approvals, incidents, HA schedules, on-call rotation, and dependency topology:

| # | Target Name | Engine & Image | Pre-Seeded Demo Scenario |
| --- | --- | --- | --- |
| 1 | **Shop Demo MySQL** | `mysql:8.0` (`shop_demo`) | Governed SQL queries, masked `email`/`phone` + temporary plaintext reveal request, unconfigured `id_card_no` & annotated `ext_contact_1` for PII Auto-Discovery, live Diagnostics & Top SQL |
| 2 | **Shop Demo MySQL Staging** | `mysql:8.0` (`shop_demo_staging`) | Deliberately drifted schema (missing `discount_cents` & `idx_orders_status_created`, extra `legacy_coupon_code`) for instant live **Schema Diff** |
| 3 | **Analytics Demo PG 16** | `postgres:16-alpine` (`analytics_demo`) | `pg_stat_statements`, ~48% dead-tuple bloat (>100k dead tuples on `public.orders`, autovacuum paused, `repackEligible: true`), unused `idx_orders_unused_promo` index, PII columns, and live **PG Maintenance Advisor** |
| 4 | **Ledger Demo TiDB 8.5** | `pingcap/tidb:v8.5.0` (`--store=unistore`, `ledger_demo`) | Governed read-only SQL queries and Explain over `accounts` & `journal_entries` |
| 5 | **Cache Demo Redis 8** | `redis:8.10.3-alpine` (ephemeral TLS + ACL `ch_ro`) | DB-managed Redis workbook: `GET demo:order:note:101`, `HGET demo:order:101 status`, `LRANGE demo:order:events 0 9`, `SMEMBERS demo:order:tags`, `ZRANGE demo:order:scores 0 9 WITHSCORES`, `SLOWLOG GET 10` |
| 6 | **Catalog Demo MongoDB 8** | `mongo:8.0.38` (ephemeral TLS + `mongo_ro`) | DB-managed MongoDB workbook: index-gated `db.orders.find({"status": "paid"})` (with masked `customerEmail`) and bounded `db.orders.aggregate([...])` |
| 7 | **Telemetry Demo ClickHouse 26** | `clickhouse/clickhouse-server:26.8.34.13` (native TLS `9440` + budgeted `ch_ro`) | DB-managed ClickHouse workbook: worksheet SQL & preview over `telemetry_demo.http_events` with `readonly=1` server budgets and masked `caller_email` |

## Prerequisites

- Docker Desktop / Docker Engine with Compose v2 (`docker compose`)
- `openssl`, `curl`, and `python3`
- ~4–6 GB free RAM for running all 6 engines simultaneously
- **LinuxKit `6.19.0`–`7.0.13` / MongoDB `SERVER-121912` compatibility**: `mongo:8.0.38` refuses to boot on Docker Desktop LinuxKit kernels `6.19.0` through `7.0.13` without a glibc rseq tunable (`SERVER-121912`). `deploy/demo/docker-compose.yml` sets `GLIBC_TUNABLES="glibc.pthread.rseq=1"` on `demo-mongo` (verified on `7.0.12-linuxkit`) so the stack starts cleanly out of the box; upgrade Docker Desktop / VM kernel when a newer fixed kernel is available.

## Start in One Command

```bash
cd deploy/demo
./seed.sh
```

Then open **http://localhost:18780** and sign in:

| Role | Email | Password |
| --- | --- | --- |
| Global Admin | `admin@company.local` | `DemoAdmin!2026` |
| Developer (`editor`) | `dev@company.local` | `DemoDev!2026` |

## Guided 5-Minute Tour

1. **Onboarding Hub & Inventory**: Sign in as `admin@company.local`, inspect live asset/integration counts (`GET /admin/onboarding/summary`), and open **Topology** to see `Shop Checkout API`, `Analytics Ingest Worker`, and `Ledger Settlement API` linked to all 7 database targets.
2. **6-Engine Query Workbench**: Run saved queries across MySQL, PostgreSQL, and TiDB; inspect masked `email`/`phone` cells and approve `dev@company.local`'s pending temporary plaintext reveal request; then switch to **Cache Demo Redis 8**, **Catalog Demo MongoDB 8**, and **Telemetry Demo ClickHouse 26**.
3. **Schema Diff & Data Dictionary**: Diff **Shop Demo MySQL** against **Shop Demo MySQL Staging** to inspect the missing `discount_cents` column and index; search `"手机号"` or `"bloat"` in Data Dictionary and open the ER Diagram.
4. **PII Auto-Discovery**: Run PII Discovery on **Shop Demo MySQL** to catch both `id_card_no` (column-name heuristic) and `ext_contact_1` (matched via team Data Dictionary note `"用户手机号备用字段"`) and bulk-apply `masked_no_copy`.
5. **Live DB Diagnostics & PG Advisor**: Open **Analytics Demo PG 16** diagnostics and **PG Maintenance Advisor** to inspect live dead-tuple bloat on `public.orders` (>100k dead tuples, `repackEligible: true`, matching the seeded P2 incident), unused index `idx_orders_unused_promo`, and `pg_repack` eligibility.
6. **Governance & Operations**: Review the pending SQL change request, open P2 bloat incident, built-in HA schedules (`db_diagnostics_sweep` & `db_health_digest`), and `Platform Primary On-Call` rotation.

## Tear Down

From inside `deploy/demo`:

```bash
docker compose down -v
rm -rf .demo-state
```
