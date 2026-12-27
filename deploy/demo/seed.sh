#!/usr/bin/env bash
# ==============================================================================
# ControlHub v1.25.2 — 6-Engine Local Playground Bootstrap & Seeder
#
# WARNING: LOCAL PLAYGROUND / DEMO ONLY — NOT FOR PRODUCTION.
# Generates ephemeral local TLS certificates and local demo secrets under
# ./deploy/demo/.demo-state/, boots all 6 real database engines + ControlHub,
# seeds realistic schemas/bloat/drift/PII data, and wires all 7 targets via
# ControlHub's live REST API.
# ==============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE_FILE="${SCRIPT_DIR}/docker-compose.yml"
STATE_DIR="${SCRIPT_DIR}/.demo-state"
TLS_DIR="${STATE_DIR}/tls"
CH_DIR="${STATE_DIR}/clickhouse"
ENV_FILE="${STATE_DIR}/demo.env"

CONTROLHUB_PORT="${CONTROLHUB_DEMO_PORT:-18780}"
API_URL="http://127.0.0.1:${CONTROLHUB_PORT}"

# Local playground operator accounts (NEVER use these outside local evaluation)
ADMIN_EMAIL="${DEMO_ADMIN_EMAIL:-admin@company.local}"
ADMIN_PASSWORD="${DEMO_ADMIN_PASSWORD:-DemoAdmin!2026}"
DEV_EMAIL="${DEMO_DEV_EMAIL:-dev@company.local}"
DEV_PASSWORD="${DEMO_DEV_PASSWORD:-DemoDev!2026}"

# Local playground database passwords
MYSQL_ROOT_PASS="${DEMO_DB_ROOT_PASSWORD:-demo_mysql_root_only}"
MYSQL_RO_PASS="demo_mysql_ro_pass"
MYSQL_DIAG_PASS="demo_mysql_diag_pass"
MYSQL_EXEC_PASS="demo_mysql_exec_pass"
PG_SUPER_PASS="${DEMO_PG_SUPER_PASSWORD:-demo_pg_super_only}"
PG_RO_PASS="demo_pg_ro_pass"
PG_DIAG_PASS="demo_pg_diag_pass"
TIDB_RO_PASS="demo_tidb_ro_pass"
REDIS_ADMIN_PASS="${DEMO_REDIS_ADMIN_PASSWORD:-demo_redis_admin_only}"
REDIS_RO_PASS="demo_redis_ro_pass"
MONGO_ROOT_PASS="${DEMO_MONGO_ROOT_PASSWORD:-demo_mongo_root_only}"
MONGO_RO_PASS="demo_mongo_ro_pass"
CH_ADMIN_PASS="${DEMO_CH_ADMIN_PASSWORD:-demo_ch_admin_only}"
CH_RO_PASS="demo_ch_ro_pass"

log() {
  printf '\033[1;34m[demo]\033[0m %s\n' "$*"
}

warn() {
  printf '\033[1;33m[demo]\033[0m %s\n' "$*" >&2
}

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Error: required command '$1' not found in PATH." >&2
    exit 1
  fi
}

require_cmd docker
require_cmd openssl
require_cmd curl
require_cmd python3

compose() {
  docker compose -f "${COMPOSE_FILE}" --env-file "${ENV_FILE}" "$@"
}

# ------------------------------------------------------------------------------
# 1. Generate ephemeral local TLS certs, ClickHouse configs, and demo.env
# ------------------------------------------------------------------------------
prepare_state() {
  mkdir -p "${TLS_DIR}/redis" "${TLS_DIR}/mongo" "${TLS_DIR}/clickhouse" "${CH_DIR}"
  chmod 755 "${STATE_DIR}" "${TLS_DIR}" "${TLS_DIR}/redis" "${TLS_DIR}/mongo" "${TLS_DIR}/clickhouse" "${CH_DIR}"
  # Remove any legacy shared cert directory (which previously held ca.key).
  rm -rf "${STATE_DIR}/certs"

  if [ ! -f "${ENV_FILE}" ]; then
    log "Generating ephemeral local demo secrets under ${ENV_FILE}..."
    local jwt_secret bff_key vault_key
    jwt_secret="$(openssl rand -hex 32)"
    bff_key="$(openssl rand -base64 32 | tr -d '\n')"
    vault_key="$(openssl rand -base64 32 | tr -d '\n')"
    cat > "${ENV_FILE}" <<EOF
CONTROLHUB_DEMO_PORT=${CONTROLHUB_PORT}
DEMO_JWT_SECRET=${jwt_secret}
DEMO_BFF_SESSION_KEY=${bff_key}
DEMO_VAULT_KEY=${vault_key}
DEMO_META_MYSQL_PASSWORD=demo_meta_mysql_pass_only
DEMO_META_MYSQL_ROOT_PASSWORD=demo_meta_root_pass_only
DEMO_DB_ROOT_PASSWORD=${MYSQL_ROOT_PASS}
DEMO_PG_SUPER_PASSWORD=${PG_SUPER_PASS}
DEMO_REDIS_ADMIN_PASSWORD=${REDIS_ADMIN_PASS}
DEMO_MONGO_ROOT_PASSWORD=${MONGO_ROOT_PASS}
DEMO_CH_ADMIN_PASSWORD=${CH_ADMIN_PASS}
EOF
    chmod 600 "${ENV_FILE}"
  fi

  if [ ! -f "${TLS_DIR}/ca.crt" ] \
    || [ ! -f "${TLS_DIR}/redis/demo-redis.key" ] \
    || [ ! -f "${TLS_DIR}/mongo/demo-mongo.pem" ] \
    || [ ! -f "${TLS_DIR}/clickhouse/demo-clickhouse.key" ]; then
    log "Generating ephemeral local TLS CA and per-service certs for Redis, MongoDB, and ClickHouse..."
    local ca_priv
    ca_priv="$(mktemp -d "${STATE_DIR}/ca-private.XXXXXX")"
    chmod 700 "${ca_priv}"

    openssl req -x509 -newkey rsa:2048 -nodes \
      -keyout "${ca_priv}/ca.key" \
      -out "${ca_priv}/ca.crt" \
      -days 30 \
      -subj "/CN=ControlHub Local Demo CA" >/dev/null 2>&1
    chmod 600 "${ca_priv}/ca.key"

    sign_service_cert() {
      local svc="$1" out_dir="$2"
      local ext_file="${ca_priv}/${svc}.ext"
      cat > "${ext_file}" <<EOF
authorityKeyIdentifier=keyid,issuer
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth,clientAuth
subjectAltName=DNS:${svc},DNS:localhost,IP:127.0.0.1
EOF
      openssl req -newkey rsa:2048 -nodes \
        -keyout "${out_dir}/${svc}.key" \
        -out "${ca_priv}/${svc}.csr" \
        -subj "/CN=${svc}" >/dev/null 2>&1
      openssl x509 -req \
        -in "${ca_priv}/${svc}.csr" \
        -CA "${ca_priv}/ca.crt" \
        -CAkey "${ca_priv}/ca.key" \
        -CAcreateserial \
        -out "${out_dir}/${svc}.crt" \
        -days 30 \
        -extfile "${ext_file}" >/dev/null 2>&1
      rm -f "${ca_priv}/${svc}.csr" "${ext_file}"
    }

    sign_service_cert "demo-redis" "${TLS_DIR}/redis"
    sign_service_cert "demo-mongo" "${ca_priv}"
    cat "${ca_priv}/demo-mongo.crt" "${ca_priv}/demo-mongo.key" > "${TLS_DIR}/mongo/demo-mongo.pem"
    sign_service_cert "demo-clickhouse" "${TLS_DIR}/clickhouse"

    cp "${ca_priv}/ca.crt" "${TLS_DIR}/ca.crt"
    # Delete the CA signing key immediately after issuing service certs so no container can ever read it.
    rm -rf "${ca_priv}"

    # Per-service keypairs are mounted ONLY into their respective container.
    chmod 644 "${TLS_DIR}/ca.crt" \
      "${TLS_DIR}/redis/demo-redis.crt" "${TLS_DIR}/redis/demo-redis.key" \
      "${TLS_DIR}/mongo/demo-mongo.pem" \
      "${TLS_DIR}/clickhouse/demo-clickhouse.crt" "${TLS_DIR}/clickhouse/demo-clickhouse.key"
  fi

  cat > "${CH_DIR}/tls.xml" <<'EOF'
<clickhouse>
  <tcp_port_secure>9440</tcp_port_secure>
  <openSSL>
    <server>
      <certificateFile>/etc/clickhouse-server/demo-certs/demo-clickhouse.crt</certificateFile>
      <privateKeyFile>/etc/clickhouse-server/demo-certs/demo-clickhouse.key</privateKeyFile>
      <caConfig>/etc/clickhouse-server/demo-ca/ca.crt</caConfig>
      <verificationMode>none</verificationMode>
      <loadDefaultCAFile>false</loadDefaultCAFile>
      <cacheSessions>true</cacheSessions>
      <disableProtocols>sslv2,sslv3</disableProtocols>
      <preferServerCiphers>true</preferServerCiphers>
    </server>
    <client>
      <caConfig>/etc/clickhouse-server/demo-ca/ca.crt</caConfig>
      <loadDefaultCAFile>false</loadDefaultCAFile>
      <verificationMode>strict</verificationMode>
    </client>
  </openSSL>
</clickhouse>
EOF

  cat > "${CH_DIR}/users.xml" <<EOF
<clickhouse>
  <profiles>
    <ch_ro_budgeted>
      <readonly>1</readonly>
      <allow_ddl>0</allow_ddl>
      <max_execution_time>5</max_execution_time>
      <max_result_rows>4096</max_result_rows>
      <max_result_bytes>1048576</max_result_bytes>
      <max_rows_to_read>100000</max_rows_to_read>
      <max_memory_usage>134217728</max_memory_usage>
      <result_overflow_mode>throw</result_overflow_mode>
      <read_overflow_mode>throw</read_overflow_mode>
      <timeout_overflow_mode>throw</timeout_overflow_mode>
      <constraints>
        <readonly><readonly/></readonly>
        <allow_ddl><readonly/></allow_ddl>
        <max_execution_time><max>5</max></max_execution_time>
        <max_result_rows><max>4096</max></max_result_rows>
        <max_result_bytes><max>1048576</max></max_result_bytes>
        <max_rows_to_read><max>100000</max></max_rows_to_read>
        <max_memory_usage><max>134217728</max></max_memory_usage>
        <result_overflow_mode><readonly/></result_overflow_mode>
        <read_overflow_mode><readonly/></read_overflow_mode>
        <timeout_overflow_mode><readonly/></timeout_overflow_mode>
      </constraints>
    </ch_ro_budgeted>
  </profiles>
  <users>
    <ch_ro>
      <password>${CH_RO_PASS}</password>
      <profile>ch_ro_budgeted</profile>
      <networks><ip>::/0</ip></networks>
      <grants>
        <query>GRANT SELECT ON telemetry_demo.*</query>
        <query>GRANT SELECT ON system.parts</query>
      </grants>
    </ch_ro>
  </users>
</clickhouse>
EOF
  chmod 644 "${CH_DIR}/tls.xml" "${CH_DIR}/users.xml"
}

if [ "${1:-}" = "--prepare-only" ]; then
  prepare_state
  log "Prepared ephemeral demo state under ${STATE_DIR}."
  exit 0
fi

# ------------------------------------------------------------------------------
# 2. Boot all containers and wait for readiness
# ------------------------------------------------------------------------------
prepare_state
log "Starting ControlHub v1.25.2 + all 6 database engines via Docker Compose..."
compose up -d --wait

wait_http() {
  local url="$1"
  for _ in $(seq 1 60); do
    if curl -fsS "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  echo "Error: timed out waiting for ${url}" >&2
  exit 1
}

wait_http "${API_URL}/readyz"
log "ControlHub /readyz is healthy."

# ------------------------------------------------------------------------------
# 3. Bootstrap admin account and obtain operator Bearer tokens
# ------------------------------------------------------------------------------
log "Ensuring local admin operator (${ADMIN_EMAIL})..."
compose run --rm --no-deps \
  -e "BOOTSTRAP_ADMIN_EMAIL=${ADMIN_EMAIL}" \
  -e "BOOTSTRAP_ADMIN_PASSWORD=${ADMIN_PASSWORD}" \
  controlhub bootstrap-admin >/dev/null 2>&1 || true

API_RESP_BODY=""
API_RESP_STATUS=""

api_error_summary() {
  printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
    code = d.get("error", "")
    msg = d.get("message", "")
    if code or msg:
        print(f"{code}: {msg}".strip(": "))
        sys.exit(0)
except Exception:
    pass
print("unexpected non-JSON response")
'
}

api_request() {
  local method="$1" path="$2" body="${3:-}" token="${4:-$ADMIN_TOKEN}"
  local tmp_body
  tmp_body="$(mktemp)"
  if [ -n "$body" ]; then
    API_RESP_STATUS="$(curl -sS -o "$tmp_body" -w '%{http_code}' -X "$method" "${API_URL}${path}" \
      -H "Authorization: Bearer ${token}" \
      -H "Content-Type: application/json" \
      -d "$body")"
  else
    API_RESP_STATUS="$(curl -sS -o "$tmp_body" -w '%{http_code}' -X "$method" "${API_URL}${path}" \
      -H "Authorization: Bearer ${token}")"
  fi
  API_RESP_BODY="$(cat "$tmp_body")"
  rm -f "$tmp_body"
}

api_expect() {
  local expected_csv="$1" method="$2" path="$3" body="${4:-}" token="${5:-$ADMIN_TOKEN}"
  api_request "$method" "$path" "$body" "$token"
  case ",${expected_csv}," in
    *",${API_RESP_STATUS},"*)
      return 0
      ;;
    *)
      echo "Error: ${method} ${path} failed with HTTP ${API_RESP_STATUS} ($(api_error_summary))" >&2
      exit 1
      ;;
  esac
}

login_token() {
  local email="$1" password="$2"
  local tmp_body status body
  tmp_body="$(mktemp)"
  status="$(curl -sS -o "$tmp_body" -w '%{http_code}' -X POST "${API_URL}/auth/login" \
    -H "Content-Type: application/json" \
    -d "$(python3 -c 'import json,sys; print(json.dumps({"email":sys.argv[1],"password":sys.argv[2]}))' "$email" "$password")")"
  body="$(cat "$tmp_body")"
  rm -f "$tmp_body"
  if [ "$status" != "200" ]; then
    API_RESP_BODY="$body"
    echo "Error: POST /auth/login for ${email} failed with HTTP ${status} ($(api_error_summary))" >&2
    exit 1
  fi
  printf '%s' "$body" | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])'
}

ADMIN_TOKEN="$(login_token "${ADMIN_EMAIL}" "${ADMIN_PASSWORD}")"

# Create developer account (dev@company.local)
api_expect "200,201,409" POST /admin/users "$(python3 -c 'import json,sys; print(json.dumps({"email":sys.argv[1],"displayName":"Demo Developer","role":"editor","accessMode":"global","password":sys.argv[2]}))' "$DEV_EMAIL" "$DEV_PASSWORD")"
if [ "${API_RESP_STATUS}" = "200" ] || [ "${API_RESP_STATUS}" = "201" ]; then
  DEV_USER_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
else
  api_expect "200" GET "/admin/users?q=${DEV_EMAIL}"
  DEV_USER_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; email=sys.argv[1]; items=json.load(sys.stdin).get("items",[]); print(next((str(u["id"]) for u in items if u.get("email")==email), ""))' "${DEV_EMAIL}")"
fi
if [ -z "${DEV_USER_ID}" ]; then
  echo "Error: unable to resolve developer operator ID for ${DEV_EMAIL}." >&2
  exit 1
fi

api_expect "200" GET "/admin/users?q=${ADMIN_EMAIL}"
ADMIN_USER_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; email=sys.argv[1]; items=json.load(sys.stdin).get("items",[]); print(next((str(u["id"]) for u in items if u.get("email")==email), ""))' "${ADMIN_EMAIL}")"
if [ -z "${ADMIN_USER_ID}" ]; then
  echo "Error: unable to resolve admin operator ID for ${ADMIN_EMAIL}." >&2
  exit 1
fi
DEV_TOKEN="$(login_token "${DEV_EMAIL}" "${DEV_PASSWORD}")"
log "Operators ready: admin(id=${ADMIN_USER_ID}) and dev(id=${DEV_USER_ID})."

# ------------------------------------------------------------------------------
# 4. Seed all 6 real database engines
# ------------------------------------------------------------------------------
log "Seeding Engine 1/6: MySQL 8.0 (shop_demo + drifted shop_demo_staging)..."
compose exec -T demo-mysql mysql --default-character-set=utf8mb4 -uroot "-p${MYSQL_ROOT_PASS}" <<SQL
CREATE DATABASE IF NOT EXISTS shop_demo CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE DATABASE IF NOT EXISTS shop_demo_staging CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;

CREATE USER IF NOT EXISTS 'ch_ro'@'%' IDENTIFIED BY '${MYSQL_RO_PASS}';
GRANT SELECT ON shop_demo.* TO 'ch_ro'@'%';
GRANT SELECT ON shop_demo_staging.* TO 'ch_ro'@'%';

CREATE USER IF NOT EXISTS 'ch_diag_ro'@'%' IDENTIFIED BY '${MYSQL_DIAG_PASS}';
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'ch_diag_ro'@'%';
GRANT SELECT ON performance_schema.* TO 'ch_diag_ro'@'%';
GRANT SHOW VIEW ON shop_demo.* TO 'ch_diag_ro'@'%';
GRANT SHOW VIEW ON shop_demo_staging.* TO 'ch_diag_ro'@'%';

CREATE USER IF NOT EXISTS 'ch_exec'@'%' IDENTIFIED BY '${MYSQL_EXEC_PASS}';
GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, CREATE, DROP, TRIGGER ON shop_demo_staging.* TO 'ch_exec'@'%';
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'ch_exec'@'%';
FLUSH PRIVILEGES;

