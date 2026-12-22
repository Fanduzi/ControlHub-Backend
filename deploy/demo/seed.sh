#!/usr/bin/env bash
# ==============================================================================
# ControlHub v1.20.0 — 6-Engine Local Playground Bootstrap & Seeder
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
CERTS_DIR="${STATE_DIR}/certs"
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
  mkdir -p "${CERTS_DIR}" "${CH_DIR}"
  chmod 755 "${STATE_DIR}" "${CERTS_DIR}" "${CH_DIR}"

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

  if [ ! -f "${CERTS_DIR}/ca.crt" ]; then
    log "Generating ephemeral local TLS CA and service certs for Redis, MongoDB, and ClickHouse..."
    openssl req -x509 -newkey rsa:2048 -nodes \
      -keyout "${CERTS_DIR}/ca.key" \
      -out "${CERTS_DIR}/ca.crt" \
      -days 30 \
      -subj "/CN=ControlHub Local Demo CA" >/dev/null 2>&1

    for svc in demo-redis demo-mongo demo-clickhouse; do
      local ext_file="${CERTS_DIR}/${svc}.ext"
      cat > "${ext_file}" <<EOF
authorityKeyIdentifier=keyid,issuer
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth,clientAuth
subjectAltName=DNS:${svc},DNS:localhost,IP:127.0.0.1
EOF
      openssl req -newkey rsa:2048 -nodes \
        -keyout "${CERTS_DIR}/${svc}.key" \
        -out "${CERTS_DIR}/${svc}.csr" \
        -subj "/CN=${svc}" >/dev/null 2>&1
      openssl x509 -req \
        -in "${CERTS_DIR}/${svc}.csr" \
        -CA "${CERTS_DIR}/ca.crt" \
        -CAkey "${CERTS_DIR}/ca.key" \
        -CAcreateserial \
        -out "${CERTS_DIR}/${svc}.crt" \
        -days 30 \
        -extfile "${ext_file}" >/dev/null 2>&1
      rm -f "${CERTS_DIR}/${svc}.csr" "${ext_file}"
    done

    cat "${CERTS_DIR}/demo-mongo.crt" "${CERTS_DIR}/demo-mongo.key" > "${CERTS_DIR}/demo-mongo.pem"
    # Readable by container UIDs (redis/mongodb/clickhouse) inside this local-only demo.
    chmod 644 "${CERTS_DIR}"/*.crt "${CERTS_DIR}"/*.key "${CERTS_DIR}/demo-mongo.pem"
  fi

  cat > "${CH_DIR}/tls.xml" <<'EOF'
<clickhouse>
  <tcp_port_secure>9440</tcp_port_secure>
  <openSSL>
    <server>
      <certificateFile>/etc/clickhouse-server/demo-certs/demo-clickhouse.crt</certificateFile>
      <privateKeyFile>/etc/clickhouse-server/demo-certs/demo-clickhouse.key</privateKeyFile>
      <caConfig>/etc/clickhouse-server/demo-certs/ca.crt</caConfig>
      <verificationMode>none</verificationMode>
      <loadDefaultCAFile>false</loadDefaultCAFile>
      <cacheSessions>true</cacheSessions>
      <disableProtocols>sslv2,sslv3</disableProtocols>
      <preferServerCiphers>true</preferServerCiphers>
    </server>
    <client>
      <caConfig>/etc/clickhouse-server/demo-certs/ca.crt</caConfig>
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
      <allow_databases>
        <database>telemetry_demo</database>
      </allow_databases>
      <grants>
        <query>GRANT SELECT ON telemetry_demo.* TO ch_ro</query>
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
log "Starting ControlHub v1.20.0 + all 6 database engines via Docker Compose..."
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

login_token() {
  local email="$1" password="$2"
  curl -fsS -X POST "${API_URL}/auth/login" \
    -H "Content-Type: application/json" \
    -d "$(python3 -c 'import json,sys; print(json.dumps({"email":sys.argv[1],"password":sys.argv[2]}))' "$email" "$password")" \
    | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])'
}

ADMIN_TOKEN="$(login_token "${ADMIN_EMAIL}" "${ADMIN_PASSWORD}")"

api_call() {
  local method="$1" path="$2" body="${3:-}" token="${4:-$ADMIN_TOKEN}"
  if [ -n "$body" ]; then
    curl -sS -X "$method" "${API_URL}${path}" \
      -H "Authorization: Bearer ${token}" \
      -H "Content-Type: application/json" \
      -d "$body"
  else
    curl -sS -X "$method" "${API_URL}${path}" \
      -H "Authorization: Bearer ${token}"
  fi
}

# Create developer account (dev@company.local)
DEV_USER_ID="$(api_call POST /admin/users "$(python3 -c 'import json,sys; print(json.dumps({"email":sys.argv[1],"displayName":"Demo Developer","role":"editor","accessMode":"global","password":sys.argv[2]}))' "$DEV_EMAIL" "$DEV_PASSWORD")" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("id",""))')"
if [ -z "${DEV_USER_ID}" ]; then
  DEV_USER_ID="$(api_call GET "/admin/users?q=${DEV_EMAIL}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(items[0]["id"] if items else "")')"
fi
ADMIN_USER_ID="$(api_call GET "/admin/users?q=${ADMIN_EMAIL}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(items[0]["id"] if items else "1")')"
DEV_TOKEN="$(login_token "${DEV_EMAIL}" "${DEV_PASSWORD}")"
log "Operators ready: admin(id=${ADMIN_USER_ID}) and dev(id=${DEV_USER_ID})."

# ------------------------------------------------------------------------------
# 4. Seed all 6 real database engines
# ------------------------------------------------------------------------------
log "Seeding Engine 1/6: MySQL 8.0 (shop_demo + drifted shop_demo_staging)..."
compose exec -T demo-mysql mysql -uroot "-p${MYSQL_ROOT_PASS}" <<SQL
CREATE DATABASE IF NOT EXISTS shop_demo CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE DATABASE IF NOT EXISTS shop_demo_staging CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;

CREATE USER IF NOT EXISTS 'ch_ro'@'%' IDENTIFIED BY '${MYSQL_RO_PASS}';
GRANT SELECT ON shop_demo.* TO 'ch_ro'@'%';
GRANT SELECT ON shop_demo_staging.* TO 'ch_ro'@'%';

CREATE USER IF NOT EXISTS 'ch_diag_ro'@'%' IDENTIFIED BY '${MYSQL_DIAG_PASS}';
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'ch_diag_ro'@'%';
GRANT SELECT ON performance_schema.* TO 'ch_diag_ro'@'%';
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

log "Seeding Engine 2/6: PostgreSQL 16 (analytics_demo with pg_stat_statements, ~48% bloat, unused index & PII)..."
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

-- Disable autovacuum on orders so the demo consistently shows ~48.2% dead-tuple bloat
-- in PG Maintenance Advisor & pg_repack eligibility showcase.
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
    FROM generate_series(1, 10000) AS g;

    -- Create ~48.2% dead tuples via targeted updates (4,820 updated rows + 10,000 live rows)
    UPDATE public.orders
       SET status = 'settled', amount_cents = amount_cents + 100
     WHERE id <= 9300;
  END IF;
END
\$\$;

ANALYZE public.orders;
SELECT count(*) FROM public.orders WHERE region = 'us-east' AND status = 'settled';

GRANT SELECT ON ALL TABLES IN SCHEMA public TO ch_ro;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO ch_ro;
SQL

log "Seeding Engine 3/6: TiDB 8.5 unistore (ledger_demo)..."
compose exec -T demo-mysql mysql -h demo-tidb -P 4000 -uroot <<SQL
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
compose exec -T demo-redis redis-cli --tls --cacert /demo-certs/ca.crt -p 6379 -a "${REDIS_ADMIN_PASS}" --no-auth-warning <<REDIS >/dev/null
ACL SETUSER ch_ro on >${REDIS_RO_PASS} -@all +multi +exec +discard +watch +unwatch +exists +getrange +hstrlen +hget +type +ttl +lrange +hscan +sscan +zrange +slowlog|get %R~demo:*
SET demo:order:note:101 "priority-enterprise-order"
SET demo:order:note:102 "pii-masked-delivery-note"
HSET demo:order:101 status "paid" region "us-east" customer_email "alice.chen@acme.test"
EXPIRE demo:order:101 86400
DEL demo:order:events
RPUSH demo:order:events "created:101" "paid:101" "packed:101"
SADD demo:order:tags "vip" "fast-ship" "verified"
ZADD demo:order:scores 98.5 "order:101" 84.0 "order:102" 71.2 "order:103"
REDIS

log "Seeding Engine 5/6: MongoDB 8 TLS + indexed collections + mongo_ro..."
compose exec -T demo-mongo mongosh --quiet --tls --tlsCAFile /demo-certs/ca.crt \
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

if (!dbRef.getRole("controlhub_demo_find_ro")) {
  dbRef.createRole({
    role: "controlhub_demo_find_ro",
    privileges: [
      { resource: { db: "catalog_demo", collection: "products" }, actions: ["find"] },
      { resource: { db: "catalog_demo", collection: "orders" }, actions: ["find"] }
    ],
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
  service LowCardinality(String),
  route String,
  status_code UInt16,
  latency_ms UInt32,
  caller_email String
) ENGINE = MergeTree()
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
log "ClickHouse http_events UUID: ${CH_TABLE_UUID}"

# ------------------------------------------------------------------------------
# 5. Register 7 live DB targets, services, topology, Vault secrets, workbooks,
#    diagnostics, disclosure policies, dictionary notes, saved queries,
#    pending approvals, incidents, schedules & on-call via ControlHub API
# ------------------------------------------------------------------------------
ENV_JSON="$(api_call GET /environments)"
STAGING_ENV_ID="$(printf '%s' "${ENV_JSON}" | python3 -c 'import json,sys; envs=json.load(sys.stdin); print(next((e["id"] for e in envs if e.get("slug")=="staging"), envs[0]["id"]))')"
DEV_ENV_ID="$(printf '%s' "${ENV_JSON}" | python3 -c 'import json,sys; envs=json.load(sys.stdin); print(next((e["id"] for e in envs if e.get("slug")=="dev"), envs[0]["id"]))')"
OWNER_ID="$(api_call GET /owners | python3 -c 'import json,sys; owners=json.load(sys.stdin); print(owners[0]["id"])')"

ensure_resource() {
  local name="$1" env_id="$2" payload="$3"
  local existing
  existing="$(api_call GET "/resources?q=${name}&environmentId=${env_id}" | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); name=sys.argv[1]; print(next((str(i["id"]) for i in items if i.get("name")==name), ""))' "$name")"
  if [ -n "${existing}" ]; then
    echo "${existing}"
    return 0
  fi
  api_call POST /resources "$payload" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])'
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
  api_call POST "/resources/${from_id}/relations" "{\"toResourceId\":${to_id},\"relationType\":\"depends_on\"}" >/dev/null || true
done

log "Sealing encrypted Managed Vault credentials and binding SQL + Workbook engines..."
put_vault_secret() {
  local ref="$1" dsn="$2"
  api_call PUT "/admin/query-credential-secrets/${ref}" \
    "$(python3 -c 'import json,sys; print(json.dumps({"dsn":sys.argv[1]}))' "$dsn")" >/dev/null
}

put_vault_secret "DEMO_MYSQL_SHOP_RO" "ch_ro:${MYSQL_RO_PASS}@tcp(demo-mysql:3306)/shop_demo?parseTime=true&charset=utf8mb4"
put_vault_secret "DEMO_MYSQL_STAGING_RO" "ch_ro:${MYSQL_RO_PASS}@tcp(demo-mysql:3306)/shop_demo_staging?parseTime=true&charset=utf8mb4"
put_vault_secret "DEMO_PG_ANALYTICS_RO" "postgres://ch_ro:${PG_RO_PASS}@demo-postgres:5432/analytics_demo?sslmode=disable"
put_vault_secret "DEMO_TIDB_LEDGER_RO" "ch_ro:${TIDB_RO_PASS}@tcp(demo-tidb:4000)/ledger_demo?parseTime=true&charset=utf8mb4"
put_vault_secret "DEMO_REDIS_RO" "rediss://ch_ro:${REDIS_RO_PASS}@demo-redis:6379/0"
put_vault_secret "DEMO_MONGO_RO" "mongodb://mongo_ro:${MONGO_RO_PASS}@demo-mongo:27017/catalog_demo?authSource=catalog_demo"
put_vault_secret "DEMO_CLICKHOUSE_RO" "clickhouses://ch_ro:${CH_RO_PASS}@demo-clickhouse:9440/telemetry_demo"

api_call PUT "/query-targets/${RES_MYSQL_SHOP}/credential" '{"credentialRef":"DEMO_MYSQL_SHOP_RO","enabled":true,"environmentPolicy":"non_prod_only"}' >/dev/null
api_call PUT "/query-targets/${RES_MYSQL_STG}/credential" '{"credentialRef":"DEMO_MYSQL_STAGING_RO","enabled":true,"environmentPolicy":"non_prod_only"}' >/dev/null
api_call PUT "/query-targets/${RES_PG_ANALYTICS}/credential?database=analytics_demo" '{"credentialRef":"DEMO_PG_ANALYTICS_RO","enabled":true,"environmentPolicy":"non_prod_only","defaultSchema":"public"}' >/dev/null
api_call PUT "/query-targets/${RES_TIDB_LEDGER}/credential" '{"credentialRef":"DEMO_TIDB_LEDGER_RO","enabled":true,"environmentPolicy":"non_prod_only"}' >/dev/null
api_call PUT "/query-targets/${RES_REDIS_CACHE}/credential" '{"credentialRef":"DEMO_REDIS_RO","enabled":true,"environmentPolicy":"non_prod_only"}' >/dev/null
api_call PUT "/query-targets/${RES_MONGO_CATALOG}/credential" '{"credentialRef":"DEMO_MONGO_RO","enabled":true,"environmentPolicy":"non_prod_only"}' >/dev/null
api_call PUT "/query-targets/${RES_CH_TELEMETRY}/credential" '{"credentialRef":"DEMO_CLICKHOUSE_RO","enabled":true,"environmentPolicy":"non_prod_only"}' >/dev/null

# DB-managed Workbook Engine configurations (Redis 8, MongoDB 8, ClickHouse 26)
REDIS_WB_PAYLOAD="$(python3 - "${CERTS_DIR}/ca.crt" "${ADMIN_USER_ID}" "${DEV_USER_ID}" <<'PY'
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
      "demo:order:note:101": "raw_copy_allowed",
      "demo:order:note:102": "masked_no_copy"
    },
    "hashFields": {
      "demo:order:101": {
        "status": "raw_copy_allowed",
        "region": "raw_copy_allowed",
        "customer_email": "masked_no_copy"
      }
    },
    "metadataKeys": ["demo:order:101", "demo:order:note:101"],
    "listKeys": {"demo:order:events": "raw_copy_allowed"},
    "setKeys": {"demo:order:tags": "raw_copy_allowed"},
    "zsetKeys": {"demo:order:scores": "raw_copy_allowed"},
    "allowSlowlog": True
  }
}))
PY
)"
api_call PUT "/admin/workbook-engines/${RES_REDIS_CACHE}" "${REDIS_WB_PAYLOAD}" >/dev/null

MONGO_WB_PAYLOAD="$(python3 - "${CERTS_DIR}/ca.crt" "${ADMIN_USER_ID}" "${DEV_USER_ID}" <<'PY'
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
api_call PUT "/admin/workbook-engines/${RES_MONGO_CATALOG}" "${MONGO_WB_PAYLOAD}" >/dev/null

CH_WB_PAYLOAD="$(python3 - "${CERTS_DIR}/ca.crt" "${ADMIN_USER_ID}" "${DEV_USER_ID}" "${CH_TABLE_UUID}" <<'PY'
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
api_call PUT "/admin/workbook-engines/${RES_CH_TELEMETRY}" "${CH_WB_PAYLOAD}" >/dev/null

log "Configuring column-level Disclosure Policies (leaving id_card_no & ext_contact_1 unconfigured for PII Auto-Discovery)..."
add_policy() {
  api_call POST /query-disclosure-policies "$1" >/dev/null || true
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
MYSQL_DIAG_CRED_ID="$(api_call POST /admin/db-diagnostic-credentials "{\"name\":\"demo-mysql-diag-ro\",\"engine\":\"mysql\",\"credentialKind\":\"diagnostic_ro\",\"dsn\":\"ch_diag_ro:${MYSQL_DIAG_PASS}@tcp(demo-mysql:3306)/shop_demo?parseTime=true&charset=utf8mb4\"}" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("id",""))')"
if [ -n "${MYSQL_DIAG_CRED_ID}" ]; then
  api_call POST /admin/db-diagnostic-targets "{\"resourceId\":${RES_MYSQL_SHOP},\"engine\":\"mysql\",\"diagCredentialId\":${MYSQL_DIAG_CRED_ID},\"enabled\":true}" >/dev/null || true
fi
PG_DIAG_CRED_ID="$(api_call POST /admin/db-diagnostic-credentials "{\"name\":\"demo-pg-diag-ro\",\"engine\":\"postgresql\",\"credentialKind\":\"diagnostic_ro\",\"dsn\":\"postgres://ch_diag_ro:${PG_DIAG_PASS}@demo-postgres:5432/analytics_demo?sslmode=disable\"}" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("id",""))')"
if [ -n "${PG_DIAG_CRED_ID}" ]; then
  api_call POST /admin/db-diagnostic-targets "{\"resourceId\":${RES_PG_ANALYTICS},\"engine\":\"postgresql\",\"diagCredentialId\":${PG_DIAG_CRED_ID},\"enabled\":true}" >/dev/null || true
fi

log "Seeding Data Dictionary notes, Saved Queries, Pending Approvals, Incident, Schedules & On-Call..."
api_call PUT /schema-catalog/notes "{\"resourceId\":${RES_MYSQL_SHOP},\"database\":\"shop_demo\",\"table\":\"customers\",\"column\":\"ext_contact_1\",\"businessNote\":\"用户手机号备用字段 (Backup customer mobile phone — PII)\",\"tags\":[\"PII\",\"legacy\"]}" >/dev/null || true
api_call PUT /schema-catalog/notes "{\"resourceId\":${RES_PG_ANALYTICS},\"database\":\"analytics_demo\",\"schema\":\"public\",\"table\":\"orders\",\"businessNote\":\"Analytics order ledger with autovacuum paused to demonstrate PG bloat & pg_repack advisor\",\"tags\":[\"analytics\",\"bloat-demo\"]}" >/dev/null || true

api_call POST "/query-targets/${RES_MYSQL_SHOP}/saved-statements" '{"name":"Recent Paid Orders","statement":"SELECT o.order_no, c.customer_code, c.email, o.status, o.total_cents FROM orders o JOIN customers c ON c.id = o.customer_id ORDER BY o.id DESC LIMIT 20","scope":"shared"}' >/dev/null || true
api_call POST "/query-targets/${RES_PG_ANALYTICS}/saved-statements" '{"name":"Orders by Region and Status","statement":"SELECT region, status, COUNT(*) AS order_count, SUM(amount_cents) AS gross_cents FROM public.orders GROUP BY region, status ORDER BY order_count DESC","scope":"shared","database":"analytics_demo","schema":"public"}' >/dev/null || true
api_call POST "/query-targets/${RES_TIDB_LEDGER}/saved-statements" '{"name":"Ledger Account Balances","statement":"SELECT account_code, account_type, currency, balance_cents FROM accounts ORDER BY id","scope":"shared"}' >/dev/null || true

# Pending temporary disclosure reveal request submitted by dev@company.local
api_call POST /query-access-requests "{\"kind\":\"disclosure_reveal\",\"targetResourceId\":${RES_MYSQL_SHOP},\"databaseName\":\"shop_demo\",\"objectName\":\"customers\",\"columnName\":\"email\",\"reason\":\"Investigating customer billing notification mismatch in staging\",\"requestedDurationMinutes\":60}" "${DEV_TOKEN}" >/dev/null || true

# Pending SQL change request submitted by dev@company.local
CHANGE_ID="$(api_call POST /changes "{\"title\":\"Add orders.discount_cents to Shop Demo Staging\",\"description\":\"Reconcile staging schema drift discovered via ControlHub Schema Diff\",\"changeType\":\"database_ddl\",\"executionKind\":\"manual\",\"riskLevel\":\"medium\",\"resourceId\":${RES_MYSQL_STG},\"scopeEnvironmentId\":${DEV_ENV_ID},\"scopeOwnerId\":${OWNER_ID},\"rollbackPlan\":\"ALTER TABLE shop_demo_staging.orders DROP COLUMN discount_cents;\"}" "${DEV_TOKEN}" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("id",""))')"
if [ -n "${CHANGE_ID}" ]; then
  api_call POST "/changes/${CHANGE_ID}/submit" '{}' "${DEV_TOKEN}" >/dev/null || true
fi

# Demo incident for PostgreSQL bloat alert
api_call POST /incidents "{\"title\":\"Analytics Demo PG 16 orders table dead-tuple ratio at 48.2%\",\"summary\":\"Autovacuum paused on public.orders; review PG Maintenance Advisor and schedule controlled pg_repack.\",\"severity\":\"p2\",\"resourceId\":${RES_PG_ANALYTICS},\"environmentId\":${STAGING_ENV_ID}}" >/dev/null || true

# Built-in HA schedules
api_call POST /ops/schedules '{"name":"Demo DB Diagnostics Sweep","description":"Periodic snapshot collection across demo MySQL & PostgreSQL targets","jobKind":"db_diagnostics_sweep","cronExpr":"*/15 * * * *","timezone":"UTC","enabled":true,"isGlobal":true,"configJson":{}}' >/dev/null || true
api_call POST /ops/schedules '{"name":"Demo Daily DB Health Digest","description":"Daily summary of DB health, slow queries, open incidents, and pending approvals","jobKind":"db_health_digest","cronExpr":"0 9 * * *","timezone":"UTC","enabled":true,"isGlobal":true,"configJson":{"topLimit":5}}' >/dev/null || true

