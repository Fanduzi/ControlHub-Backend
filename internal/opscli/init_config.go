package opscli

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/version"
)

const (
	InitModeCompose = "compose"
	InitModeSystemd = "systemd"
	InitModeEnv     = "env"

	InitEnvProduction    = "production"
	InitEnvNonProduction = "nonproduction"

	DefaultInitConsoleOrigin = "https://controlhub.example.com"
)

var DefaultInitImage = "ghcr.io/fanduzi/controlhub:" + version.Tag()

// InitUsageError marks invalid CLI flags or argument usage for `controlhub init`
// so cmd/server exits with status code 2.
type InitUsageError struct {
	Msg string
}

func (e *InitUsageError) Error() string { return e.Msg }

// InitConfig configures pure-Go production secret and deployment file generation
// via `controlhub init`.
type InitConfig struct {
	OutDir            string
	Mode              string
	ConsoleOrigin     string
	DSN               string
	Environment       string
	WithObservability bool
	Force             bool
}

// InitResult reports the exact files written by RunInit (never secret values).
type InitResult struct {
	Mode             string
	OutDir           string
	ConsoleOrigin    string
	EnvFile          string
	MetricsTokenFile string
	SystemdUnitFile  string
	Files            []string
}

// ParseInitFlags parses and validates CLI flags for `controlhub init`.
func ParseInitFlags(args []string, stderr io.Writer) (InitConfig, error) {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	} else {
		fs.SetOutput(io.Discard)
	}

	outDir := fs.String("out", ".", "target directory for generated deployment configuration files")
	mode := fs.String("mode", InitModeCompose, "deployment mode: compose, systemd, or env")
	consoleOrigin := fs.String("console-origin", DefaultInitConsoleOrigin, "external browser Console origin (https://... in production)")
	dsn := fs.String("dsn", "", "optional MySQL DATABASE_DSN override (auto-generated for compose mode when omitted)")
	envMode := fs.String("environment", InitEnvProduction, "runtime environment policy: production or nonproduction")
	withObs := fs.Bool("with-observability", true, "enable /metrics with CSPRNG bearer token and write prometheus-metrics.token")
	force := fs.Bool("force", false, "overwrite existing generated files (WARNING: replaces existing encryption keys)")

	if err := fs.Parse(args); err != nil {
		return InitConfig{}, &InitUsageError{Msg: err.Error()}
	}
	if fs.NArg() > 0 {
		return InitConfig{}, &InitUsageError{
			Msg: fmt.Sprintf("unexpected positional arguments for init: %s", strings.Join(fs.Args(), " ")),
		}
	}

	cfg := InitConfig{
		OutDir:            strings.TrimSpace(*outDir),
		Mode:              strings.ToLower(strings.TrimSpace(*mode)),
		ConsoleOrigin:     strings.TrimSpace(*consoleOrigin),
		DSN:               strings.TrimSpace(*dsn),
		Environment:       strings.ToLower(strings.TrimSpace(*envMode)),
		WithObservability: *withObs,
		Force:             *force,
	}
	normalized, err := validateInitConfig(cfg)
	if err != nil {
		return InitConfig{}, &InitUsageError{Msg: err.Error()}
	}
	return normalized, nil
}

func validateInitConfig(cfg InitConfig) (InitConfig, error) {
	if cfg.OutDir == "" {
		cfg.OutDir = "."
	}
	if hasInitControlChar(cfg.OutDir) {
		return InitConfig{}, errors.New("--out must not contain control characters")
	}
	if cfg.Mode == "" {
		cfg.Mode = InitModeCompose
	}
	switch cfg.Mode {
	case InitModeCompose, InitModeSystemd, InitModeEnv:
	default:
		return InitConfig{}, fmt.Errorf("invalid --mode %q (must be compose, systemd, or env)", cfg.Mode)
	}

	if cfg.Environment == "" {
		cfg.Environment = InitEnvProduction
	}
	switch cfg.Environment {
	case InitEnvProduction, InitEnvNonProduction:
	default:
		return InitConfig{}, fmt.Errorf("invalid --environment %q (must be production or nonproduction)", cfg.Environment)
	}

	if cfg.ConsoleOrigin == "" {
		cfg.ConsoleOrigin = DefaultInitConsoleOrigin
	}
	normOrigin, err := validateInitConsoleOrigin(cfg.ConsoleOrigin, cfg.Environment == InitEnvProduction)
	if err != nil {
		return InitConfig{}, err
	}
	cfg.ConsoleOrigin = normOrigin

	if cfg.DSN != "" {
		if hasInitControlChar(cfg.DSN) || strings.ContainsRune(cfg.DSN, '\'') {
			return InitConfig{}, errors.New("--dsn must not contain single quotes, newlines, or control characters")
		}
		if _, err := NormalizeMySQLDSNForMigrations(cfg.DSN); err != nil {
			return InitConfig{}, fmt.Errorf("invalid --dsn: %w", err)
		}
	}

	return cfg, nil
}

