# ControlHub Single-Binary Linux VM Packaging (`systemd`)

Hardened single-binary Linux deployment for operators running ControlHub directly on bare metal or VMs with MySQL 8.0+ and a TLS reverse proxy (Caddy or Nginx) — **zero containers and zero Kubernetes required**.

---

## 1. Download & Verify the Release Binary

Download the `linux_amd64` or `linux_arm64` release tarball and `SHA256SUMS.txt` from [GitHub Releases](https://github.com/Fanduzi/ControlHub-Backend/releases), verify checksums and SLSA provenance, and install `/usr/local/bin/controlhub`:

```bash
VERSION="v1.22.0"
ARCH="amd64" # or arm64

sha256sum -c SHA256SUMS.txt --ignore-missing
gh attestation verify "controlhub_${VERSION}_linux_${ARCH}.tar.gz" \
  --repo Fanduzi/ControlHub-Backend

tar -xzf "controlhub_${VERSION}_linux_${ARCH}.tar.gz" controlhub
sudo install -o root -g root -m 0755 controlhub /usr/local/bin/controlhub
/usr/local/bin/controlhub version
```

---

## 2. Create Dedicated Unprivileged System User & Directories

```bash
sudo useradd --system --home-dir /var/lib/controlhub --shell /usr/sbin/nologin controlhub
sudo install -d -o controlhub -g controlhub -m 0750 /etc/controlhub /var/lib/controlhub
```

---

## 3. Provision MySQL 8.0+ Database & User

```sql
CREATE DATABASE controlhub CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
CREATE USER 'controlhub'@'127.0.0.1' IDENTIFIED BY '<strong-mysql-password>';
GRANT ALL PRIVILEGES ON controlhub.* TO 'controlhub'@'127.0.0.1';
FLUSH PRIVILEGES;
```

> If MySQL binary logging is enabled, set `log_bin_trust_function_creators = 1` in `my.cnf` (or apply migrations using a DBA user) so embedded Goose migrations that create guarded `Down` stored procedures succeed cleanly.

---

## 4. Generate `0600` Secrets & Unit File (`controlhub init`)

```bash
TMP_INIT="$(mktemp -d)"
/usr/local/bin/controlhub init \
  --mode systemd \
  --out "$TMP_INIT" \
  --console-origin https://controlhub.example.com \
  --dsn 'controlhub:<strong-mysql-password>@tcp(127.0.0.1:3306)/controlhub?parseTime=true&charset=utf8mb4'

sudo install -o controlhub -g controlhub -m 0600 "$TMP_INIT/controlhub.env" /etc/controlhub/controlhub.env
sudo install -o root -g root -m 0644 "$TMP_INIT/controlhub.service" /etc/systemd/system/controlhub.service
rm -rf "$TMP_INIT"
```

> Back up `/etc/controlhub/controlhub.env` securely offline (especially `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`). `controlhub init` writes `DATABASE_DSN='...'` single-quoted (and rejects `'` in `--dsn`) so both `systemd` `EnvironmentFile=` and POSIX `sh` sourcing (`set -a && . /etc/controlhub/controlhub.env && set +a`) parse safely without shell syntax errors or expansion.

---

## 5. Run Explicit Migrations, Bootstrap Admin & Start Service

ControlHub never auto-migrates on boot. Run migrations and bootstrap the first admin explicitly as the `controlhub` user:

```bash
# 1. Apply embedded SQL migrations
sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub migrate up'

# 2. Bootstrap the first administrator (password never stored on disk)
sudo -u controlhub sh -c '
  set -a && . /etc/controlhub/controlhub.env && set +a
  BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
  BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  /usr/local/bin/controlhub bootstrap-admin
'

# 3. Verify all 10 preflight checks pass
sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub doctor --json'

# 4. Enable and start systemd service
sudo systemctl daemon-reload
sudo systemctl enable --now controlhub.service
sudo systemctl status controlhub.service
```

Put a TLS-terminating reverse proxy (Caddy or Nginx — see [docs/deployment-production.md](../../docs/deployment-production.md#2-reverse-proxy-tls-templates)) in front of `127.0.0.1:8080` matching `CONTROLHUB_BFF_CONSOLE_ORIGIN`.

---

## 6. Upgrades & Backups

### Consistent MySQL Backup

```bash
mysqldump --single-transaction --routines --triggers -u backup_user -p controlhub \
  | gzip > "/var/backups/controlhub-$(date -u +%Y%m%dT%H%M%SZ).sql.gz"
```

### Safe Single-Binary Upgrade

1. Back up MySQL and keep a copy of the prior `/usr/local/bin/controlhub` binary.
2. Verify the new release tarball (`sha256sum`, `gh attestation verify`) and install `/usr/local/bin/controlhub.new`.
3. Run explicit migrations with the new binary while the old service stays online:
   ```bash
   sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub.new migrate up'
   ```
4. Atomically swap the binary and restart (systemd waits up to `TimeoutStopSec=35s` for in-flight governed queries to drain, and `ExecStartPre=/usr/local/bin/controlhub doctor` blocks startup if config/schema is invalid):
   ```bash
   sudo mv /usr/local/bin/controlhub.new /usr/local/bin/controlhub
   sudo systemctl restart controlhub.service
   sudo journalctl -u controlhub.service -n 50 --no-pager
   ```

See [docs/upgrading.md](../../docs/upgrading.md) for vault rewrap, rollback rules, and break-glass MFA recovery (`controlhub reset-mfa`).