USE shop_demo;
CREATE TABLE IF NOT EXISTS customers (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  customer_code VARCHAR(32) NOT NULL UNIQUE,
  full_name VARCHAR(120) NOT NULL COMMENT 'Customer full display name',
  email VARCHAR(191) NOT NULL COMMENT 'Primary contact email',
  phone VARCHAR(32) NOT NULL COMMENT 'Mobile phone number',
  id_card_no VARCHAR(32) NOT NULL DEFAULT '' COMMENT 'National ID card number',
  ext_contact_1 VARCHAR(64) NOT NULL DEFAULT '' COMMENT 'Legacy extension column',
  tier ENUM('free','pro','enterprise') NOT NULL DEFAULT 'free',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB COMMENT='Core e-commerce customer directory';

CREATE TABLE IF NOT EXISTS orders (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  order_no VARCHAR(32) NOT NULL UNIQUE,
  customer_id BIGINT UNSIGNED NOT NULL,
  status ENUM('pending','paid','shipped','refunded') NOT NULL DEFAULT 'pending',
  total_cents BIGINT NOT NULL,
  discount_cents BIGINT NOT NULL DEFAULT 0 COMMENT 'Applied promotional discount in cents',
  currency CHAR(3) NOT NULL DEFAULT 'USD',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_orders_customer (customer_id),
  KEY idx_orders_status_created (status, created_at),
  CONSTRAINT fk_orders_customer FOREIGN KEY (customer_id) REFERENCES customers(id)
) ENGINE=InnoDB COMMENT='Customer purchase orders';

INSERT IGNORE INTO customers (id, customer_code, full_name, email, phone, id_card_no, ext_contact_1, tier) VALUES
  (1, 'CUST-1001', 'Alice Chen', 'alice.chen@acme.test', '+1-415-555-0101', '310101199001011234', '13800138001', 'enterprise'),
  (2, 'CUST-1002', 'Bob Martinez', 'bob.martinez@acme.test', '+1-415-555-0102', '310101198805125678', '13800138002', 'pro'),
  (3, 'CUST-1003', 'Carol Sato', 'carol.sato@acme.test', '+1-415-555-0103', '310101199311229012', '13800138003', 'free');

INSERT IGNORE INTO orders (id, order_no, customer_id, status, total_cents, discount_cents, currency) VALUES
  (101, 'ORD-2026-0001', 1, 'paid', 14900, 1500, 'USD'),
  (102, 'ORD-2026-0002', 2, 'shipped', 8900, 0, 'USD'),
  (103, 'ORD-2026-0003', 1, 'pending', 25900, 2000, 'USD'),
  (104, 'ORD-2026-0004', 3, 'refunded', 4200, 500, 'USD');

-- Deliberately drifted staging schema for live Schema Diff showcase:
--   * Missing orders.discount_cents column
--   * Missing orders.idx_orders_status_created index
--   * Extra legacy_coupon_code column
USE shop_demo_staging;
CREATE TABLE IF NOT EXISTS customers (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  customer_code VARCHAR(32) NOT NULL UNIQUE,
  full_name VARCHAR(120) NOT NULL,
  email VARCHAR(191) NOT NULL,
  phone VARCHAR(32) NOT NULL,
  tier ENUM('free','pro','enterprise') NOT NULL DEFAULT 'free',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS orders (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  order_no VARCHAR(32) NOT NULL UNIQUE,
  customer_id BIGINT UNSIGNED NOT NULL,
  status ENUM('pending','paid','shipped','refunded') NOT NULL DEFAULT 'pending',
  total_cents BIGINT NOT NULL,
  legacy_coupon_code VARCHAR(32) NULL,
  currency CHAR(3) NOT NULL DEFAULT 'USD',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_orders_customer (customer_id),
  CONSTRAINT fk_stg_orders_customer FOREIGN KEY (customer_id) REFERENCES customers(id)
) ENGINE=InnoDB;

INSERT IGNORE INTO customers (id, customer_code, full_name, email, phone, tier) VALUES
  (1, 'CUST-1001', 'Alice Chen', 'alice.chen@staging.test', '+1-415-555-0199', 'enterprise');
INSERT IGNORE INTO orders (id, order_no, customer_id, status, total_cents, legacy_coupon_code, currency) VALUES
  (101, 'ORD-STG-0001', 1, 'paid', 14900, 'LEGACY10', 'USD');
SQL

# Refresh InnoDB persistent table statistics so information_schema.TABLES reports
# accurate DATA_LENGTH, INDEX_LENGTH, and TABLE_ROWS to both seed anchoring and live sweeps.
compose exec -T demo-mysql mysql --default-character-set=utf8mb4 -uroot "-p${MYSQL_ROOT_PASS}" <<'SQL' >/dev/null
ANALYZE TABLE shop_demo.customers, shop_demo.orders, shop_demo_staging.customers, shop_demo_staging.orders;
SQL

log "Seeding Engine 2/6: PostgreSQL 16 (analytics_demo with pg_stat_statements, >100k dead tuples / ~48% bloat, unused index & PII)..."
compose exec -T -e "PGPASSWORD=${PG_SUPER_PASS}" demo-postgres psql -v ON_ERROR_STOP=1 -U postgres -d analytics_demo <<SQL
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;

DO \$\$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ch_ro') THEN
    CREATE ROLE ch_ro LOGIN PASSWORD '${PG_RO_PASS}';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ch_diag_ro') THEN
    CREATE ROLE ch_diag_ro LOGIN PASSWORD '${PG_DIAG_PASS}';
  END IF;
END
\$\$;

GRANT CONNECT ON DATABASE analytics_demo TO ch_ro, ch_diag_ro;
GRANT USAGE ON SCHEMA public TO ch_ro, ch_diag_ro;
GRANT pg_monitor TO ch_diag_ro;

CREATE TABLE IF NOT EXISTS public.orders (
  id BIGSERIAL PRIMARY KEY,
  order_no TEXT NOT NULL,
  region TEXT NOT NULL,
  status TEXT NOT NULL,
  amount_cents BIGINT NOT NULL,
  promo_code TEXT NOT NULL DEFAULT '',
  customer_email TEXT NOT NULL,
  customer_phone TEXT NOT NULL,
  tax_id TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Disable autovacuum on orders so the demo consistently shows >100k dead tuples (~48% bloat)
-- qualifying for PG Maintenance Advisor & pg_repack eligibility showcase.
ALTER TABLE public.orders SET (autovacuum_enabled = false);
CREATE INDEX IF NOT EXISTS idx_orders_region_status ON public.orders (region, status);
CREATE INDEX IF NOT EXISTS idx_orders_unused_promo ON public.orders (promo_code);

DO \$\$
BEGIN
  IF (SELECT count(*) FROM public.orders) = 0 THEN
    INSERT INTO public.orders (order_no, region, status, amount_cents, promo_code, customer_email, customer_phone, tax_id)
    SELECT
      'PG-ORD-' || lpad(g::text, 6, '0'),
      (ARRAY['us-east','eu-west','ap-sg'])[1 + (g % 3)],
      (ARRAY['paid','shipped','pending'])[1 + (g % 3)],
      1000 + (g * 37) % 50000,
      'PROMO-' || (g % 25),
      'user' || g || '@analytics.test',
      '+1-650-555-' || lpad((g % 10000)::text, 4, '0'),
      'TAX-' || lpad(g::text, 9, '0')
    FROM generate_series(1, 120000) AS g;

    -- Create ~110,000 dead tuples (~47.8% bloat, exceeding the 100k / 25% pg_repack threshold)
    UPDATE public.orders
       SET status = 'settled', amount_cents = amount_cents + 100
     WHERE id <= 110000;
  END IF;
END
\$\$;

GRANT SELECT ON ALL TABLES IN SCHEMA public TO ch_ro;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO ch_ro;
SQL

# Refresh PostgreSQL statistics in a separate psql session after the write transaction commits
# so pg_stat_user_tables reports accurate n_live_tup and n_dead_tup to PG Maintenance Advisor.
compose exec -T -e "PGPASSWORD=${PG_SUPER_PASS}" demo-postgres psql -v ON_ERROR_STOP=1 -U postgres -d analytics_demo <<SQL >/dev/null
ANALYZE public.orders;
SELECT count(*) FROM public.orders WHERE region = 'us-east' AND status = 'settled';
SQL

log "Seeding Engine 3/6: TiDB 8.5 unistore (ledger_demo)..."
compose exec -T demo-mysql mysql --default-character-set=utf8mb4 -h demo-tidb -P 4000 -uroot <<SQL
CREATE DATABASE IF NOT EXISTS ledger_demo;
CREATE USER IF NOT EXISTS 'ch_ro'@'%' IDENTIFIED BY '${TIDB_RO_PASS}';
GRANT SELECT ON ledger_demo.* TO 'ch_ro'@'%';
FLUSH PRIVILEGES;

USE ledger_demo;
CREATE TABLE IF NOT EXISTS accounts (
  id BIGINT PRIMARY KEY,
  account_code VARCHAR(32) NOT NULL UNIQUE,
  account_type VARCHAR(24) NOT NULL,
  currency CHAR(3) NOT NULL DEFAULT 'USD',
  balance_cents BIGINT NOT NULL DEFAULT 0,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS journal_entries (
  id BIGINT PRIMARY KEY,
  tx_ref VARCHAR(40) NOT NULL,
  debit_account_id BIGINT NOT NULL,
  credit_account_id BIGINT NOT NULL,
  amount_cents BIGINT NOT NULL,
  memo VARCHAR(160) NOT NULL DEFAULT '',
  posted_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_journal_debit (debit_account_id),
  KEY idx_journal_credit (credit_account_id)
);

INSERT IGNORE INTO accounts (id, account_code, account_type, currency, balance_cents) VALUES
  (1, 'CASH-USD-001', 'asset', 'USD', 8500000),
  (2, 'REV-SAAS-001', 'revenue', 'USD', 4200000),
  (3, 'ESCROW-PAY-001', 'liability', 'USD', 1250000);

INSERT IGNORE INTO journal_entries (id, tx_ref, debit_account_id, credit_account_id, amount_cents, memo) VALUES
  (1001, 'TX-2026-9001', 1, 2, 14900, 'Settlement for ORD-2026-0001'),
  (1002, 'TX-2026-9002', 1, 3, 25900, 'Escrow hold for ORD-2026-0003');
SQL

log "Seeding Engine 4/6: Redis 8 TLS + least-privilege ACL ch_ro..."
compose exec -T demo-redis redis-cli --tls --cacert /demo-ca/ca.crt -p 6379 -a "${REDIS_ADMIN_PASS}" --no-auth-warning <<REDIS >/dev/null
ACL SETUSER ch_ro on >${REDIS_RO_PASS} -@all +multi +exec +discard +watch +unwatch +exists +getrange +hstrlen +hget +type +ttl +scan +lrange +hscan +sscan +zrange +slowlog|get %R~demo:*
SET demo:status "ready"
PERSIST demo:status
SET demo:order:note:101 "priority-enterprise-order"
PERSIST demo:order:note:101
SET demo:order:note:102 "pii-masked-delivery-note"
PERSIST demo:order:note:102
HSET demo:order:101 status "paid" region "us-east" customer_email "alice.chen@acme.test"
PERSIST demo:order:101
DEL demo:order:events
RPUSH demo:order:events "created:101" "paid:101" "packed:101"
PERSIST demo:order:events
SADD demo:order:tags "vip" "fast-ship" "verified"
PERSIST demo:order:tags
ZADD demo:order:scores 98.5 "order:101" 84.0 "order:102" 71.2 "order:103"
PERSIST demo:order:scores
HSET demo:session:alpha user "alice" workspace "db-studio" theme "light"
PERSIST demo:session:alpha
HSET demo:session:1001 user "alice" workspace "db-studio"
PERSIST demo:session:1001
HSET demo:order:102 status "shipped" region "eu-west" customer_email "bob.martinez@acme.test"
EXPIRE demo:order:102 2592000
SET demo:session:active "42"
EXPIRE demo:session:active 2592000
REDIS

log "Seeding Engine 5/6: MongoDB 8 TLS + indexed collections + mongo_ro..."
compose exec -T demo-mongo mongosh --quiet --tls --tlsCAFile /demo-ca/ca.crt \
  --host demo-mongo -u root -p "${MONGO_ROOT_PASS}" --authenticationDatabase admin <<MONGO >/dev/null
const dbRef = db.getSiblingDB("catalog_demo");
dbRef.products.createIndex({ sku: 1 }, { unique: true });
dbRef.products.createIndex({ category: 1, active: 1 });
dbRef.orders.createIndex({ status: 1, region: 1 });
dbRef.orders.createIndex({ orderNo: 1 }, { unique: true });

dbRef.products.updateOne(
  { sku: "SKU-CH-001" },
  { \$set: { sku: "SKU-CH-001", name: "Enterprise Control Plane License", category: "platform", priceCents: 14900, active: true } },
  { upsert: true }
);
dbRef.products.updateOne(
  { sku: "SKU-CH-002" },
  { \$set: { sku: "SKU-CH-002", name: "Managed Pull-Runner Pack", category: "database", priceCents: 8900, active: true } },
  { upsert: true }
);
dbRef.orders.updateOne(
  { orderNo: "ORD-2026-0001" },
  { \$set: { orderNo: "ORD-2026-0001", status: "paid", region: "us-east", customerEmail: "alice.chen@acme.test", totalCents: 14900 } },
  { upsert: true }
);
dbRef.orders.updateOne(
  { orderNo: "ORD-2026-0002" },
  { \$set: { orderNo: "ORD-2026-0002", status: "shipped", region: "eu-west", customerEmail: "bob.martinez@acme.test", totalCents: 8900 } },
  { upsert: true }
);

const demoRolePrivileges = [
  { resource: { db: "catalog_demo", collection: "products" }, actions: ["find", "listIndexes", "collStats"] },
  { resource: { db: "catalog_demo", collection: "orders" }, actions: ["find", "listIndexes", "collStats"] }
];
if (!dbRef.getRole("controlhub_demo_find_ro")) {
  dbRef.createRole({
    role: "controlhub_demo_find_ro",
    privileges: demoRolePrivileges,
    roles: []
  });
} else {
  dbRef.updateRole("controlhub_demo_find_ro", {
    privileges: demoRolePrivileges,
    roles: []
  });
}
if (!dbRef.getUser("mongo_ro")) {
  dbRef.createUser({
    user: "mongo_ro",
    pwd: "${MONGO_RO_PASS}",
    roles: [{ role: "controlhub_demo_find_ro", db: "catalog_demo" }]
  });
}
MONGO

log "Seeding Engine 6/6: ClickHouse 26 native TLS + budgeted ch_ro..."
compose exec -T demo-clickhouse clickhouse-client --secure \
  --config-file /etc/clickhouse-server/config.d/z_demo_tls.xml \
  --host demo-clickhouse --port 9440 --user ch_admin --password "${CH_ADMIN_PASS}" --multiquery <<CHSQL
CREATE DATABASE IF NOT EXISTS telemetry_demo;
CREATE TABLE IF NOT EXISTS telemetry_demo.http_events (
  event_date Date,
  event_time DateTime,
  service String,
  route String,
  status_code UInt32,
  latency_ms UInt32,
  caller_email String
) ENGINE = MergeTree()
PARTITION BY event_date
ORDER BY (event_date, service, event_time);

INSERT INTO telemetry_demo.http_events
SELECT
  today() - (number % 5),
  now() - (number * 300),
  ['shop-checkout-api', 'analytics-ingest-worker', 'ledger-settlement-api'][1 + (number % 3)],
  ['/api/v1/orders', '/api/v1/checkout', '/api/v1/ledger/post'][1 + (number % 3)],
  if(number % 11 = 0, 500, 200),
  25 + (number * 17) % 450,
  concat('caller', toString(number), '@telemetry.test')
FROM numbers(60)
WHERE (SELECT count() FROM telemetry_demo.http_events) = 0;
CHSQL

CH_TABLE_UUID="$(compose exec -T demo-clickhouse clickhouse-client --secure \
  --config-file /etc/clickhouse-server/config.d/z_demo_tls.xml \
  --host demo-clickhouse --port 9440 --user ch_admin --password "${CH_ADMIN_PASS}" \
  --query "SELECT toString(uuid) FROM system.tables WHERE database='telemetry_demo' AND name='http_events'" | tr -d '\r\n')"
if [ -z "${CH_TABLE_UUID}" ]; then
  echo "Error: failed to read UUID for telemetry_demo.http_events in ClickHouse." >&2
  exit 1
fi
log "ClickHouse http_events UUID: ${CH_TABLE_UUID}"
CH_PARTITION_KEY="$(compose exec -T demo-clickhouse clickhouse-client --secure \
  --config-file /etc/clickhouse-server/config.d/z_demo_tls.xml \
  --host demo-clickhouse --port 9440 --user ch_admin --password "${CH_ADMIN_PASS}" \
  --query "SELECT partition_key FROM system.tables WHERE database='telemetry_demo' AND name='http_events'" | tr -d '\r\n')"
if [ -z "${CH_PARTITION_KEY}" ]; then
  warn "Existing telemetry_demo.http_events volume uses an unpartitioned schema; preserving existing demo data."
  warn "To enable the 5-day ClickHouse partitions fixture, reset the disposable demo volume and re-run:"
  warn "  docker compose -f \"${COMPOSE_FILE}\" --env-file \"${ENV_FILE}\" down -v && \"${SCRIPT_DIR}/seed.sh\""
fi

# ------------------------------------------------------------------------------
# 5. Register 7 live DB targets, services, topology, Vault secrets, workbooks,
#    diagnostics, disclosure policies, dictionary notes, saved queries,
#    pending approvals, incidents, schedules & on-call via ControlHub API
# ------------------------------------------------------------------------------
api_expect "200" GET /environments
ENV_JSON="${API_RESP_BODY}"
STAGING_ENV_ID="$(printf '%s' "${ENV_JSON}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items")
if not isinstance(items, list):
    sys.exit("missing items list in /environments response")
match = next((e["id"] for e in items if e.get("slug") == "staging"), None)
if match is None:
    sys.exit("required non-production environment slug \"staging\" not found")
print(match)
')"
DEV_ENV_ID="$(printf '%s' "${ENV_JSON}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items")
if not isinstance(items, list):
    sys.exit("missing items list in /environments response")
match = next((e["id"] for e in items if e.get("slug") == "dev"), None)
if match is None:
    sys.exit("required non-production environment slug \"dev\" not found")
print(match)
')"

api_expect "200" GET /owners
OWNER_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items")
if not isinstance(items, list) or len(items) == 0:
    sys.exit("no CMDB owner exists in /owners response")
print(items[0]["id"])
')"

ensure_resource() {
  local name="$1" env_id="$2" payload="$3"
  local existing
  api_expect "200" GET "/resources?q=${name}&environmentId=${env_id}"
  existing="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); name=sys.argv[1]; print(next((str(i["id"]) for i in items if i.get("name")==name), ""))' "$name")"
  if [ -n "${existing}" ]; then
    echo "${existing}"
    return 0
  fi
  api_expect "200,201" POST /resources "$payload"
  printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])'
}

log "Registering 7 live database targets + 3 application services in CMDB..."
RES_MYSQL_SHOP="$(ensure_resource "shop-demo-mysql" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"mysql","name":"shop-demo-mysql","displayName":"Shop Demo MySQL","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","domain":"commerce","engine":"mysql"},"profile":{"engine":"mysql","version":"8.0","host":"demo-mysql","port":3306,"role":"primary"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
RES_MYSQL_STG="$(ensure_resource "shop-demo-mysql-staging" "${DEV_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"mysql","name":"shop-demo-mysql-staging","displayName":"Shop Demo MySQL Staging","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","domain":"commerce","drift":"schema-diff"},"profile":{"engine":"mysql","version":"8.0","host":"demo-mysql","port":3306,"role":"primary"}}))' "${DEV_ENV_ID}" "${OWNER_ID}")")"
RES_PG_ANALYTICS="$(ensure_resource "analytics-demo-pg16" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"postgresql","name":"analytics-demo-pg16","displayName":"Analytics Demo PG 16","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"warning","origin":"manual","labels":{"demo":"true","domain":"analytics","bloat":"48pct"},"profile":{"engine":"postgresql","version":"16","host":"demo-postgres","port":5432,"role":"primary"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
RES_TIDB_LEDGER="$(ensure_resource "ledger-demo-tidb85" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"tidb","name":"ledger-demo-tidb85","displayName":"Ledger Demo TiDB 8.5","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","domain":"finance","engine":"tidb"},"profile":{"engine":"tidb","version":"8.5.0","host":"demo-tidb","port":4000,"role":"primary"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
RES_REDIS_CACHE="$(ensure_resource "cache-demo-redis8" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"redis","name":"cache-demo-redis8","displayName":"Cache Demo Redis 8","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","domain":"commerce","engine":"redis"},"profile":{"engine":"redis","version":"8.10.3","host":"demo-redis","port":6379,"role":"primary"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
RES_MONGO_CATALOG="$(ensure_resource "catalog-demo-mongo8" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"mongodb","name":"catalog-demo-mongo8","displayName":"Catalog Demo MongoDB 8","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","domain":"catalog","engine":"mongodb"},"profile":{"engine":"mongodb","version":"8.0.38","host":"demo-mongo","port":27017,"role":"primary"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
RES_CH_TELEMETRY="$(ensure_resource "telemetry-demo-ch26" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"database_instance","resourceSubtype":"clickhouse","name":"telemetry-demo-ch26","displayName":"Telemetry Demo ClickHouse 26","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","domain":"observability","engine":"clickhouse"},"profile":{"engine":"clickhouse","version":"26.8.34.13","host":"demo-clickhouse","port":9440,"role":"primary"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"

SVC_SHOP="$(ensure_resource "shop-checkout-api" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"service","resourceSubtype":"api","name":"shop-checkout-api","displayName":"Shop Checkout API","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","tier":"critical"},"profile":{"systemName":"Shop Commerce","repositoryUrl":"https://github.com/example/shop-checkout-api","runtimeEnv":"staging"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
SVC_ANALYTICS="$(ensure_resource "analytics-ingest-worker" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"service","resourceSubtype":"worker","name":"analytics-ingest-worker","displayName":"Analytics Ingest Worker","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"warning","origin":"manual","labels":{"demo":"true","tier":"analytics"},"profile":{"systemName":"Analytics Pipeline","repositoryUrl":"https://github.com/example/analytics-ingest","runtimeEnv":"staging"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"
SVC_LEDGER="$(ensure_resource "ledger-settlement-api" "${STAGING_ENV_ID}" "$(python3 -c 'import json,sys; print(json.dumps({"resourceType":"service","resourceSubtype":"api","name":"ledger-settlement-api","displayName":"Ledger Settlement API","environmentId":int(sys.argv[1]),"ownerId":int(sys.argv[2]),"lifecycleStatus":"running","healthStatus":"healthy","origin":"manual","labels":{"demo":"true","tier":"finance"},"profile":{"systemName":"Ledger Core","repositoryUrl":"https://github.com/example/ledger-settlement","runtimeEnv":"staging"}}))' "${STAGING_ENV_ID}" "${OWNER_ID}")")"

# Wire dependency topology edges
for pair in \
  "${SVC_SHOP}:${RES_MYSQL_SHOP}" \
  "${SVC_SHOP}:${RES_REDIS_CACHE}" \
  "${SVC_SHOP}:${RES_MONGO_CATALOG}" \
  "${SVC_ANALYTICS}:${RES_PG_ANALYTICS}" \
  "${SVC_ANALYTICS}:${RES_CH_TELEMETRY}" \
  "${SVC_LEDGER}:${RES_TIDB_LEDGER}" \
  "${SVC_SHOP}:${SVC_LEDGER}"; do
  from_id="${pair%%:*}"
  to_id="${pair##*:}"
  api_expect "200,201,409" POST "/resources/${from_id}/relations" "{\"toResourceId\":${to_id},\"relationType\":\"depends_on\"}"
done

log "Seeding initial fresh health observations for all 10 demo CIs..."
NOW_UTC_ISO="$(python3 -c 'import datetime; print(datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))')"
for cid in \
  "${RES_MYSQL_SHOP}" "${RES_MYSQL_STG}" "${RES_TIDB_LEDGER}" \
  "${RES_REDIS_CACHE}" "${RES_MONGO_CATALOG}" "${RES_CH_TELEMETRY}" \
  "${SVC_SHOP}" "${SVC_LEDGER}"; do
  api_expect "200,204" POST "/resources/${cid}/health-observations" "{\"status\":\"healthy\",\"observer\":\"demo-seed\",\"observedAt\":\"${NOW_UTC_ISO}\"}"
done
for cid in "${RES_PG_ANALYTICS}" "${SVC_ANALYTICS}"; do
  api_expect "200,204" POST "/resources/${cid}/health-observations" "{\"status\":\"warning\",\"observer\":\"demo-seed\",\"observedAt\":\"${NOW_UTC_ISO}\"}"
done

log "Registering Status Page components for the 3 demo services..."
api_expect "200,201,409" POST /admin/status-page/components "{\"resourceId\":${SVC_SHOP},\"displayName\":\"Shop Checkout API\",\"componentGroup\":\"Commerce\",\"description\":\"Customer checkout and order processing API\",\"displayOrder\":1,\"isPublished\":true}"
api_expect "200,201,409" POST /admin/status-page/components "{\"resourceId\":${SVC_ANALYTICS},\"displayName\":\"Analytics Ingest Worker\",\"componentGroup\":\"Data & Analytics\",\"description\":\"Order telemetry and PostgreSQL analytics ingestion pipeline\",\"displayOrder\":2,\"isPublished\":true}"
api_expect "200,201,409" POST /admin/status-page/components "{\"resourceId\":${SVC_LEDGER},\"displayName\":\"Ledger Settlement API\",\"componentGroup\":\"Finance\",\"description\":\"Double-entry settlement ledger backed by TiDB\",\"displayOrder\":3,\"isPublished\":true}"

log "Sealing encrypted Managed Vault credentials and binding SQL + Workbook engines..."
put_vault_secret() {
  local ref="$1" dsn="$2"
  api_expect "200,201" PUT "/admin/query-credential-secrets/${ref}" \
    "$(python3 -c 'import json,sys; print(json.dumps({"dsn":sys.argv[1]}))' "$dsn")"
}

put_vault_secret "DEMO_MYSQL_SHOP_RO" "ch_ro:${MYSQL_RO_PASS}@tcp(demo-mysql:3306)/shop_demo?parseTime=true&charset=utf8mb4"
put_vault_secret "DEMO_MYSQL_STAGING_RO" "ch_ro:${MYSQL_RO_PASS}@tcp(demo-mysql:3306)/shop_demo_staging?parseTime=true&charset=utf8mb4"
put_vault_secret "DEMO_PG_ANALYTICS_RO" "postgres://ch_ro:${PG_RO_PASS}@demo-postgres:5432/analytics_demo?sslmode=disable"
put_vault_secret "DEMO_TIDB_LEDGER_RO" "ch_ro:${TIDB_RO_PASS}@tcp(demo-tidb:4000)/ledger_demo?parseTime=true&charset=utf8mb4"
put_vault_secret "DEMO_REDIS_RO" "rediss://ch_ro:${REDIS_RO_PASS}@demo-redis:6379/0"
put_vault_secret "DEMO_MONGO_RO" "mongodb://mongo_ro:${MONGO_RO_PASS}@demo-mongo:27017/catalog_demo?authSource=catalog_demo"
put_vault_secret "DEMO_CLICKHOUSE_RO" "clickhouses://ch_ro:${CH_RO_PASS}@demo-clickhouse:9440/telemetry_demo"

# Bind SQL query targets (MySQL, PostgreSQL, TiDB). Redis, MongoDB, and ClickHouse
# resolve their credentialRef directly via DB-managed /admin/workbook-engines/{id}.
api_expect "200,201" PUT "/query-targets/${RES_MYSQL_SHOP}/credential" '{"credentialRef":"DEMO_MYSQL_SHOP_RO","enabled":true,"environmentPolicy":"non_prod_only"}'
api_expect "200,201" PUT "/query-targets/${RES_MYSQL_STG}/credential" '{"credentialRef":"DEMO_MYSQL_STAGING_RO","enabled":true,"environmentPolicy":"non_prod_only"}'
api_expect "200,201" PUT "/query-targets/${RES_PG_ANALYTICS}/credential?database=analytics_demo" '{"credentialRef":"DEMO_PG_ANALYTICS_RO","enabled":true,"environmentPolicy":"non_prod_only","defaultSchema":"public"}'
api_expect "200,201" PUT "/query-targets/${RES_TIDB_LEDGER}/credential" '{"credentialRef":"DEMO_TIDB_LEDGER_RO","enabled":true,"environmentPolicy":"non_prod_only"}'

# DB-managed Workbook Engine configurations (Redis 8, MongoDB 8, ClickHouse 26)
REDIS_WB_PAYLOAD="$(python3 - "${TLS_DIR}/ca.crt" "${ADMIN_USER_ID}" "${DEV_USER_ID}" <<'PY'
import json, sys
ca_pem = open(sys.argv[1]).read()
users = sorted({int(sys.argv[2]), int(sys.argv[3])})
print(json.dumps({
  "engine": "redis",
  "credentialRef": "DEMO_REDIS_RO",
  "environmentPolicy": "non_prod_only",
  "enabled": True,
  "config": {
    "address": "demo-redis:6379",
    "user": "ch_ro",
    "serverName": "demo-redis",
    "caPem": ca_pem,
    "users": users,
    "keys": {
      "demo:status": "raw_copy_allowed",
      "demo:order:note:101": "raw_copy_allowed",
      "demo:order:note:102": "masked_no_copy",
      "demo:session:active": "raw_copy_allowed"
    },
    "hashFields": {
      "demo:order:101": {
        "status": "raw_copy_allowed",
        "region": "raw_copy_allowed",
        "customer_email": "masked_no_copy"
      },
      "demo:order:102": {
        "status": "raw_copy_allowed",
        "region": "raw_copy_allowed",
        "customer_email": "masked_no_copy"
      },
      "demo:session:alpha": {
        "user": "raw_copy_allowed",
        "workspace": "raw_copy_allowed",
        "theme": "raw_copy_allowed"
      },
      "demo:session:1001": {
        "user": "raw_copy_allowed",
        "workspace": "raw_copy_allowed"
      }
    },
    "searchPrefixes": ["demo:"],
    "metadataKeys": ["demo:status", "demo:order:101", "demo:order:102", "demo:order:note:101", "demo:order:note:102", "demo:order:events", "demo:order:tags", "demo:order:scores", "demo:session:alpha", "demo:session:1001", "demo:session:active"],
    "hashKeys": {"demo:session:alpha": "raw_copy_allowed", "demo:session:1001": "raw_copy_allowed"},
    "listKeys": {"demo:order:events": "raw_copy_allowed"},
    "setKeys": {"demo:order:tags": "raw_copy_allowed"},
    "zsetKeys": {"demo:order:scores": "raw_copy_allowed"},
    "allowSlowlog": True
  }
}))
PY
)"
api_expect "200,201" PUT "/admin/workbook-engines/${RES_REDIS_CACHE}" "${REDIS_WB_PAYLOAD}"

MONGO_WB_PAYLOAD="$(python3 - "${TLS_DIR}/ca.crt" "${ADMIN_USER_ID}" "${DEV_USER_ID}" <<'PY'
import json, sys
ca_pem = open(sys.argv[1]).read()
users = sorted({int(sys.argv[2]), int(sys.argv[3])})
print(json.dumps({
  "engine": "mongodb",
  "credentialRef": "DEMO_MONGO_RO",
  "environmentPolicy": "non_prod_only",
  "enabled": True,
  "config": {
    "address": "demo-mongo:27017",
    "database": "catalog_demo",
    "user": "mongo_ro",
    "serverName": "demo-mongo",
    "caPem": ca_pem,
    "users": users,
    "allowAggregate": True,
    "maxTimeMS": 500,
    "collections": {
      "products": {
        "sku": "raw_copy_allowed",
        "name": "raw_copy_allowed",
        "category": "raw_copy_allowed",
        "priceCents": "raw_copy_allowed",
        "active": "raw_copy_allowed"
      },
      "orders": {
        "orderNo": "raw_copy_allowed",
        "status": "raw_copy_allowed",
        "region": "raw_copy_allowed",
        "customerEmail": "masked_no_copy",
        "totalCents": "raw_copy_allowed"
      }
    }
  }
}))
PY
)"
api_expect "200,201" PUT "/admin/workbook-engines/${RES_MONGO_CATALOG}" "${MONGO_WB_PAYLOAD}"