func validateInitConsoleOrigin(raw string, isProduction bool) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errors.New("--console-origin is required")
	}
	if strings.ContainsAny(value, " \t\r\n,#?") || hasInitControlChar(value) {
		return "", errors.New("--console-origin must be a plain origin without whitespace, query, fragment, or control characters")
	}
	u, err := url.Parse(value)
	if err != nil {
		return "", errors.New("--console-origin must be a valid HTTP(S) origin")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("--console-origin scheme must be http or https")
	}
	if isProduction && scheme != "https" {
		return "", errors.New("--console-origin must use https:// when --environment=production")
	}
	if u.User != nil {
		return "", errors.New("--console-origin must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("--console-origin must not contain query or fragment")
	}
	if u.Path != "" && u.Path != "/" {
		return "", errors.New("--console-origin must not contain a path")
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return "", errors.New("--console-origin must include a hostname")
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", errors.New("--console-origin contains an invalid port")
		}
		if (scheme == "http" && p == 80) || (scheme == "https" && p == 443) {
			port = ""
		}
	}
	host := hostname
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return scheme + "://" + host, nil
}

func hasInitControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// RunInit generates cryptographically strong CSPRNG secrets and writes the
// deployment configuration files atomically with 0600 permissions. It NEVER
// prints any generated secret value to stdout/stderr or errors.
func RunInit(cfg InitConfig, out io.Writer) (InitResult, error) {
	cfg, err := validateInitConfig(cfg)
	if err != nil {
		return InitResult{}, err
	}

	outDir := filepath.Clean(cfg.OutDir)
	envFileName := ".env"
	if cfg.Mode == InitModeSystemd {
		envFileName = "controlhub.env"
	}
	envPath := filepath.Join(outDir, envFileName)

	var metricsTokenPath string
	if cfg.WithObservability {
		metricsTokenPath = filepath.Join(outDir, "prometheus-metrics.token")
	}
	var systemdUnitPath string
	if cfg.Mode == InitModeSystemd {
		systemdUnitPath = filepath.Join(outDir, "controlhub.service")
	}

	targets := []string{envPath}
	if metricsTokenPath != "" {
		targets = append(targets, metricsTokenPath)
	}
	if systemdUnitPath != "" {
		targets = append(targets, systemdUnitPath)
	}

	// Refuse to clobber existing config/secret files unless --force is explicit.
	if !cfg.Force {
		for _, target := range targets {
			if _, statErr := os.Lstat(target); statErr == nil {
				return InitResult{}, fmt.Errorf("refusing to overwrite existing file %s (re-run with --force only if you intentionally want to replace live secrets/keys)", target)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return InitResult{}, fmt.Errorf("inspect %s: %w", target, statErr)
			}
		}
	}

	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return InitResult{}, fmt.Errorf("create output directory %s: %w", outDir, err)
	}

	secrets, err := generateInitSecrets(cfg.WithObservability, cfg.Mode == InitModeCompose)
	if err != nil {
		return InitResult{}, fmt.Errorf("generate cryptographic secrets: %w", err)
	}

	envContent := renderInitEnvFile(cfg, secrets)
	if err := writeFileAtomic0600(envPath, []byte(envContent)); err != nil {
		return InitResult{}, fmt.Errorf("write %s: %w", envPath, err)
	}

	if metricsTokenPath != "" {
		if err := writeFileAtomic0600(metricsTokenPath, []byte(secrets.metricsToken+"\n")); err != nil {
			return InitResult{}, fmt.Errorf("write %s: %w", metricsTokenPath, err)
		}
	}

	if systemdUnitPath != "" {
		if err := writeFileAtomic0600(systemdUnitPath, []byte(RenderSystemdUnit())); err != nil {
			return InitResult{}, fmt.Errorf("write %s: %w", systemdUnitPath, err)
		}
	}

	res := InitResult{
		Mode:             cfg.Mode,
		OutDir:           outDir,
		ConsoleOrigin:    cfg.ConsoleOrigin,
		EnvFile:          envPath,
		MetricsTokenFile: metricsTokenPath,
		SystemdUnitFile:  systemdUnitPath,
		Files:            targets,
	}

	if out != nil {
		printInitSummary(out, cfg, res)
	}
	return res, nil
}