# Demo Team & On-Call Schedule
TEAM_ID="$(api_call POST /admin/teams '{"slug":"platform-core","name":"Platform Core","description":"Demo SRE & DBA on-call team"}' | python3 -c 'import json,sys; print(json.load(sys.stdin).get("id",""))')"
if [ -z "${TEAM_ID}" ]; then
  TEAM_ID="$(api_call GET /teams | python3 -c 'import json,sys; items=json.load(sys.stdin).get("items",[]); print(next((str(t["id"]) for t in items if t.get("slug")=="platform-core"), ""))')"
fi
if [ -n "${TEAM_ID}" ]; then
  api_call PUT "/admin/teams/${TEAM_ID}/members/${ADMIN_USER_ID}" '{"teamRole":"lead"}' >/dev/null || true
  api_call PUT "/admin/teams/${TEAM_ID}/members/${DEV_USER_ID}" '{"teamRole":"member"}' >/dev/null || true
  api_call POST /oncall/schedules "{\"teamId\":${TEAM_ID},\"name\":\"Platform Primary On-Call\",\"timezone\":\"UTC\",\"rotationStartDate\":\"2026-12-01\",\"handoffTime\":\"09:00\",\"shiftLengthDays\":7,\"active\":true,\"memberUserIds\":[${ADMIN_USER_ID},${DEV_USER_ID}]}" >/dev/null || true