CH_WB_PAYLOAD="$(python3 - "${TLS_DIR}/ca.crt" "${ADMIN_USER_ID}" "${DEV_USER_ID}" "${CH_TABLE_UUID}" <<'PY'
import json, sys
ca_pem = open(sys.argv[1]).read()
users = sorted({int(sys.argv[2]), int(sys.argv[3])})
tbl_uuid = sys.argv[4]
print(json.dumps({
  "engine": "clickhouse",
  "credentialRef": "DEMO_CLICKHOUSE_RO",
  "environmentPolicy": "non_prod_only",
  "enabled": True,
  "config": {
    "address": "demo-clickhouse:9440",
    "database": "telemetry_demo",
    "user": "ch_ro",
    "remoteTLS": True,
    "serverName": "demo-clickhouse",
    "caPem": ca_pem,
    "users": users,
    "tables": {
      "http_events": {
        "uuid": tbl_uuid,
        "columns": ["event_date", "event_time", "service", "route", "status_code", "latency_ms", "caller_email"],
        "dailyCountColumns": ["event_date"],
        "worksheet": True
      }
    }
  }
}))
PY
)"
api_expect "200,201" PUT "/admin/workbook-engines/${RES_CH_TELEMETRY}" "${CH_WB_PAYLOAD}"

log "Configuring column-level Disclosure Policies (leaving id_card_no & ext_contact_1 unconfigured for PII Auto-Discovery)..."
add_policy() {
  api_expect "200,201,409" POST /query-disclosure-policies "$1"
}
for col in id customer_code full_name tier created_at; do
  add_policy "{\"targetResourceId\":${RES_MYSQL_SHOP},\"databaseName\":\"shop_demo\",\"objectName\":\"customers\",\"columnName\":\"${col}\",\"mode\":\"raw_copy_allowed\"}"
done
add_policy "{\"targetResourceId\":${RES_MYSQL_SHOP},\"databaseName\":\"shop_demo\",\"objectName\":\"customers\",\"columnName\":\"email\",\"mode\":\"masked_no_copy\"}"
add_policy "{\"targetResourceId\":${RES_MYSQL_SHOP},\"databaseName\":\"shop_demo\",\"objectName\":\"customers\",\"columnName\":\"phone\",\"mode\":\"masked_no_copy\"}"
for col in id order_no customer_id status total_cents discount_cents currency created_at; do
  add_policy "{\"targetResourceId\":${RES_MYSQL_SHOP},\"databaseName\":\"shop_demo\",\"objectName\":\"orders\",\"columnName\":\"${col}\",\"mode\":\"raw_copy_allowed\"}"
done
for col in id order_no region status amount_cents promo_code created_at; do
  add_policy "{\"targetResourceId\":${RES_PG_ANALYTICS},\"databaseName\":\"analytics_demo\",\"schemaName\":\"public\",\"objectName\":\"orders\",\"columnName\":\"${col}\",\"mode\":\"raw_copy_allowed\"}"
done
add_policy "{\"targetResourceId\":${RES_PG_ANALYTICS},\"databaseName\":\"analytics_demo\",\"schemaName\":\"public\",\"objectName\":\"orders\",\"columnName\":\"customer_email\",\"mode\":\"masked_no_copy\"}"
for col in id account_code account_type currency balance_cents updated_at; do
  add_policy "{\"targetResourceId\":${RES_TIDB_LEDGER},\"databaseName\":\"ledger_demo\",\"objectName\":\"accounts\",\"columnName\":\"${col}\",\"mode\":\"raw_copy_allowed\"}"
done
for col in id tx_ref debit_account_id credit_account_id amount_cents memo posted_at; do
  add_policy "{\"targetResourceId\":${RES_TIDB_LEDGER},\"databaseName\":\"ledger_demo\",\"objectName\":\"journal_entries\",\"columnName\":\"${col}\",\"mode\":\"raw_copy_allowed\"}"
done
for col in event_date event_time service route status_code latency_ms; do
  add_policy "{\"targetResourceId\":${RES_CH_TELEMETRY},\"databaseName\":\"telemetry_demo\",\"objectName\":\"http_events\",\"columnName\":\"${col}\",\"mode\":\"raw_copy_allowed\"}"
done
add_policy "{\"targetResourceId\":${RES_CH_TELEMETRY},\"databaseName\":\"telemetry_demo\",\"objectName\":\"http_events\",\"columnName\":\"caller_email\",\"mode\":\"masked_no_copy\"}"

log "Binding live DB Diagnostics targets (MySQL 8.0 + PostgreSQL 16)..."
ensure_diag_cred() {
  local name="$1" engine="$2" dsn="$3"
  local payload
  payload="$(python3 -c 'import json,sys; print(json.dumps({"name":sys.argv[1],"engine":sys.argv[2],"credentialKind":"diagnostic_ro","dsn":sys.argv[3]}))' "$name" "$engine" "$dsn")"
  api_expect "200,201,409" POST /admin/db-diagnostic-credentials "$payload"
  if [ "${API_RESP_STATUS}" = "200" ] || [ "${API_RESP_STATUS}" = "201" ]; then
    printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])'
    return 0
  fi
  api_expect "200" GET /admin/db-diagnostic-credentials
  printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; name=sys.argv[1]; items=json.load(sys.stdin).get("items",[]); match=next((str(c["id"]) for c in items if c.get("name")==name), ""); print(match)' "$name"
}

MYSQL_DIAG_CRED_ID="$(ensure_diag_cred "demo-mysql-diag-ro" "mysql" "ch_diag_ro:${MYSQL_DIAG_PASS}@tcp(demo-mysql:3306)/performance_schema?parseTime=true&charset=utf8mb4")"
if [ -z "${MYSQL_DIAG_CRED_ID}" ]; then
  echo "Error: failed to resolve MySQL diagnostic credential ID." >&2
  exit 1
fi
api_expect "200,201,409" POST /admin/db-diagnostic-targets "{\"resourceId\":${RES_MYSQL_SHOP},\"engine\":\"mysql\",\"diagCredentialId\":${MYSQL_DIAG_CRED_ID},\"enabled\":true}"

PG_DIAG_CRED_ID="$(ensure_diag_cred "demo-pg-diag-ro" "postgresql" "postgres://ch_diag_ro:${PG_DIAG_PASS}@demo-postgres:5432/analytics_demo?sslmode=disable")"
if [ -z "${PG_DIAG_CRED_ID}" ]; then
  echo "Error: failed to resolve PostgreSQL diagnostic credential ID." >&2
  exit 1
fi
api_expect "200,201,409" POST /admin/db-diagnostic-targets "{\"resourceId\":${RES_PG_ANALYTICS},\"engine\":\"postgresql\",\"diagCredentialId\":${PG_DIAG_CRED_ID},\"enabled\":true}"

log "Verifying live MySQL & PostgreSQL Diagnostics Overviews and PG Maintenance Advisor..."
api_expect "200" GET "/databases/${RES_MYSQL_SHOP}/diagnostics/overview"
api_expect "200" GET "/databases/${RES_PG_ANALYTICS}/diagnostics/overview"
api_expect "200" GET "/databases/${RES_PG_ANALYTICS}/pg-maintenance-advisor"
PG_ADVISOR_JSON="${API_RESP_BODY}"
PG_BLOAT_PCT="$(printf '%s' "${PG_ADVISOR_JSON}" | python3 -c '
import json, sys
tables = json.load(sys.stdin).get("tables", [])
row = next((t for t in tables if t.get("schemaName") == "public" and t.get("tableName") == "orders"), None)
if not row:
    sys.exit("public.orders missing from live PG Maintenance Advisor response")
ratio = float(row.get("deadTupleRatioPct", 0))
print(f"{ratio:.1f}")
')"
PG_REPACK_ELIGIBLE="$(printf '%s' "${PG_ADVISOR_JSON}" | python3 -c '
import json, sys
tables = json.load(sys.stdin).get("tables", [])
row = next((t for t in tables if t.get("schemaName") == "public" and t.get("tableName") == "orders"), {})
print("true" if row.get("repackEligible") else "false")
')"
log "Live PG Advisor verified for public.orders: deadTupleRatioPct=${PG_BLOAT_PCT}%, repackEligible=${PG_REPACK_ELIGIBLE}."

log "Seeding Data Dictionary notes, Saved Queries, Pending Approvals, Incident, Schedules & On-Call..."
api_expect "200,201" PUT /schema-catalog/notes "{\"resourceId\":${RES_MYSQL_SHOP},\"database\":\"shop_demo\",\"table\":\"customers\",\"column\":\"ext_contact_1\",\"businessNote\":\"用户手机号备用字段 (Backup customer mobile phone — PII)\",\"tags\":[\"PII\",\"legacy\"]}"
api_expect "200,201" PUT /schema-catalog/notes "{\"resourceId\":${RES_PG_ANALYTICS},\"database\":\"analytics_demo\",\"schema\":\"public\",\"table\":\"orders\",\"businessNote\":\"Analytics order ledger with autovacuum paused to demonstrate PG bloat & pg_repack advisor\",\"tags\":[\"analytics\",\"bloat-demo\"]}"

ensure_saved_statement() {
  local target_id="$1" name="$2" payload="$3" database="${4:-}"
  local path="/query-targets/${target_id}/saved-statements"
  if [ -n "${database}" ]; then
    path="${path}?database=${database}"
  fi
  api_expect "200" GET "${path}"
  local exists
  exists="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; name=sys.argv[1]; items=json.load(sys.stdin).get("items",[]); print("1" if any(s.get("name")==name for s in items) else "")' "$name")"
  if [ -n "${exists}" ]; then
    return 0
  fi
  api_expect "200,201" POST "/query-targets/${target_id}/saved-statements" "$payload"
}

ensure_saved_statement "${RES_MYSQL_SHOP}" "Recent Paid Orders" '{"name":"Recent Paid Orders","statement":"SELECT o.order_no, c.customer_code, c.email, o.status, o.total_cents FROM orders o JOIN customers c ON c.id = o.customer_id ORDER BY o.id DESC LIMIT 20","scope":"shared_template"}'
ensure_saved_statement "${RES_PG_ANALYTICS}" "Orders by Region and Status" '{"name":"Orders by Region and Status","statement":"SELECT region, status, COUNT(*) AS order_count, SUM(amount_cents) AS gross_cents FROM public.orders GROUP BY region, status ORDER BY order_count DESC","scope":"shared_template","database":"analytics_demo","schema":"public"}' "analytics_demo"
ensure_saved_statement "${RES_TIDB_LEDGER}" "Ledger Account Balances" '{"name":"Ledger Account Balances","statement":"SELECT account_code, account_type, currency, balance_cents FROM accounts ORDER BY id","scope":"shared_template"}'

# Pending temporary disclosure reveal request submitted by dev@company.local
api_expect "200,201,409" POST /query-access-requests "{\"kind\":\"disclosure_reveal\",\"targetResourceId\":${RES_MYSQL_SHOP},\"databaseName\":\"shop_demo\",\"objectName\":\"customers\",\"columnName\":\"email\",\"reason\":\"Investigating customer billing notification mismatch in staging\",\"requestedDurationMinutes\":60}" "${DEV_TOKEN}"

log "Registering least-privilege staging SQL Execution Credential (ch_exec on shop_demo_staging)..."
ensure_exec_cred() {
  local name="$1" resource_id="$2" dsn="$3"
  local payload
  payload="$(python3 -c 'import json,sys; print(json.dumps({
    "name": sys.argv[1],
    "resourceId": int(sys.argv[2]),
    "engine": "mysql",
    "allowedDatabases": ["shop_demo_staging"],
    "allowedModes": ["dml_single_tx", "dml_batched", "mysql_instant", "mysql_inplace"],
    "dsn": sys.argv[3],
    "enabled": True
  }))' "$name" "$resource_id" "$dsn")"
  api_expect "200,201,409" POST /admin/db-execution-credentials "$payload"
  if [ "${API_RESP_STATUS}" = "200" ] || [ "${API_RESP_STATUS}" = "201" ]; then
    printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])'
    return 0
  fi
  api_expect "200" GET /admin/db-execution-credentials
  printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; name=sys.argv[1]; items=json.load(sys.stdin).get("items",[]); print(next((str(c["id"]) for c in items if c.get("name")==name), ""))' "$name"
}

MYSQL_EXEC_CRED_ID="$(ensure_exec_cred "demo-mysql-staging-exec" "${RES_MYSQL_STG}" "ch_exec:${MYSQL_EXEC_PASS}@tcp(demo-mysql:3306)/shop_demo_staging?parseTime=true&charset=utf8mb4")"
if [ -z "${MYSQL_EXEC_CRED_ID}" ]; then
  echo "Error: failed to resolve staging MySQL execution credential ID." >&2
  exit 1
fi

# Pending managed_sql DDL change request submitted by dev@company.local with live precheck + compiled mysql_instant plan (idempotent by title)
CHANGE_TITLE="Add orders.discount_cents to Shop Demo Staging"
api_expect "200" GET "/changes?q=discount_cents" "" "${DEV_TOKEN}"
EXISTING_CHANGE="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; title=sys.argv[1]; items=json.load(sys.stdin).get("items",[]); print(next((str(c["id"]) for c in items if c.get("title")==title), ""))' "${CHANGE_TITLE}")"
if [ -z "${EXISTING_CHANGE}" ]; then
  CHANGE_CREATE_PAYLOAD="$(python3 -c 'import json,sys; print(json.dumps({
    "title": sys.argv[1],
    "description": "Reconcile staging schema drift discovered via ControlHub Schema Diff",
    "changeType": "database_ddl",
    "executionKind": "managed_sql",
    "riskLevel": "medium",
    "resourceId": int(sys.argv[2]),
    "scopeEnvironmentId": int(sys.argv[3]),
    "scopeOwnerId": int(sys.argv[4]),
    "rollbackPlan": "ALTER TABLE shop_demo_staging.orders DROP COLUMN discount_cents;",
    "sqlPrecheck": {
      "engine": "mysql",
      "sql": "ALTER TABLE orders ADD COLUMN discount_cents BIGINT NOT NULL DEFAULT 0 COMMENT '\''Applied promotional discount in cents'\''",
      "targetResourceId": int(sys.argv[2]),
      "database": "shop_demo_staging"
    }
  }))' "${CHANGE_TITLE}" "${RES_MYSQL_STG}" "${DEV_ENV_ID}" "${OWNER_ID}")"
  api_expect "200,201" POST /changes "${CHANGE_CREATE_PAYLOAD}" "${DEV_TOKEN}"
  CHANGE_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
  PRECHECK_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("latestSqlPrecheck") or {}).get("id", ""))')"
  if [ -z "${PRECHECK_ID}" ]; then
    echo "Error: expected inline sqlPrecheck ID on created managed_sql DDL change." >&2
    exit 1
  fi
  api_expect "200,201" POST "/changes/${CHANGE_ID}/execution-plans" "{\"precheckId\":${PRECHECK_ID},\"execCredentialId\":${MYSQL_EXEC_CRED_ID},\"databaseName\":\"shop_demo_staging\",\"executionMode\":\"mysql_instant\"}" "${DEV_TOKEN}"
  api_expect "200,201" POST "/changes/${CHANGE_ID}/submit" '{}' "${DEV_TOKEN}"
fi
DEMO_DDL_CHANGE_ID="${CHANGE_ID:-${EXISTING_CHANGE}}"

# Pending governed Data Export ticket submitted by dev@company.local (demonstrates maskedColumns + SQL preview)
api_expect "200" GET "/data-exports?status=pending_approval" "" "${DEV_TOKEN}"
EXISTING_EXPORT="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(e["id"]) for e in items if e.get("databaseName")=="shop_demo"), ""))')"
if [ -z "${EXISTING_EXPORT}" ]; then
  EXPORT_PAYLOAD="$(python3 -c 'import json,sys; print(json.dumps({
    "targetResourceId": int(sys.argv[1]),
    "databaseName": "shop_demo",
    "statement": "SELECT id, customer_code, email, tier FROM customers ORDER BY id DESC LIMIT 50",
    "format": "csv",
    "reason": "Monthly staging customer audit reconciliation export (PII email masked)"
  }))' "${RES_MYSQL_SHOP}")"
  api_expect "200,201" POST /data-exports "${EXPORT_PAYLOAD}" "${DEV_TOKEN}"
  printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
masked = [str(c).lower() for c in (d.get("maskedColumns") or [])]
if "email" not in masked:
    sys.exit(f"expected email in data export maskedColumns, got {masked}")
'
else
  printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