type initSecrets struct {
	jwtSecret        string
	bffSessionKey    string
	credEncKey       string
	mysqlRootPass    string
	mysqlPass        string
	metricsToken     string
	grafanaAdminPass string
}

func generateInitSecrets(withObs, withGrafana bool) (initSecrets, error) {
	jwtRaw, err := randomBytes(48)
	if err != nil {
		return initSecrets{}, err
	}
	defer clear(jwtRaw)

	bffRaw, err := randomBytes(32)
	if err != nil {
		return initSecrets{}, err
	}
	defer clear(bffRaw)

	credRaw, err := randomBytes(32)
	if err != nil {
		return initSecrets{}, err
	}
	defer clear(credRaw)

	mysqlRootRaw, err := randomBytes(24)
	if err != nil {
		return initSecrets{}, err
	}
	defer clear(mysqlRootRaw)

	mysqlPassRaw, err := randomBytes(24)
	if err != nil {
		return initSecrets{}, err
	}
	defer clear(mysqlPassRaw)

	out := initSecrets{
		jwtSecret:     base64.RawURLEncoding.EncodeToString(jwtRaw),
		bffSessionKey: base64.StdEncoding.EncodeToString(bffRaw),
		credEncKey:    base64.StdEncoding.EncodeToString(credRaw),
		mysqlRootPass: base64.RawURLEncoding.EncodeToString(mysqlRootRaw),
		mysqlPass:     base64.RawURLEncoding.EncodeToString(mysqlPassRaw),
	}

	if withObs {
		tokRaw, err := randomBytes(32)
		if err != nil {
			return initSecrets{}, err
		}
		defer clear(tokRaw)
		out.metricsToken = hex.EncodeToString(tokRaw)
	}
	if withGrafana {
		grafRaw, err := randomBytes(18)
		if err != nil {
			return initSecrets{}, err
		}
		defer clear(grafRaw)
		out.grafanaAdminPass = base64.RawURLEncoding.EncodeToString(grafRaw)
	}

	return out, nil
}

func randomBytes(n int) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func extractOriginDomain(consoleOrigin string) string {
	u, err := url.Parse(consoleOrigin)
	if err != nil || u == nil {
		return "localhost"
	}
	// Preserve explicit http:// scheme (and port) for nonproduction HTTP origins
	// so Caddy does not upgrade to HTTPS and mismatch CONTROLHUB_BFF_CONSOLE_ORIGIN.
	if strings.EqualFold(u.Scheme, "http") {
		return consoleOrigin
	}
	if strings.EqualFold(u.Scheme, "https") && u.Port() != "" && u.Port() != "443" {
		return u.Host
	}
	if h := u.Hostname(); h != "" {
		return h
	}
	return "localhost"
}