fi

cat <<SUMMARY

================================================================================
 ControlHub v1.20.0 — 6-Engine Local Playground Ready! (DEMO ONLY)
================================================================================
 Console URL:   http://localhost:${CONTROLHUB_PORT}
 Admin login:   ${ADMIN_EMAIL}  /  ${ADMIN_PASSWORD}
 Dev login:     ${DEV_EMAIL}    /  ${DEV_PASSWORD}

 Live Seeded Targets (7):
   1. Shop Demo MySQL              (MySQL 8.0, shop_demo, Diagnostics + PII)
   2. Shop Demo MySQL Staging      (MySQL 8.0, shop_demo_staging, Schema Diff drift)
   3. Analytics Demo PG 16         (PostgreSQL 16, pg_stat_statements, 48.2% bloat)
   4. Ledger Demo TiDB 8.5         (TiDB 8.5 unistore, ledger_demo)
   5. Cache Demo Redis 8           (Redis 8.10.3 TLS + ACL ch_ro)
   6. Catalog Demo MongoDB 8       (MongoDB 8.0.38 TLS + indexed collections)
   7. Telemetry Demo ClickHouse 26 (ClickHouse 26.8 TLS 9440 + budgeted ch_ro)

 Tear down:
   docker compose -f deploy/demo/docker-compose.yml down -v && rm -rf deploy/demo/.demo-state
================================================================================
SUMMARY