exp = next((e for e in items if e.get("databaseName") == "shop_demo"), None)
masked = [str(c).lower() for c in ((exp or {}).get("maskedColumns") or [])]
if "email" not in masked:
    sys.exit(f"expected email in existing data export maskedColumns, got {masked}")
'
fi

# Published SOP Runbook for PostgreSQL Table Bloat Triage (matches database_instance incidents)
api_expect "200" GET "/runbooks?q=pg-bloat-triage-sop"
EXISTING_RUNBOOK_INFO="$(printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
rb = next((r for r in items if r.get("slug") == "pg-bloat-triage-sop"), None)
if rb:
    print("{}:{}".format(rb["id"], rb.get("status", "")))
')"
RUNBOOK_ID="${EXISTING_RUNBOOK_INFO%%:*}"
RUNBOOK_STATUS="${EXISTING_RUNBOOK_INFO#*:}"
if [ -z "${RUNBOOK_ID}" ]; then
  RUNBOOK_PAYLOAD="$(python3 -c 'import json; print(json.dumps({
    "slug": "pg-bloat-triage-sop",
    "name": "PostgreSQL Table Bloat Triage SOP",
    "description": "Diagnose high dead-tuple bloat on PostgreSQL tables and plan controlled online pg_repack.",
    "isGlobal": True,
    "actionKind": "sop_only",
    "resourceType": "database_instance",
    "sopMarkdown": "## PostgreSQL Table Bloat Triage\n\n1. Open **PG Maintenance Advisor** for the affected database instance and confirm `deadTupleRatioPct` and `repackEligible`.\n2. Verify whether autovacuum was disabled (`reloptions`) or blocked by long-running transactions / replication slots.\n3. Check free disk headroom (>= 2x target table size) before drafting a governed `pg_repack` managed SQL change.\n4. Submit the `pg_repack` change for peer approval and monitor cutover telemetry."
  }))')"
  api_expect "200,201" POST /runbooks "${RUNBOOK_PAYLOAD}"
  RUNBOOK_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
rb = d.get("runbook") or {}
rid = rb.get("id")
if not rid:
    sys.exit(f"expected nested runbook.id in POST /runbooks response: {d}")
print(rid)
')"
  RUNBOOK_STATUS="draft"
fi
if [ "${RUNBOOK_STATUS}" != "published" ]; then
  api_expect "200,201" POST "/runbooks/${RUNBOOK_ID}/publish" '{}'
  printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
rb = d.get("runbook") or d
if rb.get("status") != "published":
    sys.exit("expected runbook status=published after publish, got {}".format(rb.get("status")))
'
fi

# Demo incident for PostgreSQL bloat alert (measured dynamically from live PG Advisor)
INCIDENT_TITLE="Analytics Demo PG 16 orders table dead-tuple ratio at ${PG_BLOAT_PCT}%"
api_expect "200" GET "/incidents?resourceId=${RES_PG_ANALYTICS}"
EXISTING_INCIDENT="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(i["id"]) for i in items if "Analytics Demo PG 16 orders table dead-tuple ratio" in i.get("title","")), ""))')"
if [ -z "${EXISTING_INCIDENT}" ]; then
  INCIDENT_PAYLOAD="$(python3 -c 'import json,sys; print(json.dumps({"title":sys.argv[1],"summary":sys.argv[2],"severity":"p2","resourceId":int(sys.argv[3]),"environmentId":int(sys.argv[4])}))' \
    "${INCIDENT_TITLE}" \
    "Autovacuum paused on public.orders (live dead-tuple ratio ${PG_BLOAT_PCT}%, repackEligible=${PG_REPACK_ELIGIBLE}); review PG Maintenance Advisor and schedule controlled pg_repack." \
    "${RES_PG_ANALYTICS}" \
    "${STAGING_ENV_ID}")"
  api_expect "200,201" POST /incidents "${INCIDENT_PAYLOAD}"
  PG_INCIDENT_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
else
  PG_INCIDENT_ID="${EXISTING_INCIDENT}"
fi

# Capture live forensics snapshot on the PostgreSQL bloat incident (idempotent via 90s cooldown)
api_expect "200,201" POST "/incidents/${PG_INCIDENT_ID}/forensics/capture" '{}'

# Demo incident for MySQL write storm & lock contention + rich v1.21.0 Forensics & Table Workload seed
MYSQL_INCIDENT_TITLE="Shop Demo MySQL orders write storm & lock contention"
api_expect "200" GET "/incidents?resourceId=${RES_MYSQL_SHOP}"
EXISTING_MYSQL_INCIDENT="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(i["id"]) for i in items if i.get("title")==sys.argv[1]), ""))' "${MYSQL_INCIDENT_TITLE}")"
if [ -z "${EXISTING_MYSQL_INCIDENT}" ]; then
  MYSQL_INCIDENT_PAYLOAD="$(python3 -c 'import json,sys; print(json.dumps({"title":sys.argv[1],"summary":sys.argv[2],"severity":"p1","resourceId":int(sys.argv[3]),"environmentId":int(sys.argv[4])}))' \
    "${MYSQL_INCIDENT_TITLE}" \
    "Sudden UPDATE ... JOIN write surge on shop_demo.orders with InnoDB row lock wait chain and replication lag spike; open the Forensics Black Box & Table Workload Attribution tabs to inspect deterministic RCA." \
    "${RES_MYSQL_SHOP}" \
    "${STAGING_ENV_ID}")"
  api_expect "200,201" POST /incidents "${MYSQL_INCIDENT_PAYLOAD}"
  MYSQL_INCIDENT_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
else
  MYSQL_INCIDENT_ID="${EXISTING_MYSQL_INCIDENT}"
fi

log "Seeding v1.21.0 Table Workload time-series (MySQL + PostgreSQL) & MySQL Forensics Black Box..."
# Generate a small live DML burst on demo-mysql so live performance_schema counters are non-zero too.
compose exec -T demo-mysql mysql --default-character-set=utf8mb4 -uroot "-p${MYSQL_ROOT_PASS}" shop_demo <<'SQL' >/dev/null
UPDATE orders o JOIN customers c ON o.customer_id = c.id
   SET o.discount_cents = o.discount_cents
 WHERE c.tier IN ('enterprise', 'pro');
SQL

# Seed realistic multi-point historical db_table_workload_snapshots + rich forensics black box into controlhub-mysql (idempotent).
META_MYSQL_PASS="$(grep -E '^DEMO_META_MYSQL_PASSWORD=' "${ENV_FILE}" | head -n1 | cut -d= -f2- || true)"
META_MYSQL_PASS="${META_MYSQL_PASS:-demo_meta_mysql_pass_only}"
MYSQL_WL_PREEXISTING="$(compose exec -T controlhub-mysql mysql --default-character-set=utf8mb4 -N -B -ucontrolhub "-p${META_MYSQL_PASS}" controlhub -e "
  SELECT COUNT(*) FROM db_table_workload_snapshots s
  WHERE s.resource_id = ${RES_MYSQL_SHOP}
    AND s.target_generation = COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_MYSQL_SHOP} LIMIT 1), 1)
  LIMIT 1;
" 2>/dev/null | tr -d '[:space:]' || echo "0")"
PG_WL_PREEXISTING="$(compose exec -T controlhub-mysql mysql --default-character-set=utf8mb4 -N -B -ucontrolhub "-p${META_MYSQL_PASS}" controlhub -e "
  SELECT COUNT(*) FROM db_table_workload_snapshots s
  WHERE s.resource_id = ${RES_PG_ANALYTICS}
    AND s.target_generation = COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_PG_ANALYTICS} LIMIT 1), 1)
  LIMIT 1;
" 2>/dev/null | tr -d '[:space:]' || echo "0")"
WORKLOAD_SEEDED_THIS_RUN=0
if [ "${MYSQL_WL_PREEXISTING:-0}" = "0" ]; then
  WORKLOAD_SEEDED_THIS_RUN=1
fi
PG_WORKLOAD_SEEDED_THIS_RUN=0
if [ "${PG_WL_PREEXISTING:-0}" = "0" ]; then
  PG_WORKLOAD_SEEDED_THIS_RUN=1
fi
compose exec -T controlhub-mysql mysql --default-character-set=utf8mb4 -ucontrolhub "-p${META_MYSQL_PASS}" controlhub <<SQL
SET @mysql_gen := COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_MYSQL_SHOP} LIMIT 1), 1);
SET @pg_gen := COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_PG_ANALYTICS} LIMIT 1), 1);

-- 1. MySQL shop_demo.orders & shop_demo.customers multi-point write-surge time-series (idempotent)
INSERT INTO db_table_workload_snapshots (
  resource_id, target_generation, engine, captured_at, interval_sec,
  database_name, table_name, attribution_source,
  cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
  cum_stmt_count, cum_latency_ms, cum_rows_examined,
  delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
  delta_stmt_count, delta_latency_ms, delta_rows_examined,
  op_breakdown_json, top_digests_json, dominant_op, counter_reset_detected
)
SELECT * FROM (
  SELECT
    ${RES_MYSQL_SHOP} AS resource_id, @mysql_gen AS target_generation, 'mysql' AS engine,
    UTC_TIMESTAMP(6) - INTERVAL 80 MINUTE AS captured_at, CAST(900 AS UNSIGNED) AS interval_sec,
    'shop_demo' AS database_name, 'orders' AS table_name, 'hybrid' AS attribution_source,
    1000 AS cum_insert_rows, 4200 AS cum_update_rows, 100 AS cum_delete_rows, 5000 AS cum_select_rows,
    1800 AS cum_stmt_count, 1180.00 AS cum_latency_ms, 19500 AS cum_rows_examined,
    CAST(200 AS UNSIGNED) AS delta_insert_rows, CAST(3600 AS UNSIGNED) AS delta_update_rows,
    CAST(20 AS UNSIGNED) AS delta_delete_rows, CAST(1500 AS UNSIGNED) AS delta_select_rows,
    CAST(620 AS UNSIGNED) AS delta_stmt_count, CAST(340.00 AS DECIMAL(18,2)) AS delta_latency_ms,
    CAST(5400 AS UNSIGNED) AS delta_rows_examined,
    JSON_OBJECT(
      'cum', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 500, 'rowsAffected', 1000, 'latencyMs', 240.0, 'rowsExamined', 1000),
        'update', JSON_OBJECT('stmtCount', 1000, 'rowsAffected', 4200, 'latencyMs', 820.0, 'rowsExamined', 14800),
        'delete', JSON_OBJECT('stmtCount', 50, 'rowsAffected', 100, 'latencyMs', 30.0, 'rowsExamined', 400),
        'select', JSON_OBJECT('stmtCount', 200, 'rowsAffected', 5000, 'latencyMs', 90.0, 'rowsExamined', 3300)
      ),
      'delta', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 100, 'rowsAffected', 200, 'latencyMs', 50.0, 'rowsExamined', 200),
        'update', JSON_OBJECT('stmtCount', 460, 'rowsAffected', 3600, 'latencyMs', 250.0, 'rowsExamined', 4400),
        'delete', JSON_OBJECT('stmtCount', 10, 'rowsAffected', 20, 'latencyMs', 10.0, 'rowsExamined', 100),
        'select', JSON_OBJECT('stmtCount', 50, 'rowsAffected', 1500, 'latencyMs', 30.0, 'rowsExamined', 700)
      )
    ) AS op_breakdown_json,
    JSON_OBJECT(
      'cum', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',1000,'rowsAffected',4200,'totalLatencyMs',820.0,'rowsExamined',14800,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers'))
      ),
      'delta', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',460,'rowsAffected',3600,'totalLatencyMs',250.0,'rowsExamined',4400,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers'))
      )
    ) AS top_digests_json,
    'update' AS dominant_op, 0 AS counter_reset_detected
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 50 MINUTE, NULL,
    'shop_demo', 'orders', 'hybrid',
    1200, 4800, 120, 6500,
    2100, 1420.50, 24000,
    NULL, NULL, NULL, NULL, NULL, NULL, NULL,
    JSON_OBJECT('cum', JSON_OBJECT(
      'insert', JSON_OBJECT('stmtCount', 600, 'rowsAffected', 1200, 'latencyMs', 300.0, 'rowsExamined', 1200),
      'update', JSON_OBJECT('stmtCount', 1200, 'rowsAffected', 4800, 'latencyMs', 980.25, 'rowsExamined', 18000),
      'delete', JSON_OBJECT('stmtCount', 60, 'rowsAffected', 120, 'latencyMs', 40.25, 'rowsExamined', 480),
      'select', JSON_OBJECT('stmtCount', 240, 'rowsAffected', 6500, 'latencyMs', 100.0, 'rowsExamined', 4320)
    )),
    JSON_OBJECT('cum', JSON_ARRAY(
      JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',1200,'rowsAffected',4800,'totalLatencyMs',980.25,'rowsExamined',18000,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers'))
    )),
    'update', 0
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 35 MINUTE, 900,
    'shop_demo', 'orders', 'hybrid',
    1850, 9600, 180, 11800, 3950, 2940.00, 49500,
    650, 4800, 60, 5300, 1850, 1519.50, 25500,
    JSON_OBJECT(
      'cum', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 920, 'rowsAffected', 1850, 'latencyMs', 480.5, 'rowsExamined', 1850),
        'update', JSON_OBJECT('stmtCount', 2300, 'rowsAffected', 9600, 'latencyMs', 2100.25, 'rowsExamined', 37200),
        'delete', JSON_OBJECT('stmtCount', 90, 'rowsAffected', 180, 'latencyMs', 79.25, 'rowsExamined', 720),
        'select', JSON_OBJECT('stmtCount', 640, 'rowsAffected', 11800, 'latencyMs', 280.0, 'rowsExamined', 9730)
      ),
      'delta', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 320, 'rowsAffected', 650, 'latencyMs', 180.5, 'rowsExamined', 650),
        'update', JSON_OBJECT('stmtCount', 1100, 'rowsAffected', 4800, 'latencyMs', 1120.0, 'rowsExamined', 19200),
        'delete', JSON_OBJECT('stmtCount', 30, 'rowsAffected', 60, 'latencyMs', 39.0, 'rowsExamined', 240),
        'select', JSON_OBJECT('stmtCount', 400, 'rowsAffected', 5300, 'latencyMs', 180.0, 'rowsExamined', 5410)
      )
    ),
    JSON_OBJECT(
      'cum', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',2300,'rowsAffected',9600,'totalLatencyMs',2100.25,'rowsExamined',37200,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers'))
      ),
      'delta', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',1100,'rowsAffected',4800,'totalLatencyMs',1120.00,'rowsExamined',19200,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers'))
      )
    ),
    'update', 0
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 20 MINUTE, 900,
    'shop_demo', 'orders', 'hybrid',
    2900, 34600, 480, 18400, 12450, 14680.50, 198500,
    1050, 25000, 300, 6600, 8500, 11740.50, 149000,
    JSON_OBJECT(
      'cum', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 1440, 'rowsAffected', 2900, 'latencyMs', 891.0, 'rowsExamined', 2900),
        'update', JSON_OBJECT('stmtCount', 9500, 'rowsAffected', 34600, 'latencyMs', 12720.25, 'rowsExamined', 176200),
        'delete', JSON_OBJECT('stmtCount', 270, 'rowsAffected', 480, 'latencyMs', 289.25, 'rowsExamined', 2670),
        'select', JSON_OBJECT('stmtCount', 1240, 'rowsAffected', 18400, 'latencyMs', 780.0, 'rowsExamined', 16730)
      ),
      'delta', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 520, 'rowsAffected', 1050, 'latencyMs', 410.5, 'rowsExamined', 1050),
        'update', JSON_OBJECT('stmtCount', 7200, 'rowsAffected', 25000, 'latencyMs', 10620.0, 'rowsExamined', 139000),
        'delete', JSON_OBJECT('stmtCount', 180, 'rowsAffected', 300, 'latencyMs', 210.0, 'rowsExamined', 1950),
        'select', JSON_OBJECT('stmtCount', 600, 'rowsAffected', 6600, 'latencyMs', 500.0, 'rowsExamined', 7000)
      )
    ),
    JSON_OBJECT(
      'cum', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',9500,'rowsAffected',34600,'totalLatencyMs',12720.25,'rowsExamined',176200,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers')),
        JSON_OBJECT('digest','demo_ord_ins_02','digestText','INSERT INTO orders (order_no, customer_id, status, total_cents) VALUES (?, ?, ?, ?)','opType','insert','stmtCount',1440,'rowsAffected',2900,'totalLatencyMs',891.00,'rowsExamined',2900,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
      ),
      'delta', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',7200,'rowsAffected',25000,'totalLatencyMs',10620.00,'rowsExamined',139000,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers')),
        JSON_OBJECT('digest','demo_ord_ins_02','digestText','INSERT INTO orders (order_no, customer_id, status, total_cents) VALUES (?, ?, ?, ?)','opType','insert','stmtCount',520,'rowsAffected',1050,'totalLatencyMs',410.50,'rowsExamined',1050,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
      )
    ),
    'update', 0
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 5 MINUTE, 900,
    'shop_demo', 'orders', 'hybrid',
    4200, 72600, 980, 26100, 25950, 32910.75, 412500,
    1300, 38000, 500, 7700, 13500, 18230.25, 214000,
    JSON_OBJECT(
      'cum', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 2090, 'rowsAffected', 4200, 'latencyMs', 1411.25, 'rowsExamined', 4200),
        'update', JSON_OBJECT('stmtCount', 21400, 'rowsAffected', 72600, 'latencyMs', 29610.25, 'rowsExamined', 377200),
        'delete', JSON_OBJECT('stmtCount', 520, 'rowsAffected', 980, 'latencyMs', 599.25, 'rowsExamined', 6370),
        'select', JSON_OBJECT('stmtCount', 1940, 'rowsAffected', 26100, 'latencyMs', 1290.0, 'rowsExamined', 24730)
      ),
      'delta', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 650, 'rowsAffected', 1300, 'latencyMs', 520.25, 'rowsExamined', 1300),
        'update', JSON_OBJECT('stmtCount', 11900, 'rowsAffected', 38000, 'latencyMs', 16890.0, 'rowsExamined', 201000),
        'delete', JSON_OBJECT('stmtCount', 250, 'rowsAffected', 500, 'latencyMs', 310.0, 'rowsExamined', 3700),
        'select', JSON_OBJECT('stmtCount', 700, 'rowsAffected', 7700, 'latencyMs', 510.0, 'rowsExamined', 8000)
      )
    ),
    JSON_OBJECT(
      'cum', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',21400,'rowsAffected',72600,'totalLatencyMs',29610.25,'rowsExamined',377200,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers')),
        JSON_OBJECT('digest','demo_ord_ins_02','digestText','INSERT INTO orders (order_no, customer_id, status, total_cents) VALUES (?, ?, ?, ?)','opType','insert','stmtCount',2090,'rowsAffected',4200,'totalLatencyMs',1411.25,'rowsExamined',4200,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
      ),
      'delta', JSON_ARRAY(
        JSON_OBJECT('digest','demo_ord_upd_join_01','digestText','UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)','opType','update','stmtCount',11900,'rowsAffected',38000,'totalLatencyMs',16890.00,'rowsExamined',201000,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY('shop_demo.customers')),
        JSON_OBJECT('digest','demo_ord_ins_02','digestText','INSERT INTO orders (order_no, customer_id, status, total_cents) VALUES (?, ?, ?, ?)','opType','insert','stmtCount',650,'rowsAffected',1300,'totalLatencyMs',520.25,'rowsExamined',1300,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
      )
    ),
    'update', 0
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 35 MINUTE, 900,
    'shop_demo', 'customers', 'table_io',
    120, 45, 0, 28500, 0, 310.00, 0,
    40, 15, 0, 14200, NULL, 160.00, NULL,
    NULL, NULL, 'select', 0
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 5 MINUTE, 1800,
    'shop_demo', 'customers', 'table_io',
    180, 70, 0, 61200, 0, 690.00, 0,
    60, 25, 0, 32700, NULL, 380.00, NULL,
    NULL, NULL, 'select', 0
) AS seed_mysql
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_workload_snapshots
   WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mysql_gen
   LIMIT 1
);