func renderInitEnvFile(cfg InitConfig, sec initSecrets) string {
	var b strings.Builder

	secureCookies := "true"
	if cfg.Environment == InitEnvNonProduction && strings.HasPrefix(cfg.ConsoleOrigin, "http://") {
		secureCookies = "false"
	}

	dsn := cfg.DSN
	if dsn == "" {
		host := "127.0.0.1:3306"
		if cfg.Mode == InitModeCompose {
			host = "mysql:3306"
		}
		dsn = fmt.Sprintf("controlhub:%s@tcp(%s)/controlhub?parseTime=true&charset=utf8mb4", sec.mysqlPass, host)
	}

	b.WriteString("# Generated by `controlhub init` (mode=")
	b.WriteString(cfg.Mode)
	b.WriteString(", environment=")
	b.WriteString(cfg.Environment)
	b.WriteString(").\n")
	b.WriteString("# Permissions: 0600 (owner read/write only). NEVER commit this file to git.\n")
	b.WriteString("# Back up CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY securely — losing it makes stored vault secrets unrecoverable.\n\n")

	if cfg.Mode == InitModeCompose {
		b.WriteString("CONTROLHUB_IMAGE=" + DefaultInitImage + "\n")
		b.WriteString("CONTROLHUB_DOMAIN=" + extractOriginDomain(cfg.ConsoleOrigin) + "\n")
		b.WriteString("APP_PORT=8080\n\n")

		b.WriteString("# Internal MySQL 8.0 service credentials (never bound to host ports)\n")
		b.WriteString("MYSQL_DATABASE=controlhub\n")
		b.WriteString("MYSQL_USER=controlhub\n")
		b.WriteString("MYSQL_PASSWORD=" + sec.mysqlPass + "\n")
		b.WriteString("MYSQL_ROOT_PASSWORD=" + sec.mysqlRootPass + "\n\n")
	} else {
		b.WriteString("APP_PORT=8080\n")
	}

	b.WriteString("# Core ControlHub runtime configuration (DATABASE_DSN is single-quoted for safe POSIX sh/systemd/Compose parsing)\n")
	b.WriteString("DATABASE_DSN='" + dsn + "'\n")
	b.WriteString("CONTROLHUB_ENVIRONMENT=" + cfg.Environment + "\n")
	if cfg.Mode == InitModeSystemd {
		b.WriteString("CONTROLHUB_REPLICA_ID=controlhub-vm-1\n")
	} else {
		b.WriteString("CONTROLHUB_REPLICA_ID=controlhub-1\n")
	}
	b.WriteString("JWT_SECRET=" + sec.jwtSecret + "\n")
	b.WriteString("CONTROLHUB_BFF_SESSION_KEY=" + sec.bffSessionKey + "\n")
	b.WriteString("CONTROLHUB_BFF_CONSOLE_ORIGIN=" + cfg.ConsoleOrigin + "\n")
	b.WriteString("CONTROLHUB_BFF_SECURE_COOKIES=" + secureCookies + "\n\n")

	b.WriteString("# Managed Credential Vault primary AES-256-GCM key (back up offline!)\n")
	b.WriteString("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID=k1\n")
	b.WriteString("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY=" + sec.credEncKey + "\n\n")

	b.WriteString("# Prometheus zero-DB-scrape /metrics endpoint\n")
	if cfg.WithObservability {
		b.WriteString("CONTROLHUB_METRICS_ENABLED=on\n")
		b.WriteString("CONTROLHUB_METRICS_TOKEN=" + sec.metricsToken + "\n")
	} else {
		b.WriteString("CONTROLHUB_METRICS_ENABLED=off\n")
	}
	if cfg.Mode == InitModeCompose {
		b.WriteString("\n# Optional observability profile (--profile observability; Grafana password never defaults to 'admin')\n")
		b.WriteString("GRAFANA_ADMIN_USER=admin\n")
		b.WriteString("GRAFANA_ADMIN_PASSWORD=" + sec.grafanaAdminPass + "\n")
		b.WriteString("# To route Alertmanager alerts back into ControlHub, edit deploy/compose/alertmanager.yml (see deploy/compose/README.md).\n")
	}

	b.WriteString("\n# Optional OIDC / SSO login (disabled when CONTROLHUB_OIDC_ISSUER is unset)\n")
	b.WriteString("# CONTROLHUB_OIDC_ISSUER=https://idp.example.com/realms/main\n")
	b.WriteString("# CONTROLHUB_OIDC_CLIENT_ID=controlhub-web\n")
	b.WriteString("# CONTROLHUB_OIDC_CLIENT_SECRET=\n")
	b.WriteString("# CONTROLHUB_OIDC_DISPLAY_NAME=SSO\n")

	b.WriteString("\n# Optional external Envelope KMS (default: env; see docs/upgrading.md)\n")
	b.WriteString("# CONTROLHUB_KMS_PROVIDER=vault_transit\n")
	b.WriteString("# CONTROLHUB_KMS_VAULT_ADDR=https://vault.internal:8200\n")
	b.WriteString("# CONTROLHUB_KMS_VAULT_MOUNT=transit\n")
	b.WriteString("# CONTROLHUB_KMS_VAULT_KEY=controlhub-master\n")
	b.WriteString("# CONTROLHUB_KMS_VAULT_TOKEN=\n")

	return b.String()
}

// RenderSystemdUnit returns the canonical hardened Linux systemd unit matching
// deploy/systemd/controlhub.service.
func RenderSystemdUnit() string {
	return `[Unit]
Description=ControlHub Governed Infrastructure Control Plane & Query Workbench
Documentation=https://github.com/Fanduzi/ControlHub-Backend
After=network-online.target mysql.service
Wants=network-online.target

[Service]
Type=simple
User=controlhub
Group=controlhub
EnvironmentFile=/etc/controlhub/controlhub.env
WorkingDirectory=/var/lib/controlhub
ExecStartPre=/usr/local/bin/controlhub doctor
ExecStart=/usr/local/bin/controlhub serve
Restart=on-failure
RestartSec=5s
TimeoutStopSec=35s
LimitNOFILE=65536

# Security hardening
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
CapabilityBoundingSet=
AmbientCapabilities=
UMask=0077

[Install]
WantedBy=multi-user.target
`
}