-- 2. PostgreSQL analytics_demo public.orders multi-point workload time-series (idempotent)
INSERT INTO db_table_workload_snapshots (
  resource_id, target_generation, engine, captured_at, interval_sec,
  database_name, table_name, attribution_source,
  cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
  cum_stmt_count, cum_latency_ms, cum_rows_examined,
  delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
  delta_stmt_count, delta_latency_ms, delta_rows_examined,
  op_breakdown_json, top_digests_json, dominant_op, counter_reset_detected
)
SELECT * FROM (
  SELECT
    ${RES_PG_ANALYTICS} AS resource_id, @pg_gen AS target_generation, 'postgresql' AS engine,
    UTC_TIMESTAMP(6) - INTERVAL 40 MINUTE AS captured_at, CAST(NULL AS UNSIGNED) AS interval_sec,
    'public' AS database_name, 'orders' AS table_name, 'hybrid' AS attribution_source,
    120000 AS cum_insert_rows, 60000 AS cum_update_rows, 0 AS cum_delete_rows, 240000 AS cum_select_rows,
    420 AS cum_stmt_count, 4800.00 AS cum_latency_ms, 240000 AS cum_rows_examined,
    CAST(NULL AS UNSIGNED) AS delta_insert_rows, CAST(NULL AS UNSIGNED) AS delta_update_rows,
    CAST(NULL AS UNSIGNED) AS delta_delete_rows, CAST(NULL AS UNSIGNED) AS delta_select_rows,
    CAST(NULL AS UNSIGNED) AS delta_stmt_count, CAST(NULL AS DECIMAL(18,2)) AS delta_latency_ms,
    CAST(NULL AS UNSIGNED) AS delta_rows_examined,
    JSON_OBJECT('cum', JSON_OBJECT(
      'insert', JSON_OBJECT('stmtCount', 0, 'rowsAffected', 0, 'latencyMs', 0, 'rowsExamined', 0),
      'update', JSON_OBJECT('stmtCount', 120, 'rowsAffected', 60000, 'latencyMs', 3620.0, 'rowsExamined', 60000),
      'delete', JSON_OBJECT('stmtCount', 0, 'rowsAffected', 0, 'latencyMs', 0, 'rowsExamined', 0),
      'select', JSON_OBJECT('stmtCount', 300, 'rowsAffected', 240000, 'latencyMs', 1180.0, 'rowsExamined', 240000)
    )) AS op_breakdown_json,
    JSON_OBJECT('cum', JSON_ARRAY(
      JSON_OBJECT('digest','demo_pg_ord_upd_01','digestText','UPDATE public.orders SET status = \$1, amount_cents = amount_cents + \$2 WHERE id <= \$3','opType','update','stmtCount',120,'rowsAffected',60000,'totalLatencyMs',3620.00,'rowsExamined',60000,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
    )) AS top_digests_json,
    'update' AS dominant_op, 0 AS counter_reset_detected
  UNION ALL
  SELECT
    ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql',
    UTC_TIMESTAMP(6) - INTERVAL 10 MINUTE, 1800,
    'public', 'orders', 'hybrid',
    120000, 110000, 0, 410000, 880, 9850.50, 410000,
    0, 50000, 0, 170000, 460, 5050.50, 170000,
    JSON_OBJECT(
      'cum', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 0, 'rowsAffected', 0, 'latencyMs', 0, 'rowsExamined', 0),
        'update', JSON_OBJECT('stmtCount', 330, 'rowsAffected', 110000, 'latencyMs', 7740.5, 'rowsExamined', 110000),
        'delete', JSON_OBJECT('stmtCount', 0, 'rowsAffected', 0, 'latencyMs', 0, 'rowsExamined', 0),
        'select', JSON_OBJECT('stmtCount', 550, 'rowsAffected', 410000, 'latencyMs', 2110.0, 'rowsExamined', 410000)
      ),
      'delta', JSON_OBJECT(
        'insert', JSON_OBJECT('stmtCount', 0, 'rowsAffected', 0, 'latencyMs', 0, 'rowsExamined', 0),
        'update', JSON_OBJECT('stmtCount', 210, 'rowsAffected', 50000, 'latencyMs', 4120.5, 'rowsExamined', 50000),
        'delete', JSON_OBJECT('stmtCount', 0, 'rowsAffected', 0, 'latencyMs', 0, 'rowsExamined', 0),
        'select', JSON_OBJECT('stmtCount', 250, 'rowsAffected', 170000, 'latencyMs', 930.0, 'rowsExamined', 170000)
      )
    ),
    JSON_OBJECT(
      'cum', JSON_ARRAY(
        JSON_OBJECT('digest','demo_pg_ord_upd_01','digestText','UPDATE public.orders SET status = \$1, amount_cents = amount_cents + \$2 WHERE id <= \$3','opType','update','stmtCount',330,'rowsAffected',110000,'totalLatencyMs',7740.50,'rowsExamined',110000,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
      ),
      'delta', JSON_ARRAY(
        JSON_OBJECT('digest','demo_pg_ord_upd_01','digestText','UPDATE public.orders SET status = \$1, amount_cents = amount_cents + \$2 WHERE id <= \$3','opType','update','stmtCount',210,'rowsAffected',50000,'totalLatencyMs',4120.50,'rowsExamined',50000,'writeTargetConfirmed',TRUE,'readOnlyJoinedTables',JSON_ARRAY())
      )
    ),
    'update', 0
) AS seed_pg
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_workload_snapshots
   WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg_gen
   LIMIT 1
);

-- 2b. Historical MySQL diagnostic snapshots with coincident replication lag (idempotent)
INSERT INTO db_diagnostic_snapshots (
  resource_id, target_generation, engine, server_flavor, captured_at, status,
  active_sessions, blocked_sessions, max_lock_wait_ms, max_trx_age_sec,
  replication_lag_ms, deadlock_delta, summary_json
)
SELECT * FROM (
  SELECT
    ${RES_MYSQL_SHOP} AS resource_id, @mysql_gen AS target_generation, 'mysql' AS engine, 'mysql_80' AS server_flavor,
    UTC_TIMESTAMP(6) - INTERVAL 35 MINUTE AS captured_at, 'healthy' AS status,
    18 AS active_sessions, 0 AS blocked_sessions, 0 AS max_lock_wait_ms, 2 AS max_trx_age_sec,
    320 AS replication_lag_ms, 0 AS deadlock_delta,
    JSON_OBJECT('status', 'healthy', 'replicationLagMs', 320) AS summary_json
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', 'mysql_80',
    UTC_TIMESTAMP(6) - INTERVAL 20 MINUTE, 'warning',
    31, 4, 4200, 19,
    4100, 1,
    JSON_OBJECT('status', 'warning', 'replicationLagMs', 4100)
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', 'mysql_80',
    UTC_TIMESTAMP(6) - INTERVAL 5 MINUTE, 'critical',
    42, 14, 18400, 48,
    12400, 2,
    JSON_OBJECT('status', 'critical', 'replicationLagMs', 12400)
) AS seed_lag
WHERE NOT EXISTS (
  SELECT 1 FROM db_diagnostic_snapshots
   WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mysql_gen AND replication_lag_ms >= 1000
   LIMIT 1
);

-- 3. Rich MySQL incident forensics black-box snapshot + neutral forensics_captured timeline event (idempotent)
INSERT INTO incident_forensics_snapshots (
  incident_id, alert_id, resource_id, target_generation, engine,
  trigger_source, capture_status, captured_at, is_clone, source_captured_at, capture_duration_ms,
  cooldown_bucket_key, summary_headline, primary_root_cause_code, primary_confidence,
  rca_conclusions_json, snapshot_json, error_code, error_summary,
  created_by_user_id, created_at
)
SELECT
  ${MYSQL_INCIDENT_ID}, NULL, ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
  'alert_created', 'succeeded', UTC_TIMESTAMP(6) - INTERVAL 3 MINUTE, 0, UTC_TIMESTAMP(6) - INTERVAL 3 MINUTE, 412,
  CONCAT('res:', ${RES_MYSQL_SHOP}, ':gen:', @mysql_gen),
  'InnoDB lock blocking chain led by session 4821 (14 blocked) alongside 4.9x UPDATE write storm on shop_demo.orders',
  'lock_blocking_chain', 92,
  JSON_ARRAY(
    JSON_OBJECT(
      'code', 'lock_blocking_chain',
      'severity', 'critical',
      'confidence', 92,
      'title', 'InnoDB lock blocking chain detected (14 blocked sessions)',
      'summary', 'Root blocker session 4821 running UPDATE orders JOIN customers has held row locks for 48s, blocking 14 downstream checkout sessions with max lock wait 18400ms.',
      'evidence', JSON_ARRAY(
        JSON_OBJECT('label', 'Blocked sessions', 'value', '14'),
        JSON_OBJECT('label', 'Root blocker', 'value', 'session=4821 (48s)'),
        JSON_OBJECT('label', 'Max lock wait', 'value', '18400ms')
      ),
      'recommendedAction', 'Inspect root blocker session 4821 in Live Diagnostics -> Locks & Sessions and terminate the runaway batch update if safe.',
      'diagnosticsPath', CONCAT('/databases/', ${RES_MYSQL_SHOP}, '/diagnostics')
    ),
    JSON_OBJECT(
      'code', 'table_write_storm',
      'severity', 'warning',
      'confidence', 84,
      'title', 'Write storm concentrated on shop_demo.orders (4.9x baseline)',
      'summary', 'shop_demo.orders absorbed 94.2% of recent write volume (39,800 affected rows, 4.9x surge over prior window) via UPDATE ... JOIN statements while shop_demo.customers was read-only joined.',
      'evidence', JSON_ARRAY(
        JSON_OBJECT('label', 'Top table', 'value', 'shop_demo.orders'),
        JSON_OBJECT('label', 'Write share', 'value', '94.2%'),
        JSON_OBJECT('label', 'Surge ratio', 'value', '4.9x')
      ),
      'recommendedAction', 'Open Table Workload Attribution to throttle the batch UPDATE job and verify index selectivity on orders.customer_id.',
      'diagnosticsPath', CONCAT('/databases/', ${RES_MYSQL_SHOP}, '/diagnostics?tab=workload')
    )
  ),
  JSON_OBJECT(
    'overviewStatus', 'critical',
    'activeSessions', 42,
    'blockedSessions', 14,
    'maxLockWaitMs', 18400,
    'maxTrxAgeSec', 48,
    'replicationLagMs', 12400,
    'deadlockDelta', 2,
    'sessionStates', JSON_ARRAY(
      JSON_OBJECT('state', 'Updating', 'count', 14),
      JSON_OBJECT('state', 'Waiting for table metadata lock', 'count', 6),
      JSON_OBJECT('state', 'Sending data', 'count', 12),
      JSON_OBJECT('state', 'Sleep', 'count', 10)
    ),
    'rootBlockers', JSON_ARRAY(
      JSON_OBJECT(
        'sessionId', '4821',
        'command', 'Query',
        'state', 'Updating',
        'durationSec', 48,
        'blockedCount', 14,
        'sqlDigestText', 'UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)'
      )
    ),
    'longTransactions', JSON_ARRAY(
      JSON_OBJECT(
        'trxId', '98412031',
        'sessionId', '4821',
        'ageSec', 48,
        'state', 'RUNNING',
        'sqlDigestText', 'UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = ?, o.discount_cents = ? WHERE c.tier IN (?)'
      )
    ),
    'replication', JSON_OBJECT(
      'role', 'primary',
      'status', 'degraded',
      'maxLagMs', 12400,
      'pgInactiveSlotCount', NULL,
      'pgMaxXidFreezeRatioPct', NULL
    ),
    'writeStormTables', JSON_ARRAY(
      JSON_OBJECT(
        'tableKey', 'shop_demo.orders',
        'databaseName', 'shop_demo',
        'tableName', 'orders',
        'dominantOp', 'update',
        'rowsAffected', 39800,
        'writeSharePct', 94.2,
        'surgeRatio', 4.9
      )
    ),
    'correlatedChanges', JSON_ARRAY(),
    'cooldownReused', FALSE
  ),
  NULL, NULL, NULL, UTC_TIMESTAMP(6) - INTERVAL 3 MINUTE
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM incident_forensics_snapshots
   WHERE incident_id = ${MYSQL_INCIDENT_ID}
   LIMIT 1
);

INSERT INTO incident_timeline_events (
  incident_id, event_type, actor_user_id, message, metadata_json, created_at
)
SELECT
  ${MYSQL_INCIDENT_ID}, 'forensics_captured', NULL,
  'Database forensics snapshot captured',
  JSON_OBJECT(
    'forensicsSnapshotId', (SELECT id FROM incident_forensics_snapshots WHERE incident_id = ${MYSQL_INCIDENT_ID} ORDER BY id DESC LIMIT 1),
    'captureStatus', 'succeeded'
  ),
  UTC_TIMESTAMP(6) - INTERVAL 3 MINUTE
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM incident_timeline_events
   WHERE incident_id = ${MYSQL_INCIDENT_ID} AND event_type = 'forensics_captured'
   LIMIT 1
);
SQL

# Verify live v1.21.0 Forensics & Table Workload API responses & seeded metrics.
# Assert exact seeded totals only when fixtures were newly inserted in this run;
# on repeat runs against existing aged fixtures (e.g. >25m later), verify valid
# HTTP 200 JSON payload, capabilityStatus, and non-error structure.
api_expect "200" GET "/databases/${RES_MYSQL_SHOP}/workload?window=1h&op=update"
printf '%s' "${API_RESP_BODY}" | WORKLOAD_SEEDED_THIS_RUN="${WORKLOAD_SEEDED_THIS_RUN}" python3 -c '
import json, os, sys
d = json.load(sys.stdin)
assert "error" not in d, f"unexpected error payload: {d}"
assert d.get("capabilityStatus") in ("available", "partial"), f"unexpected capabilityStatus in {d}"
assert isinstance(d.get("tables"), list) and isinstance(d.get("series"), list), f"malformed workload payload: {d}"
if os.environ.get("WORKLOAD_SEEDED_THIS_RUN") == "1":
    tbl = next((t for t in d.get("tables", []) if t.get("tableKey") == "shop_demo.orders"), None)
    assert tbl is not None, f"missing shop_demo.orders in {d}"
    assert tbl["rowsAffected"] >= 67800, f"unexpected update rowsAffected: {tbl}"
    assert tbl["qps"] >= 7.0, f"expected op_breakdown delta QPS >= 7.0, got {tbl}"
    assert len(tbl.get("topDigests", [])) >= 1, f"expected topDigests: {tbl}"
'
api_expect "200" GET "/databases/${RES_PG_ANALYTICS}/workload?window=1h"
printf '%s' "${API_RESP_BODY}" | PG_WORKLOAD_SEEDED_THIS_RUN="${PG_WORKLOAD_SEEDED_THIS_RUN}" python3 -c '
import json, os, sys
d = json.load(sys.stdin)
assert "error" not in d, f"unexpected PG error payload: {d}"
assert d.get("capabilityStatus") in ("available", "partial"), f"unexpected PG capabilityStatus in {d}"
assert isinstance(d.get("tables"), list) and isinstance(d.get("series"), list), f"malformed PG workload payload: {d}"
if os.environ.get("PG_WORKLOAD_SEEDED_THIS_RUN") == "1":
    assert d.get("sampleCount", 0) >= 2, f"expected PG workload samples: {d}"
'
api_expect "200" GET "/incidents/${MYSQL_INCIDENT_ID}/forensics"
printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("latest") is not None and d["latest"].get("captureStatus") == "succeeded", f"expected forensics snapshot: {d}"
'
api_expect "200" GET "/incidents/${PG_INCIDENT_ID}/forensics"

# BEGIN v1.22.1 Live Storage Measurement Helpers
is_valid_uint() {
  local val="${1:-}"
  val="${val//$'\r'/}"
  case "${val}" in
    ''|*[!0-9]*) return 1 ;;
    *) return 0 ;;
  esac
}

clean_uint() {
  local val="${1:-}"
  printf '%s' "${val//$'\r'/}"
}

parse_table_storage_measurement() {
  local target_name="$1"
  local table_label="$2"
  local raw_line="$3"
  local d="" i="" a1="" a2=""
  read -r d i a1 a2 <<< "${raw_line}"
  d="$(clean_uint "${d:-}")"
  i="$(clean_uint "${i:-}")"
  a1="$(clean_uint "${a1:-}")"
  a2="$(clean_uint "${a2:-}")"
  if ! is_valid_uint "${d}" || ! is_valid_uint "${i}" || ! is_valid_uint "${a1}" || ! is_valid_uint "${a2}"; then
    echo "Error: invalid live table storage measurement for target '${target_name}' (${table_label}): raw='${raw_line}'." >&2
    return 1
  fi
  if [ $((10#${d} + 10#${i})) -lt 1024 ]; then
    echo "Error: live table storage measurement for target '${target_name}' (${table_label}) returned zero or undersized bytes (data=${d}, index=${i}); verify ch_diag_ro grants and seeded rows." >&2
    return 1
  fi
  printf '%s %s %s %s' "$((10#${d}))" "$((10#${i}))" "$((10#${a1}))" "$((10#${a2}))"
}

measure_table_storage_with_retry() {
  local target_name="$1"
  local table_label="$2"
  shift 2
  local attempts="${DEMO_MEASURE_RETRIES:-3}"
  local sleep_sec="${DEMO_MEASURE_RETRY_SLEEP:-1}"
  local attempt=1
  local out="" parsed="" last_err=""
  while [ "${attempt}" -le "${attempts}" ]; do
    if out="$("$@" 2>/dev/null)"; then
      out="${out%%$'\n'*}"
      out="${out//$'\r'/}"
      if [ -n "${out}" ]; then
        if parsed="$(parse_table_storage_measurement "${target_name}" "${table_label}" "${out}" 2>&1)"; then
          printf '%s' "${parsed}"
          return 0
        fi
        last_err="${parsed}"
      else
        last_err="empty query result"
      fi
    else
      last_err="measurement command exited non-zero"
    fi
    if [ "${attempt}" -lt "${attempts}" ] && [ "${sleep_sec}" != "0" ]; then
      sleep "${sleep_sec}"
    fi
    attempt=$((attempt + 1))
  done
  echo "Error: failed to measure live table storage for target '${target_name}' (${table_label}) after ${attempts} attempts (${last_err}); aborting before inserting synthetic health history." >&2
  return 1
}

resolve_target_storage_total() {
  local target_name="$1"
  local raw_line="$2"
  local fallback_data="$3"
  local fallback_idx="$4"
  local d="" i=""
  if [ -n "${raw_line}" ]; then
    read -r d i <<< "${raw_line}"
    d="$(clean_uint "${d:-}")"
    i="$(clean_uint "${i:-}")"
    if is_valid_uint "${d}" && is_valid_uint "${i}" && [ $((10#${d} + 10#${i})) -ge $((10#${fallback_data} + 10#${fallback_idx})) ] && [ $((10#${d} + 10#${i})) -ge 1024 ]; then
      printf '%s %s' "$((10#${d}))" "$((10#${i}))"
      return 0
    fi
  fi
  warn "Target-level storage aggregate unavailable or below table lower bound for '${target_name}'; using verified table measurement (data=${fallback_data}, index=${fallback_idx}) as conservative lower bound."
  printf '%s %s' "$((10#${fallback_data}))" "$((10#${fallback_idx}))"
}

measure_target_storage_with_retry() {
  local target_name="$1"
  local fallback_data="$2"
  local fallback_idx="$3"
  shift 3
  local attempts="${DEMO_MEASURE_RETRIES:-3}"
  local sleep_sec="${DEMO_MEASURE_RETRY_SLEEP:-1}"
  local attempt=1
  local out="" d="" i=""
  while [ "${attempt}" -le "${attempts}" ]; do
    if out="$("$@" 2>/dev/null)"; then
      out="${out%%$'\n'*}"
      out="${out//$'\r'/}"
      if [ -n "${out}" ]; then
        read -r d i <<< "${out}"
        d="$(clean_uint "${d:-}")"
        i="$(clean_uint "${i:-}")"
        if is_valid_uint "${d}" && is_valid_uint "${i}" && [ $((10#${d} + 10#${i})) -ge $((10#${fallback_data} + 10#${fallback_idx})) ] && [ $((10#${d} + 10#${i})) -ge 1024 ]; then
          printf '%s %s' "$((10#${d}))" "$((10#${i}))"
          return 0
        fi
      fi
    fi
    if [ "${attempt}" -lt "${attempts}" ] && [ "${sleep_sec}" != "0" ]; then
      sleep "${sleep_sec}"
    fi
    attempt=$((attempt + 1))
  done
  resolve_target_storage_total "${target_name}" "" "${fallback_data}" "${fallback_idx}"
}
# END v1.22.1 Live Storage Measurement Helpers

log "Seeding v1.22.1 Cross-Engine Health Profiles, Multi-Day Size Curves & 2-Version Canonical DDL Snapshots..."
# Track whether v1.22.1 health profile and table size fixtures are newly inserted in this run
# vs preserved from a prior run (such as an idle demo with 120+ constant live sweeps).
V1221_PREEXISTING="$(compose exec -T -e "MYSQL_PWD=${META_MYSQL_PASS}" controlhub-mysql mysql --default-character-set=utf8mb4 -N -B -ucontrolhub controlhub -e "
  SET @mg := COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_MYSQL_SHOP} LIMIT 1), 1);
  SET @pg := COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_PG_ANALYTICS} LIMIT 1), 1);
  SELECT
    (SELECT COUNT(*) FROM db_health_profile_snapshots WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mg),
    (SELECT COUNT(*) FROM db_health_profile_snapshots WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg),
    (SELECT COUNT(*) FROM db_table_size_snapshots WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mg AND database_name = 'shop_demo' AND table_name = 'orders'),
    (SELECT COUNT(*) FROM db_table_size_snapshots WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg AND database_name = 'public' AND table_name = 'orders');
")"
V1221_PREEXISTING="${V1221_PREEXISTING//$'\r'/}"
read -r MYSQL_HP_PREEXISTING PG_HP_PREEXISTING MYSQL_SZ_PREEXISTING PG_SZ_PREEXISTING <<< "${V1221_PREEXISTING}"
MYSQL_HP_SEEDED_THIS_RUN=0
if [ "$(clean_uint "${MYSQL_HP_PREEXISTING:-0}")" = "0" ]; then MYSQL_HP_SEEDED_THIS_RUN=1; fi
PG_HP_SEEDED_THIS_RUN=0
if [ "$(clean_uint "${PG_HP_PREEXISTING:-0}")" = "0" ]; then PG_HP_SEEDED_THIS_RUN=1; fi
MYSQL_SZ_SEEDED_THIS_RUN=0
if [ "$(clean_uint "${MYSQL_SZ_PREEXISTING:-0}")" = "0" ]; then MYSQL_SZ_SEEDED_THIS_RUN=1; fi
PG_SZ_SEEDED_THIS_RUN=0
if [ "$(clean_uint "${PG_SZ_PREEXISTING:-0}")" = "0" ]; then PG_SZ_SEEDED_THIS_RUN=1; fi

# Measure real live storage via ch_diag_ro (the exact least-privilege account used by
# db_diagnostics_sweep) from demo-mysql & demo-postgres so seeded multi-day curves scale
# smoothly (68% -> 76% -> 84% -> 91% -> 97%) up to 100% live bytes without cliff-dropping
# when the 15-minute db_diagnostics_sweep runs later.
MYSQL_ORDERS_PARSED="$(measure_table_storage_with_retry "shop-demo-mysql" "shop_demo.orders" \
  compose exec -T -e "MYSQL_PWD=${MYSQL_DIAG_PASS}" demo-mysql mysql --default-character-set=utf8mb4 -h 127.0.0.1 -uch_diag_ro -N -B -e \
  "SELECT COALESCE(DATA_LENGTH,0), COALESCE(INDEX_LENGTH,0), COALESCE(DATA_FREE,0), COALESCE(TABLE_ROWS,0) FROM information_schema.TABLES WHERE TABLE_TYPE='BASE TABLE' AND TABLE_SCHEMA='shop_demo' AND TABLE_NAME='orders' LIMIT 1")"
read -r MYSQL_ORDERS_DATA_BYTES MYSQL_ORDERS_INDEX_BYTES MYSQL_ORDERS_FREE_BYTES MYSQL_ORDERS_ROWS <<< "${MYSQL_ORDERS_PARSED}"

MYSQL_TOTAL_PARSED="$(measure_target_storage_with_retry "shop-demo-mysql" "${MYSQL_ORDERS_DATA_BYTES}" "${MYSQL_ORDERS_INDEX_BYTES}" \
  compose exec -T -e "MYSQL_PWD=${MYSQL_DIAG_PASS}" demo-mysql mysql --default-character-set=utf8mb4 -h 127.0.0.1 -uch_diag_ro -N -B -e \
  "SELECT CAST(COALESCE(SUM(COALESCE(DATA_LENGTH,0)),0) AS UNSIGNED), CAST(COALESCE(SUM(COALESCE(INDEX_LENGTH,0)),0) AS UNSIGNED) FROM information_schema.TABLES WHERE TABLE_TYPE='BASE TABLE' AND TABLE_SCHEMA NOT IN ('mysql','information_schema','performance_schema','sys','metrics_schema')")"
read -r MYSQL_TOTAL_DATA_BYTES MYSQL_TOTAL_INDEX_BYTES <<< "${MYSQL_TOTAL_PARSED}"

PG_ORDERS_PARSED="$(measure_table_storage_with_retry "analytics-demo-pg16" "public.orders" \
  compose exec -T -e "PGPASSWORD=${PG_DIAG_PASS}" demo-postgres psql -At -F ' ' -v ON_ERROR_STOP=1 -h 127.0.0.1 -U ch_diag_ro -d analytics_demo -c \
  "SELECT GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid),0),0)::bigint, GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid),0),0)::bigint, GREATEST(COALESCE(s.n_live_tup,0),0)::bigint, GREATEST(COALESCE(s.n_dead_tup,0),0)::bigint FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_catalog.pg_stat_user_tables s ON s.relid = c.oid WHERE c.relkind IN ('r','p') AND n.nspname = 'public' AND c.relname = 'orders' LIMIT 1")"
read -r PG_ORDERS_DATA_BYTES PG_ORDERS_INDEX_BYTES PG_ORDERS_LIVE_ROWS PG_ORDERS_DEAD_ROWS <<< "${PG_ORDERS_PARSED}"

PG_TOTAL_PARSED="$(measure_target_storage_with_retry "analytics-demo-pg16" "${PG_ORDERS_DATA_BYTES}" "${PG_ORDERS_INDEX_BYTES}" \
  compose exec -T -e "PGPASSWORD=${PG_DIAG_PASS}" demo-postgres psql -At -F ' ' -v ON_ERROR_STOP=1 -h 127.0.0.1 -U ch_diag_ro -d analytics_demo -c \
  "SELECT GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid),0),0)),0),0)::bigint, GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid),0),0)),0),0)::bigint FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r','m') AND n.nspname NOT IN ('pg_catalog','information_schema') AND NOT pg_catalog.starts_with(n.nspname,'pg_toast') AND NOT pg_catalog.starts_with(n.nspname,'pg_temp')")"
read -r PG_TOTAL_DATA_BYTES PG_TOTAL_INDEX_BYTES <<< "${PG_TOTAL_PARSED}"

# BEGIN v1.22.0 Health Profile & Table Lifecycle SQL
compose exec -T controlhub-mysql mysql --default-character-set=utf8mb4 -ucontrolhub "-p${META_MYSQL_PASS}" controlhub <<SQL
SET @mysql_gen := COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_MYSQL_SHOP} LIMIT 1), 1);
SET @pg_gen := COALESCE((SELECT target_generation FROM db_diagnostic_targets WHERE resource_id = ${RES_PG_ANALYTICS} LIMIT 1), 1);

-- Dynamic live storage anchors verified via ch_diag_ro before executing this block
SET @mysql_ord_data := ${MYSQL_ORDERS_DATA_BYTES};
SET @mysql_ord_idx  := ${MYSQL_ORDERS_INDEX_BYTES};
SET @mysql_ord_free := ${MYSQL_ORDERS_FREE_BYTES};
SET @mysql_ord_rows := GREATEST(${MYSQL_ORDERS_ROWS}, 1);

SET @mysql_tot_data := IF((${MYSQL_TOTAL_DATA_BYTES} + ${MYSQL_TOTAL_INDEX_BYTES}) >= (@mysql_ord_data + @mysql_ord_idx), ${MYSQL_TOTAL_DATA_BYTES}, @mysql_ord_data);
SET @mysql_tot_idx  := IF((${MYSQL_TOTAL_DATA_BYTES} + ${MYSQL_TOTAL_INDEX_BYTES}) >= (@mysql_ord_data + @mysql_ord_idx), ${MYSQL_TOTAL_INDEX_BYTES}, @mysql_ord_idx);

SET @pg_ord_data := ${PG_ORDERS_DATA_BYTES};
SET @pg_ord_idx  := ${PG_ORDERS_INDEX_BYTES};
SET @pg_ord_live := GREATEST(${PG_ORDERS_LIVE_ROWS}, 1);
SET @pg_ord_dead := ${PG_ORDERS_DEAD_ROWS};
SET @pg_live_bloat_pct := IF((@pg_ord_live + @pg_ord_dead) > 0, ROUND(LEAST(100, (@pg_ord_dead / (@pg_ord_live + @pg_ord_dead)) * 100), 2), 0.00);

SET @pg_tot_data := IF((${PG_TOTAL_DATA_BYTES} + ${PG_TOTAL_INDEX_BYTES}) >= (@pg_ord_data + @pg_ord_idx), ${PG_TOTAL_DATA_BYTES}, @pg_ord_data);
SET @pg_tot_idx  := IF((${PG_TOTAL_DATA_BYTES} + ${PG_TOTAL_INDEX_BYTES}) >= (@pg_ord_data + @pg_ord_idx), ${PG_TOTAL_INDEX_BYTES}, @pg_ord_idx);

-- Monotonic 5-point table curves (68% -> 76% -> 84% -> 91% -> 97% of live bytes)
SET @mo_d4 := CAST(ROUND(@mysql_ord_data * 0.68) AS UNSIGNED);
SET @mo_i4 := CAST(ROUND(@mysql_ord_idx  * 0.68) AS UNSIGNED);
SET @mo_f4 := CAST(ROUND(@mysql_ord_free * 0.68) AS UNSIGNED);
SET @mo_b4 := ROUND(LEAST(100, (@mo_f4 / GREATEST(@mo_d4 + @mo_i4, 1)) * 100), 2);
SET @mo_d3 := CAST(ROUND(@mysql_ord_data * 0.76) AS UNSIGNED);
SET @mo_i3 := CAST(ROUND(@mysql_ord_idx  * 0.76) AS UNSIGNED);
SET @mo_f3 := CAST(ROUND(@mysql_ord_free * 0.76) AS UNSIGNED);
SET @mo_b3 := ROUND(LEAST(100, (@mo_f3 / GREATEST(@mo_d3 + @mo_i3, 1)) * 100), 2);
SET @mo_d2 := CAST(ROUND(@mysql_ord_data * 0.84) AS UNSIGNED);
SET @mo_i2 := CAST(ROUND(@mysql_ord_idx  * 0.84) AS UNSIGNED);
SET @mo_f2 := CAST(ROUND(@mysql_ord_free * 0.84) AS UNSIGNED);
SET @mo_b2 := ROUND(LEAST(100, (@mo_f2 / GREATEST(@mo_d2 + @mo_i2, 1)) * 100), 2);
SET @mo_d1 := CAST(ROUND(@mysql_ord_data * 0.91) AS UNSIGNED);
SET @mo_i1 := CAST(ROUND(@mysql_ord_idx  * 0.91) AS UNSIGNED);
SET @mo_f1 := CAST(ROUND(@mysql_ord_free * 0.91) AS UNSIGNED);
SET @mo_b1 := ROUND(LEAST(100, (@mo_f1 / GREATEST(@mo_d1 + @mo_i1, 1)) * 100), 2);
SET @mo_d0 := CAST(ROUND(@mysql_ord_data * 0.97) AS UNSIGNED);
SET @mo_i0 := CAST(ROUND(@mysql_ord_idx  * 0.97) AS UNSIGNED);
SET @mo_f0 := CAST(ROUND(@mysql_ord_free * 0.97) AS UNSIGNED);
SET @mo_b0 := ROUND(LEAST(100, (@mo_f0 / GREATEST(@mo_d0 + @mo_i0, 1)) * 100), 2);

SET @po_d4 := CAST(ROUND(@pg_ord_data * 0.68) AS UNSIGNED);
SET @po_i4 := CAST(ROUND(@pg_ord_idx  * 0.68) AS UNSIGNED);
SET @po_b4 := ROUND(@pg_live_bloat_pct * 0.78, 2);
SET @po_f4 := CAST(ROUND(@po_d4 * (@po_b4 / 100.0)) AS UNSIGNED);
SET @po_d3 := CAST(ROUND(@pg_ord_data * 0.76) AS UNSIGNED);
SET @po_i3 := CAST(ROUND(@pg_ord_idx  * 0.76) AS UNSIGNED);
SET @po_b3 := ROUND(@pg_live_bloat_pct * 0.84, 2);
SET @po_f3 := CAST(ROUND(@po_d3 * (@po_b3 / 100.0)) AS UNSIGNED);
SET @po_d2 := CAST(ROUND(@pg_ord_data * 0.84) AS UNSIGNED);
SET @po_i2 := CAST(ROUND(@pg_ord_idx  * 0.84) AS UNSIGNED);
SET @po_b2 := ROUND(@pg_live_bloat_pct * 0.90, 2);
SET @po_f2 := CAST(ROUND(@po_d2 * (@po_b2 / 100.0)) AS UNSIGNED);
SET @po_d1 := CAST(ROUND(@pg_ord_data * 0.91) AS UNSIGNED);
SET @po_i1 := CAST(ROUND(@pg_ord_idx  * 0.91) AS UNSIGNED);
SET @po_b1 := ROUND(@pg_live_bloat_pct * 0.95, 2);
SET @po_f1 := CAST(ROUND(@po_d1 * (@po_b1 / 100.0)) AS UNSIGNED);
SET @po_d0 := CAST(ROUND(@pg_ord_data * 0.97) AS UNSIGNED);
SET @po_i0 := CAST(ROUND(@pg_ord_idx  * 0.97) AS UNSIGNED);
SET @po_b0 := ROUND(@pg_live_bloat_pct * 0.98, 2);
SET @po_f0 := CAST(ROUND(@po_d0 * (@po_b0 / 100.0)) AS UNSIGNED);

-- Monotonic 5-point full-target storage series for capacity forecast (68% -> 76% -> 84% -> 91% -> 97% of live total)
SET @mt_d4 := CAST(ROUND(@mysql_tot_data * 0.68) AS UNSIGNED);
SET @mt_i4 := CAST(ROUND(@mysql_tot_idx  * 0.68) AS UNSIGNED);
SET @mt_t4 := @mt_d4 + @mt_i4;
SET @mt_d3 := CAST(ROUND(@mysql_tot_data * 0.76) AS UNSIGNED);
SET @mt_i3 := CAST(ROUND(@mysql_tot_idx  * 0.76) AS UNSIGNED);
SET @mt_t3 := @mt_d3 + @mt_i3;
SET @mt_d2 := CAST(ROUND(@mysql_tot_data * 0.84) AS UNSIGNED);
SET @mt_i2 := CAST(ROUND(@mysql_tot_idx  * 0.84) AS UNSIGNED);
SET @mt_t2 := @mt_d2 + @mt_i2;
SET @mt_d1 := CAST(ROUND(@mysql_tot_data * 0.91) AS UNSIGNED);
SET @mt_i1 := CAST(ROUND(@mysql_tot_idx  * 0.91) AS UNSIGNED);
SET @mt_t1 := @mt_d1 + @mt_i1;
SET @mt_d0 := CAST(ROUND(@mysql_tot_data * 0.97) AS UNSIGNED);
SET @mt_i0 := CAST(ROUND(@mysql_tot_idx  * 0.97) AS UNSIGNED);
SET @mt_t0 := @mt_d0 + @mt_i0;
SET @mt_growth := CAST(GREATEST(1, ROUND((@mt_t0 - @mt_t4) / 4)) AS SIGNED);
SET @mt_threshold := CAST(ROUND((@mysql_tot_data + @mysql_tot_idx) * 4.15) AS UNSIGNED);
SET @mt_runway_d4 := CAST(GREATEST(1, FLOOR((@mt_threshold - @mt_t4) / @mt_growth)) AS UNSIGNED);
SET @mt_runway_d3 := CAST(GREATEST(1, FLOOR((@mt_threshold - @mt_t3) / @mt_growth)) AS UNSIGNED);
SET @mt_runway_d2 := CAST(GREATEST(1, FLOOR((@mt_threshold - @mt_t2) / @mt_growth)) AS UNSIGNED);
SET @mt_runway_d1 := CAST(GREATEST(1, FLOOR((@mt_threshold - @mt_t1) / @mt_growth)) AS UNSIGNED);
SET @mt_runway_d0 := CAST(GREATEST(1, FLOOR((@mt_threshold - @mt_t0) / @mt_growth)) AS UNSIGNED);

SET @pt_d4 := CAST(ROUND(@pg_tot_data * 0.68) AS UNSIGNED);
SET @pt_i4 := CAST(ROUND(@pg_tot_idx  * 0.68) AS UNSIGNED);
SET @pt_t4 := @pt_d4 + @pt_i4;
SET @pt_d3 := CAST(ROUND(@pg_tot_data * 0.76) AS UNSIGNED);
SET @pt_i3 := CAST(ROUND(@pg_tot_idx  * 0.76) AS UNSIGNED);
SET @pt_t3 := @pt_d3 + @pt_i3;
SET @pt_d2 := CAST(ROUND(@pg_tot_data * 0.84) AS UNSIGNED);
SET @pt_i2 := CAST(ROUND(@pg_tot_idx  * 0.84) AS UNSIGNED);
SET @pt_t2 := @pt_d2 + @pt_i2;
SET @pt_d1 := CAST(ROUND(@pg_tot_data * 0.91) AS UNSIGNED);
SET @pt_i1 := CAST(ROUND(@pg_tot_idx  * 0.91) AS UNSIGNED);
SET @pt_t1 := @pt_d1 + @pt_i1;
SET @pt_d0 := CAST(ROUND(@pg_tot_data * 0.97) AS UNSIGNED);
SET @pt_i0 := CAST(ROUND(@pg_tot_idx  * 0.97) AS UNSIGNED);
SET @pt_t0 := @pt_d0 + @pt_i0;
SET @po_tot0 := LEAST(@po_d0 + @po_i0, @pt_t0);
SET @pt_growth := CAST(GREATEST(1, ROUND((@pt_t0 - @pt_t4) / 4)) AS SIGNED);
SET @pt_threshold := CAST(ROUND((@pg_tot_data + @pg_tot_idx) * 8.40) AS UNSIGNED);
SET @pt_runway_d4 := CAST(GREATEST(1, FLOOR((@pt_threshold - @pt_t4) / @pt_growth)) AS UNSIGNED);
SET @pt_runway_d3 := CAST(GREATEST(1, FLOOR((@pt_threshold - @pt_t3) / @pt_growth)) AS UNSIGNED);
SET @pt_runway_d2 := CAST(GREATEST(1, FLOOR((@pt_threshold - @pt_t2) / @pt_growth)) AS UNSIGNED);
SET @pt_runway_d1 := CAST(GREATEST(1, FLOOR((@pt_threshold - @pt_t1) / @pt_growth)) AS UNSIGNED);
SET @pt_runway_d0 := CAST(GREATEST(1, FLOOR((@pt_threshold - @pt_t0) / @pt_growth)) AS UNSIGNED);

-- 1. Multi-day table size curves (MySQL shop_demo.orders & PG public.orders) anchored to real live bytes (idempotent)
INSERT INTO db_table_size_snapshots (
  resource_id, target_generation, engine, captured_at,
  database_name, table_name, data_bytes, index_bytes,
  free_or_dead_bytes, estimated_rows, bloat_ratio_pct
)
SELECT * FROM (
  SELECT ${RES_MYSQL_SHOP} AS resource_id, @mysql_gen AS target_generation, 'mysql' AS engine,
         UTC_TIMESTAMP(6) - INTERVAL 4 DAY AS captured_at, 'shop_demo' AS database_name, 'orders' AS table_name,
         @mo_d4 AS data_bytes, @mo_i4 AS index_bytes, @mo_f4 AS free_or_dead_bytes,
         CAST(GREATEST(1, ROUND(@mysql_ord_rows * 0.68)) AS UNSIGNED) AS estimated_rows, @mo_b4 AS bloat_ratio_pct
  UNION ALL
  SELECT ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', UTC_TIMESTAMP(6) - INTERVAL 3 DAY, 'shop_demo', 'orders',
         @mo_d3, @mo_i3, @mo_f3, CAST(GREATEST(1, ROUND(@mysql_ord_rows * 0.76)) AS UNSIGNED), @mo_b3
  UNION ALL
  SELECT ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', UTC_TIMESTAMP(6) - INTERVAL 2 DAY, 'shop_demo', 'orders',
         @mo_d2, @mo_i2, @mo_f2, CAST(GREATEST(1, ROUND(@mysql_ord_rows * 0.84)) AS UNSIGNED), @mo_b2
  UNION ALL
  SELECT ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', UTC_TIMESTAMP(6) - INTERVAL 1 DAY, 'shop_demo', 'orders',
         @mo_d1, @mo_i1, @mo_f1, CAST(GREATEST(1, ROUND(@mysql_ord_rows * 0.91)) AS UNSIGNED), @mo_b1
  UNION ALL
  SELECT ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', UTC_TIMESTAMP(6) - INTERVAL 10 MINUTE, 'shop_demo', 'orders',
         @mo_d0, @mo_i0, @mo_f0, CAST(GREATEST(1, ROUND(@mysql_ord_rows * 0.97)) AS UNSIGNED), @mo_b0
) seed_mysql_sizes
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_size_snapshots s
   WHERE s.resource_id = ${RES_MYSQL_SHOP} AND s.target_generation = @mysql_gen
     AND s.database_name = 'shop_demo' AND s.table_name = 'orders'
   LIMIT 1
);

INSERT INTO db_table_size_snapshots (
  resource_id, target_generation, engine, captured_at,
  database_name, table_name, data_bytes, index_bytes,
  free_or_dead_bytes, estimated_rows, bloat_ratio_pct
)
SELECT * FROM (
  SELECT ${RES_PG_ANALYTICS} AS resource_id, @pg_gen AS target_generation, 'postgresql' AS engine,
         UTC_TIMESTAMP(6) - INTERVAL 4 DAY AS captured_at, 'public' AS database_name, 'orders' AS table_name,
         @po_d4 AS data_bytes, @po_i4 AS index_bytes, @po_f4 AS free_or_dead_bytes,
         CAST(GREATEST(1, ROUND(@pg_ord_live * 0.68)) AS UNSIGNED) AS estimated_rows, @po_b4 AS bloat_ratio_pct
  UNION ALL
  SELECT ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', UTC_TIMESTAMP(6) - INTERVAL 3 DAY, 'public', 'orders',
         @po_d3, @po_i3, @po_f3, CAST(GREATEST(1, ROUND(@pg_ord_live * 0.76)) AS UNSIGNED), @po_b3
  UNION ALL
  SELECT ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', UTC_TIMESTAMP(6) - INTERVAL 2 DAY, 'public', 'orders',
         @po_d2, @po_i2, @po_f2, CAST(GREATEST(1, ROUND(@pg_ord_live * 0.84)) AS UNSIGNED), @po_b2
  UNION ALL
  SELECT ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', UTC_TIMESTAMP(6) - INTERVAL 1 DAY, 'public', 'orders',
         @po_d1, @po_i1, @po_f1, CAST(GREATEST(1, ROUND(@pg_ord_live * 0.91)) AS UNSIGNED), @po_b1
  UNION ALL
  SELECT ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', UTC_TIMESTAMP(6) - INTERVAL 10 MINUTE, 'public', 'orders',
         @po_d0, @po_i0, @po_f0, CAST(GREATEST(1, ROUND(@pg_ord_live * 0.97)) AS UNSIGNED), @po_b0
) seed_pg_sizes
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_size_snapshots s
   WHERE s.resource_id = ${RES_PG_ANALYTICS} AND s.target_generation = @pg_gen
     AND s.database_name = 'public' AND s.table_name = 'orders'
   LIMIT 1
);

-- 2. Two-version noise-filtered canonical DDL snapshots on shop_demo.orders (MySQL) and public.orders (PG)
SET @mysql_ddl_v1 := CONCAT(
  'CREATE TABLE \`orders\` (\n',
  '  \`id\` bigint unsigned NOT NULL AUTO_INCREMENT,\n',
  '  \`customer_id\` bigint unsigned NOT NULL,\n',
  '  \`status\` varchar(32) NOT NULL,\n',
  '  \`total_cents\` bigint NOT NULL,\n',
  '  \`created_at\` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n',
  '  PRIMARY KEY (\`id\`),\n',
  '  KEY \`idx_orders_customer\` (\`customer_id\`)\n',
  ') ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci'
);
SET @mysql_ddl_v2 := CONCAT(
  'CREATE TABLE \`orders\` (\n',
  '  \`id\` bigint unsigned NOT NULL AUTO_INCREMENT,\n',
  '  \`customer_id\` bigint unsigned NOT NULL,\n',
  '  \`status\` varchar(32) NOT NULL,\n',
  '  \`total_cents\` bigint NOT NULL,\n',
  '  \`discount_cents\` bigint NOT NULL DEFAULT \'0\',\n',
  '  \`created_at\` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n',
  '  PRIMARY KEY (\`id\`),\n',
  '  KEY \`idx_orders_customer\` (\`customer_id\`),\n',
  '  KEY \`idx_orders_customer_created\` (\`customer_id\`,\`created_at\`)\n',
  ') ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci'
);

INSERT INTO db_table_schema_snapshots (
  resource_id, target_generation, engine, database_name, table_name,
  version_number, canonical_ddl_sha256, canonical_ddl, captured_at
)
SELECT ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', 'shop_demo', 'orders',
       1, LOWER(SHA2(@mysql_ddl_v1, 256)), @mysql_ddl_v1, UTC_TIMESTAMP(6) - INTERVAL 3 DAY
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_schema_snapshots
   WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mysql_gen
     AND database_name = 'shop_demo' AND table_name = 'orders' AND version_number = 1
);

INSERT INTO db_table_schema_snapshots (
  resource_id, target_generation, engine, database_name, table_name,
  version_number, canonical_ddl_sha256, canonical_ddl, captured_at
)
SELECT ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', 'shop_demo', 'orders',
       2, LOWER(SHA2(@mysql_ddl_v2, 256)), @mysql_ddl_v2, UTC_TIMESTAMP(6) - INTERVAL 1 DAY
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_schema_snapshots
   WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mysql_gen
     AND database_name = 'shop_demo' AND table_name = 'orders' AND version_number = 2
);