func writeFileAtomic0600(targetPath string, content []byte) error {
	dir := filepath.Dir(targetPath)
	suffixRaw, err := randomBytes(8)
	if err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%s", filepath.Base(targetPath), hex.EncodeToString(suffixRaw)))

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(content); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func printInitSummary(out io.Writer, cfg InitConfig, res InitResult) {
	fmt.Fprintf(out, "ControlHub initialization complete (mode=%s, environment=%s)\n", cfg.Mode, cfg.Environment)
	fmt.Fprintf(out, "Console origin: %s\n", res.ConsoleOrigin)
	fmt.Fprintln(out, "Written files (mode 0600; secrets are NOT printed to stdout/stderr):")
	for _, f := range res.Files {
		fmt.Fprintf(out, "  - %s\n", f)
	}
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "IMPORTANT: Back up your generated env file offline (especially CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY,")
	fmt.Fprintln(out, "JWT_SECRET, and CONTROLHUB_BFF_SESSION_KEY). Losing the vault key makes encrypted target credentials unrecoverable.")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Next steps:")
	switch cfg.Mode {
	case InitModeCompose:
		fmt.Fprintln(out, "  1. Start the core stack (MySQL + one-shot migrate + ControlHub + Caddy TLS):")
		fmt.Fprintln(out, "       docker compose up -d")
		if cfg.WithObservability {
			fmt.Fprintln(out, "     Or include Prometheus + Alertmanager + pre-provisioned Grafana:")
			fmt.Fprintf(out, "       # On Linux hosts, grant Prometheus (UID 65534) read-only access to the bearer token first:\n")
			fmt.Fprintf(out, "       sudo chown 65534:65534 %s && sudo chmod 0400 %s\n", res.MetricsTokenFile, res.MetricsTokenFile)
			fmt.Fprintln(out, "       docker compose --profile observability up -d")
		}
		fmt.Fprintln(out, "  2. Bootstrap the first admin operator (password is never stored in .env):")
		fmt.Fprintln(out, "       BOOTSTRAP_ADMIN_EMAIL=admin@example.com BOOTSTRAP_ADMIN_PASSWORD='<strong-password>' \\")
		fmt.Fprintln(out, "         docker compose run --rm --no-deps -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD \\")
		fmt.Fprintln(out, "         controlhub bootstrap-admin")
		fmt.Fprintln(out, "  3. Verify deployment readiness:")
		fmt.Fprintln(out, "       docker compose exec controlhub /controlhub doctor --json")
	case InitModeSystemd:
		fmt.Fprintln(out, "  1. Install the secret env file and systemd unit as root:")
		fmt.Fprintf(out, "       sudo install -d -o controlhub -g controlhub -m 0750 /etc/controlhub /var/lib/controlhub\n")
		fmt.Fprintf(out, "       sudo install -o controlhub -g controlhub -m 0600 %s /etc/controlhub/controlhub.env\n", res.EnvFile)
		fmt.Fprintf(out, "       sudo install -o root -g root -m 0644 %s /etc/systemd/system/controlhub.service\n", res.SystemdUnitFile)
		fmt.Fprintln(out, "  2. Verify DATABASE_DSN in /etc/controlhub/controlhub.env, then apply migrations & bootstrap admin:")
		fmt.Fprintln(out, "       sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub migrate up'")
		fmt.Fprintln(out, "       sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && BOOTSTRAP_ADMIN_EMAIL=admin@example.com BOOTSTRAP_ADMIN_PASSWORD=\"<strong-password>\" /usr/local/bin/controlhub bootstrap-admin'")
		fmt.Fprintln(out, "  3. Run preflight diagnostics and start the service:")
		fmt.Fprintln(out, "       sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub doctor --json'")
		fmt.Fprintln(out, "       sudo systemctl daemon-reload && sudo systemctl enable --now controlhub.service")
	default:
		fmt.Fprintln(out, "  1. Review DATABASE_DSN in your generated .env file.")
		fmt.Fprintln(out, "  2. Apply embedded migrations explicitly:")
		fmt.Fprintln(out, "       controlhub migrate up")
		fmt.Fprintln(out, "  3. Bootstrap the first admin operator and run preflight diagnostics:")
		fmt.Fprintln(out, "       BOOTSTRAP_ADMIN_EMAIL=admin@example.com BOOTSTRAP_ADMIN_PASSWORD='<strong-password>' controlhub bootstrap-admin")
		fmt.Fprintln(out, "       controlhub doctor --json")
	}
}