SET @pg_ddl_v1 := CONCAT(
  'CREATE TABLE "public"."orders" (\n',
  '  "id" bigint NOT NULL,\n',
  '  "customer_id" bigint NOT NULL,\n',
  '  "status" text NOT NULL,\n',
  '  "created_at" timestamp with time zone NOT NULL DEFAULT now(),\n',
  '  PRIMARY KEY ("id")\n',
  ')'
);
SET @pg_ddl_v2 := CONCAT(
  'CREATE TABLE "public"."orders" (\n',
  '  "id" bigint NOT NULL,\n',
  '  "customer_id" bigint NOT NULL,\n',
  '  "status" text NOT NULL,\n',
  '  "discount_cents" bigint NOT NULL DEFAULT 0,\n',
  '  "created_at" timestamp with time zone NOT NULL DEFAULT now(),\n',
  '  PRIMARY KEY ("id")\n',
  ')\n',
  'CREATE INDEX "idx_orders_status_created" ON "public"."orders" ("status", "created_at")'
);

INSERT INTO db_table_schema_snapshots (
  resource_id, target_generation, engine, database_name, table_name,
  version_number, canonical_ddl_sha256, canonical_ddl, captured_at
)
SELECT ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', 'public', 'orders',
       1, LOWER(SHA2(@pg_ddl_v1, 256)), @pg_ddl_v1, UTC_TIMESTAMP(6) - INTERVAL 3 DAY
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_schema_snapshots
   WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg_gen
     AND database_name = 'public' AND table_name = 'orders' AND version_number = 1
);

INSERT INTO db_table_schema_snapshots (
  resource_id, target_generation, engine, database_name, table_name,
  version_number, canonical_ddl_sha256, canonical_ddl, captured_at
)
SELECT ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', 'public', 'orders',
       2, LOWER(SHA2(@pg_ddl_v2, 256)), @pg_ddl_v2, UTC_TIMESTAMP(6) - INTERVAL 1 DAY
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM db_table_schema_snapshots
   WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg_gen
     AND database_name = 'public' AND table_name = 'orders' AND version_number = 2
);

-- 3. Multi-day Historical (-4d, -3d, -2d, -26h) + Current (-10m) Health Profile snapshots anchored to real live total storage
INSERT INTO db_health_profile_snapshots (
  resource_id, target_generation, engine, captured_at, capability_status,
  overall_score, grade, policy_scope_key, policy_version,
  total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold, profile_json
)
SELECT * FROM (
  SELECT
    ${RES_MYSQL_SHOP} AS resource_id, @mysql_gen AS target_generation, 'mysql' AS engine,
    UTC_TIMESTAMP(6) - INTERVAL 4 DAY AS captured_at, 'available' AS capability_status,
    82 AS overall_score, 'B' AS grade, 'default' AS policy_scope_key, 1 AS policy_version,
    @mt_t4 AS total_storage_bytes, @mt_growth AS estimated_daily_growth_bytes, @mt_runway_d4 AS days_until_capacity_threshold,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 88, 'weight', 20, 'deduction', 12, 'status', 'available', 'summary', 'Baseline schema checks healthy.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', '1 redundant index reducing dimension score by 10.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', 'Low table fragmentation.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 85, 'weight', 20, 'deduction', 15, 'status', 'available', 'summary', 'Steady storage growth observed.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 55, 'weight', 20, 'deduction', 45, 'status', 'available', 'summary', 'Mild lock contention observed.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'auto_increment_saturation', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @mt_t4,
        'thresholdBytes', @mt_threshold,
        'estimatedDailyGrowthBytes', @mt_growth,
        'daysUntilThreshold', @mt_runway_d4,
        'sampleCount', 1,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t4, 'dataBytes', @mt_d4, 'indexBytes', @mt_i4)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 14, 'quietHourUtc', 3),
      'criticalFindings', 0,
      'warningFindings', 2
    ) AS profile_json
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 3 DAY, 'available',
    80, 'B', 'default', 1,
    @mt_t3, @mt_growth, @mt_runway_d3,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 86, 'weight', 20, 'deduction', 14, 'status', 'available', 'summary', 'Baseline schema checks healthy.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', '1 redundant index reducing dimension score by 10.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', 'Low table fragmentation.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 84, 'weight', 20, 'deduction', 16, 'status', 'available', 'summary', 'Steady storage growth observed.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 50, 'weight', 20, 'deduction', 50, 'status', 'available', 'summary', 'Intermittent lock contention observed.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'auto_increment_saturation', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @mt_t3,
        'thresholdBytes', @mt_threshold,
        'estimatedDailyGrowthBytes', @mt_growth,
        'daysUntilThreshold', @mt_runway_d3,
        'sampleCount', 2,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t4, 'dataBytes', @mt_d4, 'indexBytes', @mt_i4),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t3, 'dataBytes', @mt_d3, 'indexBytes', @mt_i3)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 14, 'quietHourUtc', 3),
      'criticalFindings', 0,
      'warningFindings', 2
    )
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 2 DAY, 'available',
    78, 'C', 'default', 1,
    @mt_t2, @mt_growth, @mt_runway_d2,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 85, 'weight', 20, 'deduction', 15, 'status', 'available', 'summary', '1 actionable finding(s) reducing dimension score by 15.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', '1 redundant index reducing dimension score by 10.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 89, 'weight', 20, 'deduction', 11, 'status', 'available', 'summary', 'Moderate table fragmentation.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 82, 'weight', 20, 'deduction', 18, 'status', 'available', 'summary', 'Storage runway within warning band.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 44, 'weight', 20, 'deduction', 56, 'status', 'available', 'summary', 'Lock waits increasing under peak load.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'auto_increment_saturation', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @mt_t2,
        'thresholdBytes', @mt_threshold,
        'estimatedDailyGrowthBytes', @mt_growth,
        'daysUntilThreshold', @mt_runway_d2,
        'sampleCount', 3,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t4, 'dataBytes', @mt_d4, 'indexBytes', @mt_i4),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t3, 'dataBytes', @mt_d3, 'indexBytes', @mt_i3),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 2 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t2, 'dataBytes', @mt_d2, 'indexBytes', @mt_i2)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 14, 'quietHourUtc', 3),
      'criticalFindings', 1,
      'warningFindings', 2
    )
  UNION ALL
  SELECT
    ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql',
    UTC_TIMESTAMP(6) - INTERVAL 26 HOUR, 'available',
    76, 'C', 'default', 1,
    @mt_t1, @mt_growth, @mt_runway_d1,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 85, 'weight', 20, 'deduction', 15, 'status', 'available', 'summary', '1 actionable finding(s) reducing dimension score by 15.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', '1 redundant index reducing dimension score by 10.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 88, 'weight', 20, 'deduction', 12, 'status', 'available', 'summary', 'Moderate table fragmentation.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 80, 'weight', 20, 'deduction', 20, 'status', 'available', 'summary', 'Storage runway within warning band.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 37, 'weight', 20, 'deduction', 63, 'status', 'available', 'summary', 'Recent lock contention observed.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'auto_increment_saturation', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @mt_t1,
        'thresholdBytes', @mt_threshold,
        'estimatedDailyGrowthBytes', @mt_growth,
        'daysUntilThreshold', @mt_runway_d1,
        'sampleCount', 4,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t4, 'dataBytes', @mt_d4, 'indexBytes', @mt_i4),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t3, 'dataBytes', @mt_d3, 'indexBytes', @mt_i3),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 2 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t2, 'dataBytes', @mt_d2, 'indexBytes', @mt_i2),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 26 HOUR, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t1, 'dataBytes', @mt_d1, 'indexBytes', @mt_i1)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 14, 'quietHourUtc', 3),
      'criticalFindings', 1,
      'warningFindings', 2
    )
) seed_mysql_hist
WHERE NOT EXISTS (
  SELECT 1 FROM db_health_profile_snapshots
   WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mysql_gen
     AND captured_at < UTC_TIMESTAMP(6) - INTERVAL 12 HOUR
   LIMIT 1
);

INSERT INTO db_health_profile_snapshots (
  resource_id, target_generation, engine, captured_at, capability_status,
  overall_score, grade, policy_scope_key, policy_version,
  total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold, profile_json
)
SELECT
  ${RES_MYSQL_SHOP}, @mysql_gen, 'mysql', UTC_TIMESTAMP(6) - INTERVAL 10 MINUTE, 'available',
  64, 'D', 'default', 1,
  @mt_t0, @mt_growth, @mt_runway_d0,
  JSON_OBJECT(
    'dimensions', JSON_ARRAY(
      JSON_OBJECT('key', 'schema_design', 'score', 70, 'weight', 20, 'deduction', 30, 'status', 'available', 'summary', '1 table without PRIMARY KEY and auto-increment headroom warning.'),
      JSON_OBJECT('key', 'index_hygiene', 'score', 80, 'weight', 20, 'deduction', 20, 'status', 'available', 'summary', 'Redundant prefix-covered index idx_orders_customer on shop_demo.orders.'),
      JSON_OBJECT('key', 'storage_bloat', 'score', 75, 'weight', 20, 'deduction', 25, 'status', 'available', 'summary', 'Elevated fragmentation on shop_demo.orders.'),
      JSON_OBJECT('key', 'capacity_runway', 'score', 65, 'weight', 20, 'deduction', 35, 'status', 'available', 'summary', CONCAT('Projected storage reaches threshold in ', @mt_runway_d0, ' days.')),
      JSON_OBJECT('key', 'runtime_stability', 'score', 30, 'weight', 20, 'deduction', 70, 'status', 'available', 'summary', 'Write-storm lock waits and replication lag elevated.')
    ),
    'checks', JSON_ARRAY(
      JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'auto_increment_saturation', 'status', 'available', 'reason', NULL)
    ),
    'findings', JSON_ARRAY(
      JSON_OBJECT(
        'id', 'missing_primary_key:shop_demo.audit_scratch',
        'code', 'missing_primary_key',
        'dimension', 'schema_design',
        'severity', 'critical',
        'deduction', 15,
        'databaseName', 'shop_demo',
        'tableName', 'audit_scratch',
        'objectName', NULL,
        'title', 'Table without primary key',
        'summary', 'shop_demo.audit_scratch lacks a PRIMARY KEY, risking replication row-lookup stalls and online DDL incompatibility.',
        'metrics', JSON_OBJECT(),
        'actionHint', JSON_OBJECT(
          'kind', 'draft_ddl_change',
          'label', 'Draft Primary Key DDL',
          'href', CONCAT('/changes?create=1&resourceId=', ${RES_MYSQL_SHOP}, '&changeType=database_ddl'),
          'lifecycleHref', CONCAT('/databases/dictionary?targetId=', ${RES_MYSQL_SHOP}, '&database=shop_demo&table=audit_scratch&panel=lifecycle'),
          'suggestedSql', 'ALTER TABLE \`shop_demo\`.\`audit_scratch\` ADD COLUMN \`id\` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY FIRST;'
        )
      ),
      JSON_OBJECT(
        'id', 'redundant_index:shop_demo.orders:idx_orders_customer',
        'code', 'redundant_index',
        'dimension', 'index_hygiene',
        'severity', 'warning',
        'deduction', 10,
        'databaseName', 'shop_demo',
        'tableName', 'orders',
        'objectName', 'idx_orders_customer',
        'title', 'Redundant prefix-covered index',
        'summary', 'Index idx_orders_customer (customer_id) on shop_demo.orders is leftmost-prefix covered by idx_orders_customer_created (customer_id, created_at).',
        'metrics', JSON_OBJECT('coveredByIndex', 'idx_orders_customer_created'),
        'actionHint', JSON_OBJECT(
          'kind', 'draft_index_change',
          'label', 'Draft Redundant Index Cleanup',
          'href', CONCAT('/changes?create=1&resourceId=', ${RES_MYSQL_SHOP}, '&changeType=database_ddl'),
          'lifecycleHref', CONCAT('/databases/dictionary?targetId=', ${RES_MYSQL_SHOP}, '&database=shop_demo&table=orders&panel=lifecycle'),
          'suggestedSql', 'ALTER TABLE \`shop_demo\`.\`orders\` DROP INDEX \`idx_orders_customer\`;'
        )
      ),
      JSON_OBJECT(
        'id', 'capacity_runway_risk:instance',
        'code', 'capacity_runway_risk',
        'dimension', 'capacity_runway',
        'severity', 'warning',
        'deduction', 20,
        'databaseName', '',
        'tableName', '',
        'objectName', NULL,
        'title', 'Capacity runway approaching threshold',
        'summary', CONCAT('Projected storage growth reaches the configured threshold in approximately ', @mt_runway_d0, ' days.'),
        'metrics', JSON_OBJECT('daysUntilThreshold', @mt_runway_d0, 'totalStorageBytes', @mt_t0, 'estimatedDailyGrowthBytes', @mt_growth),
        'actionHint', JSON_OBJECT(
          'kind', 'inspect_workload',
          'label', 'Inspect High-Write Tables',
          'href', CONCAT('/databases/', ${RES_MYSQL_SHOP}, '/diagnostics?tab=workload'),
          'lifecycleHref', NULL,
          'suggestedSql', NULL
        )
      )
    ),
    'capacityForecast', JSON_OBJECT(
      'totalStorageBytes', @mt_t0,
      'thresholdBytes', @mt_threshold,
      'estimatedDailyGrowthBytes', @mt_growth,
      'daysUntilThreshold', @mt_runway_d0,
      'sampleCount', 5,
      'status', 'available',
      'reason', NULL,
      'series', JSON_ARRAY(
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t4, 'dataBytes', @mt_d4, 'indexBytes', @mt_i4),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t3, 'dataBytes', @mt_d3, 'indexBytes', @mt_i3),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 2 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t2, 'dataBytes', @mt_d2, 'indexBytes', @mt_i2),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 26 HOUR, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t1, 'dataBytes', @mt_d1, 'indexBytes', @mt_i1),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 10 MINUTE, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @mt_t0, 'dataBytes', @mt_d0, 'indexBytes', @mt_i0)
      )
    ),
    'workloadProfile', JSON_OBJECT(
      'status', 'available',
      'hotTables', JSON_ARRAY(
        JSON_OBJECT(
          'tableKey', 'shop_demo.orders',
          'databaseName', 'shop_demo',
          'tableName', 'orders',
          'tier', 'hot',
          'totalWrites24h', 182400,
          'totalReads24h', 412000,
          'writeRatioPct', 30.69,
          'lifecycleHref', CONCAT('/databases/dictionary?targetId=', ${RES_MYSQL_SHOP}, '&database=shop_demo&table=orders&panel=lifecycle')
        )
      ),
      'coldTables', JSON_ARRAY(),
      'diurnalUtcHours', JSON_ARRAY(
        JSON_OBJECT('hourUtc', 3, 'writeRows', 2400, 'readRows', 9500, 'sampleCount', 2),
        JSON_OBJECT('hourUtc', 14, 'writeRows', 42800, 'readRows', 98000, 'sampleCount', 2)
      ),
      'peakHourUtc', 14,
      'quietHourUtc', 3
    ),
    'criticalFindings', 1,
    'warningFindings', 2
  )
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM db_health_profile_snapshots
   WHERE resource_id = ${RES_MYSQL_SHOP} AND target_generation = @mysql_gen
     AND captured_at >= UTC_TIMESTAMP(6) - INTERVAL 12 HOUR
   LIMIT 1
);

INSERT INTO db_health_profile_snapshots (
  resource_id, target_generation, engine, captured_at, capability_status,
  overall_score, grade, policy_scope_key, policy_version,
  total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold, profile_json
)
SELECT * FROM (
  SELECT
    ${RES_PG_ANALYTICS} AS resource_id, @pg_gen AS target_generation, 'postgresql' AS engine,
    UTC_TIMESTAMP(6) - INTERVAL 4 DAY AS captured_at, 'available' AS capability_status,
    90 AS overall_score, 'A' AS grade, 'default' AS policy_scope_key, 1 AS policy_version,
    @pt_t4 AS total_storage_bytes, @pt_growth AS estimated_daily_growth_bytes, @pt_runway_d4 AS days_until_capacity_threshold,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 100, 'weight', 20, 'deduction', 0, 'status', 'available', 'summary', 'All user tables have primary keys.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', '1 unused secondary index.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 84, 'weight', 20, 'deduction', 16, 'status', 'available', 'summary', 'Dead-tuple bloat beginning to accumulate.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', 'Healthy storage headroom.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 82, 'weight', 20, 'deduction', 18, 'status', 'available', 'summary', 'Steady vacuum cadence.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'pg_xid_wraparound', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @pt_t4,
        'thresholdBytes', @pt_threshold,
        'estimatedDailyGrowthBytes', @pt_growth,
        'daysUntilThreshold', @pt_runway_d4,
        'sampleCount', 1,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t4, 'dataBytes', @pt_d4, 'indexBytes', @pt_i4)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 15, 'quietHourUtc', 4),
      'criticalFindings', 0,
      'warningFindings', 1
    ) AS profile_json
  UNION ALL
  SELECT
    ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql',
    UTC_TIMESTAMP(6) - INTERVAL 3 DAY, 'available',
    88, 'B', 'default', 1,
    @pt_t3, @pt_growth, @pt_runway_d3,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 100, 'weight', 20, 'deduction', 0, 'status', 'available', 'summary', 'All user tables have primary keys.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', '1 unused secondary index.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 80, 'weight', 20, 'deduction', 20, 'status', 'available', 'summary', 'Dead-tuple bloat climbing on public.orders.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 91, 'weight', 20, 'deduction', 9, 'status', 'available', 'summary', 'Healthy storage headroom.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 77, 'weight', 20, 'deduction', 23, 'status', 'available', 'summary', 'Autovacuum load rising.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'pg_xid_wraparound', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @pt_t3,
        'thresholdBytes', @pt_threshold,
        'estimatedDailyGrowthBytes', @pt_growth,
        'daysUntilThreshold', @pt_runway_d3,
        'sampleCount', 2,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t4, 'dataBytes', @pt_d4, 'indexBytes', @pt_i4),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t3, 'dataBytes', @pt_d3, 'indexBytes', @pt_i3)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 15, 'quietHourUtc', 4),
      'criticalFindings', 0,
      'warningFindings', 1
    )
  UNION ALL
  SELECT
    ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql',
    UTC_TIMESTAMP(6) - INTERVAL 2 DAY, 'available',
    87, 'B', 'default', 1,
    @pt_t2, @pt_growth, @pt_runway_d2,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 100, 'weight', 20, 'deduction', 0, 'status', 'available', 'summary', 'All user tables have primary keys.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', '1 unused secondary index.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 78, 'weight', 20, 'deduction', 22, 'status', 'available', 'summary', 'Dead-tuple bloat elevated on public.orders.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', 'Healthy storage headroom.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 75, 'weight', 20, 'deduction', 25, 'status', 'available', 'summary', 'Autovacuum pressure observed.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'pg_xid_wraparound', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @pt_t2,
        'thresholdBytes', @pt_threshold,
        'estimatedDailyGrowthBytes', @pt_growth,
        'daysUntilThreshold', @pt_runway_d2,
        'sampleCount', 3,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t4, 'dataBytes', @pt_d4, 'indexBytes', @pt_i4),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t3, 'dataBytes', @pt_d3, 'indexBytes', @pt_i3),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 2 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t2, 'dataBytes', @pt_d2, 'indexBytes', @pt_i2)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 15, 'quietHourUtc', 4),
      'criticalFindings', 0,
      'warningFindings', 2
    )
  UNION ALL
  SELECT
    ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql',
    UTC_TIMESTAMP(6) - INTERVAL 26 HOUR, 'available',
    86, 'B', 'default', 1,
    @pt_t1, @pt_growth, @pt_runway_d1,
    JSON_OBJECT(
      'dimensions', JSON_ARRAY(
        JSON_OBJECT('key', 'schema_design', 'score', 100, 'weight', 20, 'deduction', 0, 'status', 'available', 'summary', 'All user tables have primary keys.'),
        JSON_OBJECT('key', 'index_hygiene', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', '1 unused secondary index.'),
        JSON_OBJECT('key', 'storage_bloat', 'score', 76, 'weight', 20, 'deduction', 24, 'status', 'available', 'summary', 'Dead-tuple bloat elevated on public.orders.'),
        JSON_OBJECT('key', 'capacity_runway', 'score', 90, 'weight', 20, 'deduction', 10, 'status', 'available', 'summary', 'Healthy storage headroom.'),
        JSON_OBJECT('key', 'runtime_stability', 'score', 72, 'weight', 20, 'deduction', 28, 'status', 'available', 'summary', 'Autovacuum pressure observed.')
      ),
      'checks', JSON_ARRAY(
        JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
        JSON_OBJECT('checkKey', 'pg_xid_wraparound', 'status', 'available', 'reason', NULL)
      ),
      'findings', JSON_ARRAY(),
      'capacityForecast', JSON_OBJECT(
        'totalStorageBytes', @pt_t1,
        'thresholdBytes', @pt_threshold,
        'estimatedDailyGrowthBytes', @pt_growth,
        'daysUntilThreshold', @pt_runway_d1,
        'sampleCount', 4,
        'status', 'available',
        'reason', NULL,
        'series', JSON_ARRAY(
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t4, 'dataBytes', @pt_d4, 'indexBytes', @pt_i4),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t3, 'dataBytes', @pt_d3, 'indexBytes', @pt_i3),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 2 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t2, 'dataBytes', @pt_d2, 'indexBytes', @pt_i2),
          JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 26 HOUR, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t1, 'dataBytes', @pt_d1, 'indexBytes', @pt_i1)
        )
      ),
      'workloadProfile', JSON_OBJECT('status', 'available', 'hotTables', JSON_ARRAY(), 'coldTables', JSON_ARRAY(), 'diurnalUtcHours', JSON_ARRAY(), 'peakHourUtc', 15, 'quietHourUtc', 4),
      'criticalFindings', 0,
      'warningFindings', 2
    )
) seed_pg_hist
WHERE NOT EXISTS (
  SELECT 1 FROM db_health_profile_snapshots
   WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg_gen
     AND captured_at < UTC_TIMESTAMP(6) - INTERVAL 12 HOUR
   LIMIT 1
);

INSERT INTO db_health_profile_snapshots (
  resource_id, target_generation, engine, captured_at, capability_status,
  overall_score, grade, policy_scope_key, policy_version,
  total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold, profile_json
)
SELECT
  ${RES_PG_ANALYTICS}, @pg_gen, 'postgresql', UTC_TIMESTAMP(6) - INTERVAL 10 MINUTE, 'available',
  82, 'B', 'default', 1,
  @pt_t0, @pt_growth, @pt_runway_d0,
  JSON_OBJECT(
    'dimensions', JSON_ARRAY(
      JSON_OBJECT('key', 'schema_design', 'score', 100, 'weight', 20, 'deduction', 0, 'status', 'available', 'summary', 'All user tables have primary keys.'),
      JSON_OBJECT('key', 'index_hygiene', 'score', 92, 'weight', 20, 'deduction', 8, 'status', 'available', 'summary', '1 unused secondary index.'),
      JSON_OBJECT('key', 'storage_bloat', 'score', 75, 'weight', 20, 'deduction', 25, 'status', 'available', 'summary', 'Dead-tuple bloat elevated on public.orders.'),
      JSON_OBJECT('key', 'capacity_runway', 'score', 85, 'weight', 20, 'deduction', 15, 'status', 'available', 'summary', CONCAT('Projected runway ', @pt_runway_d0, ' days.')),
      JSON_OBJECT('key', 'runtime_stability', 'score', 58, 'weight', 20, 'deduction', 42, 'status', 'available', 'summary', 'Autovacuum lag observed on high-churn tables.')
    ),
    'checks', JSON_ARRAY(
      JSON_OBJECT('checkKey', 'missing_primary_key', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'table_sizes_and_bloat', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'unused_indexes', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'redundant_indexes', 'status', 'available', 'reason', NULL),
      JSON_OBJECT('checkKey', 'pg_xid_wraparound', 'status', 'available', 'reason', NULL)
    ),
    'findings', JSON_ARRAY(
      JSON_OBJECT(
        'id', 'table_bloat_fragmentation:public.orders',
        'code', 'table_bloat_fragmentation',
        'dimension', 'storage_bloat',
        'severity', 'warning',
        'deduction', 12,
        'databaseName', 'public',
        'tableName', 'orders',
        'objectName', NULL,
        'title', 'High table bloat / fragmentation',
        'summary', CONCAT('public.orders shows ', @po_b0, '% dead-tuple bloat; inspect PG Maintenance Advisor for VACUUM/pg_repack.'),
        'metrics', JSON_OBJECT('bloatRatioPct', @po_b0, 'totalBytes', @po_tot0),
        'actionHint', JSON_OBJECT(
          'kind', 'open_pg_advisor',
          'label', 'Open PG Maintenance Advisor',
          'href', CONCAT('/databases/', ${RES_PG_ANALYTICS}, '/diagnostics?tab=pgMaintenance'),
          'lifecycleHref', CONCAT('/databases/dictionary?targetId=', ${RES_PG_ANALYTICS}, '&database=public&table=orders&panel=lifecycle'),
          'suggestedSql', NULL
        )
      )
    ),
    'capacityForecast', JSON_OBJECT(
      'totalStorageBytes', @pt_t0,
      'thresholdBytes', @pt_threshold,
      'estimatedDailyGrowthBytes', @pt_growth,
      'daysUntilThreshold', @pt_runway_d0,
      'sampleCount', 5,
      'status', 'available',
      'reason', NULL,
      'series', JSON_ARRAY(
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 4 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t4, 'dataBytes', @pt_d4, 'indexBytes', @pt_i4),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 3 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t3, 'dataBytes', @pt_d3, 'indexBytes', @pt_i3),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 2 DAY, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t2, 'dataBytes', @pt_d2, 'indexBytes', @pt_i2),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 26 HOUR, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t1, 'dataBytes', @pt_d1, 'indexBytes', @pt_i1),
        JSON_OBJECT('capturedAt', DATE_FORMAT(UTC_TIMESTAMP() - INTERVAL 10 MINUTE, '%Y-%m-%dT%H:%i:%sZ'), 'totalBytes', @pt_t0, 'dataBytes', @pt_d0, 'indexBytes', @pt_i0)
      )
    ),
    'workloadProfile', JSON_OBJECT(
      'status', 'available',
      'hotTables', JSON_ARRAY(
        JSON_OBJECT(
          'tableKey', 'public.orders',
          'databaseName', 'public',
          'tableName', 'orders',
          'tier', 'hot',
          'totalWrites24h', 64200,
          'totalReads24h', 190000,
          'writeRatioPct', 25.26,
          'lifecycleHref', CONCAT('/databases/dictionary?targetId=', ${RES_PG_ANALYTICS}, '&database=public&table=orders&panel=lifecycle')
        )
      ),
      'coldTables', JSON_ARRAY(),
      'diurnalUtcHours', JSON_ARRAY(
        JSON_OBJECT('hourUtc', 4, 'writeRows', 1100, 'readRows', 4200, 'sampleCount', 2),
        JSON_OBJECT('hourUtc', 15, 'writeRows', 19400, 'readRows', 52000, 'sampleCount', 2)
      ),
      'peakHourUtc', 15,
      'quietHourUtc', 4
    ),
    'criticalFindings', 0,
    'warningFindings', 1
  )
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM db_health_profile_snapshots
   WHERE resource_id = ${RES_PG_ANALYTICS} AND target_generation = @pg_gen
     AND captured_at >= UTC_TIMESTAMP(6) - INTERVAL 12 HOUR
   LIMIT 1
);
SQL
# END v1.22.0 Health Profile & Table Lifecycle SQL

# BEGIN v1.22.1 Health Lifecycle Verification Helpers
verify_health_profile_payload() {
  local label="$1"
  local seeded_this_run="$2"
  SEEDED_THIS_RUN="${seeded_this_run}" TARGET_LABEL="${label}" python3 -c '
import json, os, sys
d = json.load(sys.stdin)
label = os.environ["TARGET_LABEL"]
seeded = os.environ.get("SEEDED_THIS_RUN") == "1"
assert "error" not in d, f"{label}: unexpected error payload: {d}"
assert d.get("overallScore") is not None and d.get("grade") in ("A", "B", "C", "D", "F"), f"{label}: unexpected score/grade: {d}"
dims = d.get("dimensions")
assert isinstance(dims, list) and len(dims) == 5, f"{label}: expected 5 dimensions: {d}"
cf = d.get("capacityForecast")
assert isinstance(cf, dict), f"{label}: missing capacityForecast: {d}"
series = cf.get("series")
assert isinstance(series, list), f"{label}: malformed capacityForecast.series: {cf}"
total_bytes = cf.get("totalStorageBytes")
threshold_bytes = cf.get("thresholdBytes")
growth = cf.get("estimatedDailyGrowthBytes")
runway = cf.get("daysUntilThreshold")
assert total_bytes is None or (isinstance(total_bytes, int) and not isinstance(total_bytes, bool) and total_bytes >= 0), f"{label}: invalid totalStorageBytes: {cf}"
assert growth is None or (isinstance(growth, int) and not isinstance(growth, bool)), f"{label}: invalid estimatedDailyGrowthBytes: {cf}"
assert runway is None or (isinstance(runway, int) and not isinstance(runway, bool) and runway >= 0), f"{label}: invalid daysUntilThreshold: {cf}"
if total_bytes is not None:
    for f in d.get("findings") or []:
        fid = f.get("id")
        metrics = f.get("metrics") or {}
        tb = metrics.get("totalBytes")
        if isinstance(tb, (int, float)) and not isinstance(tb, bool):
            assert tb <= total_bytes, f"{label}: finding {fid} totalBytes ({tb}) exceeds capacityForecast.totalStorageBytes ({total_bytes})"
if seeded:
    assert total_bytes is not None and total_bytes > 0, f"{label}: expected positive totalStorageBytes on fresh seed: {cf}"
    assert growth is not None and growth > 0, f"{label}: expected positive daily growth on fresh seed: {cf}"
    assert runway is not None and runway > 0, f"{label}: expected positive daysUntilThreshold on fresh seed: {cf}"
else:
    if growth is None or growth <= 0:
        assert runway is None, f"{label}: non-positive/missing growth must leave daysUntilThreshold null: {cf}"
    elif total_bytes is not None and threshold_bytes is not None and total_bytes < threshold_bytes:
        assert runway is not None and runway >= 0, f"{label}: positive growth below threshold must report daysUntilThreshold: {cf}"
    elif total_bytes is not None and threshold_bytes is not None and total_bytes >= threshold_bytes:
        assert runway is None, f"{label}: totalStorageBytes >= thresholdBytes must leave daysUntilThreshold null: {cf}"
'
}

verify_table_lifecycle_payload() {
  local label="$1"
  local seeded_this_run="$2"
  SEEDED_THIS_RUN="${seeded_this_run}" TARGET_LABEL="${label}" python3 -c '
import json, os, sys
d = json.load(sys.stdin)
label = os.environ["TARGET_LABEL"]
seeded = os.environ.get("SEEDED_THIS_RUN") == "1"
assert "error" not in d, f"{label}: unexpected error payload: {d}"
vers = d.get("schemaVersions")
assert isinstance(vers, list) and len(vers) >= 2, f"{label}: expected >= 2 canonical DDL versions: {d}"
if seeded:
    assert vers[0].get("addedLines", 0) >= 1, f"{label}: expected non-empty adjacent DDL diff on latest version: {vers[0]}"
ss = d.get("storageSummary")
assert isinstance(ss, dict), f"{label}: missing storageSummary: {d}"
series = ss.get("series")
assert isinstance(series, list), f"{label}: malformed storageSummary.series: {ss}"
growth = ss.get("estimatedDailyGrowthBytes")
assert growth is None or (isinstance(growth, int) and not isinstance(growth, bool)), f"{label}: invalid table estimatedDailyGrowthBytes: {ss}"
if seeded:
    assert len(series) >= 3, f"{label}: expected multi-day size curve on fresh seed: {ss}"
    assert growth is not None and growth > 0, f"{label}: expected positive table daily growth on fresh seed: {ss}"
else:
    if len(series) < 2:
        assert growth is None, f"{label}: fewer than 2 size points must leave estimatedDailyGrowthBytes null: {ss}"
'
}
# END v1.22.1 Health Lifecycle Verification Helpers

# Verify live v1.22.1 Health Profile, Fleet Summary, Table Lifecycle & Digest APIs
api_expect "200" GET "/databases/health-summary"
printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert "error" not in d, "unexpected health-summary error: {}".format(d)
assert d.get("counts", {}).get("total", 0) >= 2, "expected >= 2 targets in health-summary: {}".format(d)
'
api_expect "200" GET "/databases/${RES_MYSQL_SHOP}/health-profile"
printf '%s' "${API_RESP_BODY}" | verify_health_profile_payload "shop-demo-mysql" "${MYSQL_HP_SEEDED_THIS_RUN}"
api_expect "200" GET "/databases/${RES_PG_ANALYTICS}/health-profile"
printf '%s' "${API_RESP_BODY}" | verify_health_profile_payload "analytics-demo-pg16" "${PG_HP_SEEDED_THIS_RUN}"
api_expect "200" GET "/databases/${RES_MYSQL_SHOP}/tables/lifecycle?database=shop_demo&table=orders&days=30"
printf '%s' "${API_RESP_BODY}" | verify_table_lifecycle_payload "shop-demo-mysql(shop_demo.orders)" "${MYSQL_SZ_SEEDED_THIS_RUN}"
api_expect "200" GET "/databases/${RES_PG_ANALYTICS}/tables/lifecycle?database=public&table=orders&days=30"
printf '%s' "${API_RESP_BODY}" | verify_table_lifecycle_payload "analytics-demo-pg16(public.orders)" "${PG_SZ_SEEDED_THIS_RUN}"
api_expect "200" GET "/ops/db-health-digest/preview"
printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("healthProfileSummary", {}).get("scoredTargets", 0) >= 2, "expected scoredTargets >= 2 in digest: {}".format(d)
'

# Built-in HA schedules
api_expect "200,201,409" POST /ops/schedules '{"name":"Demo DB Diagnostics Sweep","description":"Periodic snapshot collection across demo MySQL & PostgreSQL targets","jobKind":"db_diagnostics_sweep","cronExpr":"*/15 * * * *","timezone":"UTC","enabled":true,"isGlobal":true,"configJson":{}}'
api_expect "200,201,409" POST /ops/schedules '{"name":"Demo Daily DB Health Digest","description":"Daily summary of DB health, slow queries, open incidents, and pending approvals","jobKind":"db_health_digest","cronExpr":"0 9 * * *","timezone":"UTC","enabled":true,"isGlobal":true,"configJson":{"topLimit":5}}'

# Demo Team & On-Call Schedule
api_expect "200,201,409" POST /admin/teams '{"slug":"platform-core","name":"Platform Core","description":"Demo SRE & DBA on-call team"}'
if [ "${API_RESP_STATUS}" = "200" ] || [ "${API_RESP_STATUS}" = "201" ]; then
  TEAM_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
else
  api_expect "200" GET /teams
  TEAM_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(t["id"]) for t in items if t.get("slug")=="platform-core"), ""))')"
fi
if [ -z "${TEAM_ID}" ]; then
  echo "Error: unable to resolve demo team ID for platform-core." >&2
  exit 1
fi
api_expect "200,201" PUT "/admin/teams/${TEAM_ID}/members/${ADMIN_USER_ID}" '{"role":"lead"}'
api_expect "200,201" PUT "/admin/teams/${TEAM_ID}/members/${DEV_USER_ID}" '{"role":"member"}'

api_expect "200" GET "/oncall/schedules?teamId=${TEAM_ID}"
EXISTING_ONCALL="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(s["id"]) for s in items if s.get("name")=="Platform Primary On-Call"), ""))')"
if [ -z "${EXISTING_ONCALL}" ]; then
  ONCALL_START_DATE="$(python3 -c 'import datetime; print((datetime.datetime.now(datetime.timezone.utc)-datetime.timedelta(days=1)).strftime("%Y-%m-%d"))')"
  api_expect "200,201" POST /oncall/schedules "{\"teamId\":${TEAM_ID},\"name\":\"Platform Primary On-Call\",\"timezone\":\"UTC\",\"rotationStartDate\":\"${ONCALL_START_DATE}\",\"handoffTime\":\"09:00\",\"shiftLengthDays\":7,\"active\":true,\"memberUserIds\":[${ADMIN_USER_ID},${DEV_USER_ID}]}"
fi

# v1.23.0 Demo Fixtures: Multi-Stage Approval Workflows, Upcoming Maintenance Window & Persisted Pre-Flight Report
log "Seeding v1.23.0 Approval Workflow Policies, Upcoming Maintenance Window & Change Pre-Flight Snapshot..."
api_expect "200,201,409" POST /admin/approval-workflows "$(python3 -c 'import json,sys; print(json.dumps({
  "name": "Production & Staging DDL Two-Stage Review",
  "description": "Stage 1 Platform Core Team Lead review followed by Stage 2 distinct DBA/Admin sign-off",
  "ticketKind": "change_request",
  "enabled": True,
  "priority": 100,
  "environmentTier": "staging",
  "minRiskLevel": "medium",
  "changeType": "database_ddl",
  "autoApprove": False,
  "stages": [
    {"stageOrder": 1, "label": "Team Lead Review", "approverKind": "team_lead", "approverTeamId": int(sys.argv[1]), "allowAdminFallback": True, "requireDistinctApprover": True},
    {"stageOrder": 2, "label": "DBA / Admin Final Sign-Off", "approverKind": "admin", "allowAdminFallback": True, "requireDistinctApprover": True}
  ]
}))' "${TEAM_ID}")"
api_expect "200,201,409" POST /admin/approval-workflows '{"name":"Development Low-Risk Auto-Approve (Template)","description":"Disabled example policy demonstrating safe non-production low-risk auto-approval","ticketKind":"change_request","enabled":false,"priority":200,"environmentTier":"development","minRiskLevel":"low","autoApprove":true,"stages":[]}'

api_expect "200" GET "/governance-windows?windowKind=maintenance_window"
EXISTING_MAINT_WIN="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import datetime,json,sys
now = datetime.datetime.now(datetime.timezone.utc)
items = json.load(sys.stdin).get("items", [])
found = ""
for w in items:
    if w.get("name") != "Demo Upcoming Maintenance Window" or w.get("cancelledAt"):
        continue
    ends_raw = w.get("endsAt") or ""
    if not ends_raw:
        continue
    try:
        ends_at = datetime.datetime.fromisoformat(ends_raw.replace("Z", "+00:00"))
    except ValueError:
        continue
    if ends_at.tzinfo is None:
        ends_at = ends_at.replace(tzinfo=datetime.timezone.utc)
    if ends_at > now:
        found = str(w["id"])
        break
print(found)')"
if [ -z "${EXISTING_MAINT_WIN}" ]; then
  MAINT_WIN_PAYLOAD="$(python3 -c 'import datetime,json
now = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)
print(json.dumps({
  "windowKind": "maintenance_window",
  "name": "Demo Upcoming Maintenance Window",
  "reason": "Scheduled database maintenance window for trying v1.23.0 auto-execution",
  "startsAt": (now + datetime.timedelta(hours=2)).strftime("%Y-%m-%dT%H:%M:%SZ"),
  "endsAt": (now + datetime.timedelta(hours=26)).strftime("%Y-%m-%dT%H:%M:%SZ"),
  "suppressAlerts": False
}))')"
  api_expect "200,201" POST /governance-windows "${MAINT_WIN_PAYLOAD}"
fi

PREFLIGHT_CHANGE_ID="${DEMO_DDL_CHANGE_ID}"
api_expect "200" GET "/changes?q=CHG-000005"
CHG5_ID="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(c["id"]) for c in items if c.get("changeKey")=="CHG-000005"), ""))')"
if [ -n "${CHG5_ID}" ]; then
  PREFLIGHT_CHANGE_ID="${CHG5_ID}"
fi
if [ -n "${PREFLIGHT_CHANGE_ID}" ]; then
  api_expect "200" GET "/changes/${PREFLIGHT_CHANGE_ID}/preflight/history?limit=5"
  EXISTING_PF_COUNT="$(printf '%s' "${API_RESP_BODY}" | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("items", [])))')"
  if [ "${EXISTING_PF_COUNT}" = "0" ]; then
    api_expect "200,201" POST "/changes/${PREFLIGHT_CHANGE_ID}/preflight" '{}'
  fi
  api_expect "200" GET "/changes/${PREFLIGHT_CHANGE_ID}/preflight"
  printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert len(d.get("checks", [])) == 8, f"expected 8 preflight checks, got {d}"
assert d.get("verdict") in ("green", "yellow", "red", "gray"), f"invalid preflight verdict: {d}"
'
fi
api_expect "200" GET "/admin/approval-workflows"
printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
assert any(p.get("name") == "Production & Staging DDL Two-Stage Review" for p in items), "missing seeded v1.23.0 approval workflow policy"
'

# ------------------------------------------------------------------------------
# 6. Verify final seeded workspace state before declaring Ready
# ------------------------------------------------------------------------------
log "Verifying final seeded workspace counts via GET /admin/onboarding/summary..."
api_expect "200" GET /admin/onboarding/summary
printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assets = d.get("assets", {})
integrations = d.get("integrations", {})
checks = [
    ("assets.totalActiveResources", assets.get("totalActiveResources", 0), 10),
    ("assets.activeDatabaseInstances", assets.get("activeDatabaseInstances", 0), 7),
    ("assets.readySqlQueryTargets", assets.get("readySqlQueryTargets", 0), 4),
    ("assets.managedWorkbookEngines", assets.get("managedWorkbookEngines", 0), 3),
    ("assets.enabledDiagnosticTargets", assets.get("enabledDiagnosticTargets", 0), 2),
    ("integrations.activeSchedules", integrations.get("activeSchedules", 0), 2),
]
failed = [f"{k}={got} (< {want})" for k, got, want in checks if got < want]
if failed:
    sys.exit("Seed verification failed: " + ", ".join(failed))
'

for target_spec in "${RES_MYSQL_SHOP}:" "${RES_PG_ANALYTICS}:analytics_demo" "${RES_TIDB_LEDGER}:"; do
  target_id="${target_spec%%:*}"
  target_db="${target_spec#*:}"
  stmt_path="/query-targets/${target_id}/saved-statements"
  if [ -n "${target_db}" ]; then
    stmt_path="${stmt_path}?database=${target_db}"
  fi
  api_expect "200" GET "${stmt_path}"
  printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
if not any(s.get("scope") == "shared_template" for s in items):
    sys.exit(f"missing shared_template saved statement for target {sys.argv[1]}")
' "${target_id}"
done

api_expect "200" GET "/oncall/schedules?teamId=${TEAM_ID}"
printf '%s' "${API_RESP_BODY}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
if not any(s.get("name") == "Platform Primary On-Call" for s in items):
    sys.exit("missing Platform Primary On-Call schedule after seed")
'

cat <<SUMMARY

================================================================================
 ControlHub v1.25.2 — 6-Engine Local Playground Ready! (DEMO ONLY)
================================================================================
 Console URL:   http://localhost:${CONTROLHUB_PORT}
 Admin login:   ${ADMIN_EMAIL}  /  ${ADMIN_PASSWORD}
 Dev login:     ${DEV_EMAIL}    /  ${DEV_PASSWORD}

 Live Seeded Targets (7):
   1. Shop Demo MySQL              (MySQL 8.0, shop_demo, Diagnostics + PII)
   2. Shop Demo MySQL Staging      (MySQL 8.0, shop_demo_staging, Schema Diff drift)
   3. Analytics Demo PG 16         (PostgreSQL 16, pg_stat_statements, ${PG_BLOAT_PCT}% bloat, repackEligible=${PG_REPACK_ELIGIBLE})
   4. Ledger Demo TiDB 8.5         (TiDB 8.5 unistore, ledger_demo)
   5. Cache Demo Redis 8           (Redis 8.10.3 TLS + ACL ch_ro)
   6. Catalog Demo MongoDB 8       (MongoDB 8.0.38 TLS + indexed collections)
   7. Telemetry Demo ClickHouse 26 (ClickHouse 26.8 TLS 9440 + budgeted ch_ro)

 Tear down (from deploy/demo):
   docker compose down -v && rm -rf .demo-state
================================================================================
SUMMARY
