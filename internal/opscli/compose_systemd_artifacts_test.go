package opscli

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/joho/godotenv"
	"github.com/oasdiff/yaml"

	"github.com/fan/controlhub/internal/version"
)

type composeServiceSpec struct {
	Image       string            `json:"image"`
	Profiles    []string          `json:"profiles"`
	Restart     string            `json:"restart"`
	ReadOnly    bool              `json:"read_only"`
	User        string            `json:"user"`
	Entrypoint  []string          `json:"entrypoint"`
	CapDrop     []string          `json:"cap_drop"`
	SecurityOpt []string          `json:"security_opt"`
	Ports       []string          `json:"ports"`
	Command     []string          `json:"command"`
	Environment map[string]string `json:"environment"`
	Volumes     []string          `json:"volumes"`
	DependsOn   any               `json:"depends_on"`
	Healthcheck *struct {
		Test []string `json:"test"`
	} `json:"healthcheck"`
}

func TestComposeAndSystemdDeploymentArtifacts(t *testing.T) {
	root := repoRootDir(t)
	composeDir := filepath.Join(root, "deploy", "compose")
	systemdDir := filepath.Join(root, "deploy", "systemd")
	obsDir := filepath.Join(root, "deploy", "observability")

	// 1. Validate deploy/compose/docker-compose.yml structure, hardening, and zero hardcoded secrets.
	composeBytes, err := os.ReadFile(filepath.Join(composeDir, "docker-compose.yml"))
	if err != nil {
		t.Fatalf("read deploy/compose/docker-compose.yml: %v", err)
	}
	var composeDoc struct {
		Services map[string]composeServiceSpec `json:"services"`
		Networks map[string]any                `json:"networks"`
		Volumes  map[string]any                `json:"volumes"`
	}
	if err := yaml.Unmarshal(composeBytes, &composeDoc); err != nil {
		t.Fatalf("parse deploy/compose/docker-compose.yml: %v", err)
	}

	requiredServices := []string{"mysql", "migrate", "controlhub", "caddy", "prometheus", "alertmanager", "grafana", "vault", "deltascope", "binlog-server", "ddl-runner"}
	for _, name := range requiredServices {
		if _, ok := composeDoc.Services[name]; !ok {
			t.Fatalf("docker-compose.yml missing required service %q", name)
		}
	}

	// MySQL hardening: internal network only, utf8mb4, healthcheck, zero hardcoded passwords.
	mysqlSvc := composeDoc.Services["mysql"]
	if mysqlSvc.Image != "mysql:8.0" {
		t.Fatalf("mysql image = %q, want mysql:8.0", mysqlSvc.Image)
	}
	if len(mysqlSvc.Ports) != 0 {
		t.Fatalf("mysql must NOT publish host ports (internal network only), got %v", mysqlSvc.Ports)
	}
	for _, flag := range []string{"--character-set-server=utf8mb4", "--collation-server=utf8mb4_unicode_ci"} {
		if !slices.Contains(mysqlSvc.Command, flag) {
			t.Fatalf("mysql command missing %q: %v", flag, mysqlSvc.Command)
		}
	}
	if mysqlSvc.Healthcheck == nil || !strings.Contains(strings.Join(mysqlSvc.Healthcheck.Test, " "), "mysqladmin ping") {
		t.Fatalf("mysql missing mysqladmin ping healthcheck")
	}
	for _, secretEnv := range []string{"MYSQL_PASSWORD", "MYSQL_ROOT_PASSWORD"} {
		val := mysqlSvc.Environment[secretEnv]
		if !strings.HasPrefix(val, "${") {
			t.Fatalf("mysql.%s must come from env interpolation (zero hardcoded passwords), got %q", secretEnv, val)
		}
	}

	// One-shot migrate service: pinned to release tag, restart: "no", hardened non-root read-only.
	wantControlHubImage := "ghcr.io/fanduzi/controlhub:" + version.Tag()
	migSvc := composeDoc.Services["migrate"]
	if !strings.Contains(migSvc.Image, wantControlHubImage) {
		t.Fatalf("migrate image = %q, must pin %s", migSvc.Image, wantControlHubImage)
	}
	if migSvc.Restart != "no" {
		t.Fatalf("migrate restart = %q, want \"no\"", migSvc.Restart)
	}
	if !slices.Equal(migSvc.Command, []string{"migrate", "up"}) {
		t.Fatalf("migrate command = %v, want [migrate up]", migSvc.Command)
	}
	assertComposeContainerHardened(t, "migrate", migSvc)

	// ControlHub API/Console service: pinned to release tag, depends_on migrate completed, hardened, healthcheck /readyz, zero hardcoded secrets.
	chSvc := composeDoc.Services["controlhub"]
	if !strings.Contains(chSvc.Image, wantControlHubImage) {
		t.Fatalf("controlhub image = %q, must pin %s", chSvc.Image, wantControlHubImage)
	}
	if len(chSvc.Ports) != 0 {
		t.Fatalf("controlhub should stay internal behind caddy TLS (no public host ports), got %v", chSvc.Ports)
	}
	assertComposeContainerHardened(t, "controlhub", chSvc)
	if chSvc.Healthcheck == nil || !strings.Contains(strings.Join(chSvc.Healthcheck.Test, " "), "/readyz") {
		t.Fatalf("controlhub healthcheck must probe /readyz, got %+v", chSvc.Healthcheck)
	}
	depMap, ok := chSvc.DependsOn.(map[string]any)
	if !ok {
		t.Fatalf("controlhub depends_on must be a condition map, got %T", chSvc.DependsOn)
	}
	migDep, _ := depMap["migrate"].(map[string]any)
	if migDep["condition"] != "service_completed_successfully" {
		t.Fatalf("controlhub must depend on migrate service_completed_successfully, got %+v", migDep)
	}
	for _, secretEnv := range []string{
		"DATABASE_DSN",
		"JWT_SECRET",
		"CONTROLHUB_BFF_SESSION_KEY",
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY",
		"CONTROLHUB_METRICS_TOKEN",
		"CONTROLHUB_OIDC_CLIENT_SECRET",
		"CONTROLHUB_KMS_VAULT_TOKEN",
	} {
		val := chSvc.Environment[secretEnv]
		if !strings.HasPrefix(val, "${") {
			t.Fatalf("controlhub.%s must use env interpolation (zero hardcoded secrets), got %q", secretEnv, val)
		}
	}
	for _, schedEnv := range []string{
		"CONTROLHUB_BUILTIN_SCHEDULER",
		"CONTROLHUB_SCHEDULER_POLL_INTERVAL",
		"CONTROLHUB_SCHEDULER_LEASE_DURATION",
		"CONTROLHUB_SCHEDULER_CONCURRENCY",
		"CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE",
		"CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS",
		"CONTROLHUB_DB_DIAG_ALLOW_PRIVATE",
		"CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE",
		"CONTROLHUB_DB_DIAG_ALLOW_CIDRS",
		"CONTROLHUB_SQL_EXEC_WORKER",
		"CONTROLHUB_SQL_EXEC_ALLOW_PRIVATE",
		"CONTROLHUB_SQL_EXEC_ALLOW_CIDRS",
		"CONTROLHUB_DELTASCOPE_BASE_URL",
		"CONTROLHUB_DELTASCOPE_PRESET",
		"CONTROLHUB_DELTASCOPE_TIMEOUT",
		"CONTROLHUB_DELTASCOPE_API_TOKEN",
	} {
		val := chSvc.Environment[schedEnv]
		if !strings.HasPrefix(val, "${"+schedEnv+":") {
			t.Fatalf("controlhub.%s must forward optional scheduler env var, got %q", schedEnv, val)
		}
	}

	// Caddy reverse proxy + Caddyfile.
	caddySvc := composeDoc.Services["caddy"]
	if caddySvc.Image != "caddy:2.9-alpine" {
		t.Fatalf("caddy image = %q, want caddy:2.9-alpine", caddySvc.Image)
	}
	if !slices.Contains(caddySvc.CapDrop, "ALL") || !slices.Contains(caddySvc.SecurityOpt, "no-new-privileges:true") {
		t.Fatalf("caddy missing cap_drop/no-new-privileges hardening")
	}
	caddyfileBytes, err := os.ReadFile(filepath.Join(composeDir, "Caddyfile"))
	if err != nil {
		t.Fatalf("read Caddyfile: %v", err)
	}
	caddyText := string(caddyfileBytes)
	for _, want := range []string{
		"{$CONTROLHUB_DOMAIN:localhost}",
		"reverse_proxy controlhub:8080",
		"Strict-Transport-Security",
		"X-Content-Type-Options",
		"X-Frame-Options",
		"@metrics path /metrics /metrics/*",
		"respond @metrics 403",
	} {
		if !strings.Contains(caddyText, want) {
			t.Fatalf("Caddyfile missing %q", want)
		}
	}

	// Observability profile services: prometheus, alertmanager, grafana.
	for _, name := range []string{"prometheus", "alertmanager", "grafana"} {
		svc := composeDoc.Services[name]
		if !slices.Contains(svc.Profiles, "observability") {
			t.Fatalf("%s must belong to profiles: [observability], got %v", name, svc.Profiles)
		}
		for _, p := range svc.Ports {
			if !strings.HasPrefix(p, "127.0.0.1:") {
				t.Fatalf("%s port %q must bind strictly to loopback 127.0.0.1", name, p)
			}
		}
	}
	promSvc := composeDoc.Services["prometheus"]
	if promSvc.Image != "prom/prometheus:v3.2.1" {
		t.Fatalf("prometheus image = %q, want prom/prometheus:v3.2.1", promSvc.Image)
	}
	if !promSvc.ReadOnly || !slices.Contains(promSvc.CapDrop, "ALL") {
		t.Fatalf("prometheus missing read_only/cap_drop hardening")
	}
	assertComposeVolumeReferencesExistingFile(t, composeDir, promSvc.Volumes, "../observability/prometheus-rules.yml")

	amSvc := composeDoc.Services["alertmanager"]
	if amSvc.Image != "prom/alertmanager:v0.28.1" {
		t.Fatalf("alertmanager image = %q, want prom/alertmanager:v0.28.1", amSvc.Image)
	}

	grafSvc := composeDoc.Services["grafana"]
	if grafSvc.Image != "grafana/grafana:11.6.0" {
		t.Fatalf("grafana image = %q, want grafana/grafana:11.6.0", grafSvc.Image)
	}
	if !strings.HasPrefix(grafSvc.Environment["GF_SECURITY_ADMIN_PASSWORD"], "${GRAFANA_ADMIN_PASSWORD:?") {
		t.Fatalf("grafana admin password must fail closed via ${GRAFANA_ADMIN_PASSWORD:?...}, got %q", grafSvc.Environment["GF_SECURITY_ADMIN_PASSWORD"])
	}
	assertComposeVolumeReferencesExistingFile(t, composeDir, grafSvc.Volumes, "../observability/grafana-dashboard.json")
	if !slices.Contains(grafSvc.Volumes, "../observability/grafana-dashboard.json:/etc/grafana/dashboards/controlhub.json:ro") {
		t.Fatalf("grafana dashboard must mount outside /var/lib/grafana volume at /etc/grafana/dashboards/controlhub.json:ro, got %v", grafSvc.Volumes)
	}
	assertComposeVolumeReferencesExistingFile(t, composeDir, grafSvc.Volumes, "./grafana/provisioning/datasources/prometheus.yml")
	assertComposeVolumeReferencesExistingFile(t, composeDir, grafSvc.Volumes, "./grafana/provisioning/dashboards/dashboards.yml")

	// Vault dev profile: non-root entrypoint bypassing CAP_SETFCAP, zero hardcoded token, loopback port only.
	vaultSvc := composeDoc.Services["vault"]
	if !slices.Contains(vaultSvc.Profiles, "vault") {
		t.Fatalf("vault must belong to profiles: [vault], got %v", vaultSvc.Profiles)
	}
	if vaultSvc.User != "100:1000" || !slices.Equal(vaultSvc.Entrypoint, []string{"vault"}) {
		t.Fatalf("vault must run as user 100:1000 with entrypoint [vault] to avoid CAP_SETFCAP failure under cap_drop: [ALL], got user=%q entrypoint=%v", vaultSvc.User, vaultSvc.Entrypoint)
	}
	if !strings.HasPrefix(vaultSvc.Environment["VAULT_DEV_ROOT_TOKEN_ID"], "${") {
		t.Fatalf("vault root token must not be hardcoded, got %q", vaultSvc.Environment["VAULT_DEV_ROOT_TOKEN_ID"])
	}
	for _, p := range vaultSvc.Ports {
		if !strings.HasPrefix(p, "127.0.0.1:") {
			t.Fatalf("vault port %q must bind strictly to loopback 127.0.0.1", p)
		}
	}

	// Optional v1.9.0 companion profiles: deltascope, binlog-server, ddl-runner.
	dsSvc := composeDoc.Services["deltascope"]
	if !slices.Contains(dsSvc.Profiles, "deltascope") {
		t.Fatalf("deltascope must belong to profiles: [deltascope], got %v", dsSvc.Profiles)
	}
	assertComposeContainerHardened(t, "deltascope", dsSvc)
	for _, p := range dsSvc.Ports {
		if !strings.HasPrefix(p, "127.0.0.1:") {
			t.Fatalf("deltascope port %q must bind strictly to loopback 127.0.0.1", p)
		}
	}

	bsSvc := composeDoc.Services["binlog-server"]
	if !slices.Contains(bsSvc.Profiles, "binlog-server") {
		t.Fatalf("binlog-server must belong to profiles: [binlog-server], got %v", bsSvc.Profiles)
	}
	if !slices.Contains(bsSvc.CapDrop, "ALL") || !slices.Contains(bsSvc.SecurityOpt, "no-new-privileges:true") {
		t.Fatalf("binlog-server missing cap_drop/no-new-privileges hardening")
	}
	if bsSvc.Environment["BINLOG_SERVER_API_AUTH_ENABLED"] != "true" ||
		bsSvc.Environment["BINLOG_SERVER_API_AUTH_MODE"] != "bearer" ||
		bsSvc.Environment["BINLOG_SERVER_API_AUTH_PROTECT_API"] != "true" ||
		!strings.HasPrefix(bsSvc.Environment["BINLOG_SERVER_API_AUTH_BEARER_TOKEN"], "${") {
		t.Fatalf("binlog-server must enable authenticated bearer mode via env interpolation, got env=%+v", bsSvc.Environment)
	}
	if !slices.Contains(bsSvc.Volumes, "controlhub_binlog_server_data:/var/lib/binlog-server") {
		t.Fatalf("binlog-server must mount data volume at /var/lib/binlog-server, got %v", bsSvc.Volumes)
	}
	for _, p := range bsSvc.Ports {
		if !strings.HasPrefix(p, "127.0.0.1:") {
			t.Fatalf("binlog-server port %q must bind strictly to loopback 127.0.0.1", p)
		}
	}

	runnerSvc := composeDoc.Services["ddl-runner"]
	if !slices.Contains(runnerSvc.Profiles, "ddl-runner") {
		t.Fatalf("ddl-runner must belong to profiles: [ddl-runner], got %v", runnerSvc.Profiles)
	}
	wantRunnerImage := "ghcr.io/fanduzi/controlhub-ddl-runner:" + version.Tag()
	if !strings.Contains(runnerSvc.Image, wantRunnerImage) {
		t.Fatalf("ddl-runner image = %q, must pin %s", runnerSvc.Image, wantRunnerImage)
	}
	if len(runnerSvc.Ports) != 0 {
		t.Fatalf("ddl-runner must NOT expose host ports (pull-only), got %v", runnerSvc.Ports)
	}
	assertComposeContainerHardened(t, "ddl-runner", runnerSvc)
	if !strings.HasPrefix(runnerSvc.Environment["CONTROLHUB_DDL_RUNNER_TOKEN"], "${CONTROLHUB_DDL_RUNNER_TOKEN:") {
		t.Fatalf("ddl-runner token must come from env interpolation (zero hardcoded secrets), got %q", runnerSvc.Environment["CONTROLHUB_DDL_RUNNER_TOKEN"])
	}

	// 2. Validate Prometheus, Alertmanager, Grafana provisioning YAML & exact rule parity with deploy/observability/prometheus-alerts.yaml.
	promCfgBytes, err := os.ReadFile(filepath.Join(composeDir, "prometheus.yml"))
	if err != nil {
		t.Fatalf("read prometheus.yml: %v", err)
	}
	var promCfg struct {
		RuleFiles     []string `json:"rule_files"`
		ScrapeConfigs []struct {
			JobName       string `json:"job_name"`
			MetricsPath   string `json:"metrics_path"`
			Authorization struct {
				Type            string `json:"type"`
				CredentialsFile string `json:"credentials_file"`
			} `json:"authorization"`
			StaticConfigs []struct {
				Targets []string `json:"targets"`
			} `json:"static_configs"`
		} `json:"scrape_configs"`
	}
	if err := yaml.Unmarshal(promCfgBytes, &promCfg); err != nil {
		t.Fatalf("parse prometheus.yml: %v", err)
	}
	if !slices.Contains(promCfg.RuleFiles, "/etc/prometheus/rules/controlhub-alerts.yml") {
		t.Fatalf("prometheus.yml missing rule_files entry for controlhub-alerts.yml: %v", promCfg.RuleFiles)
	}
	if len(promCfg.ScrapeConfigs) == 0 || promCfg.ScrapeConfigs[0].JobName != "controlhub" ||
		promCfg.ScrapeConfigs[0].MetricsPath != "/metrics" ||
		promCfg.ScrapeConfigs[0].Authorization.Type != "Bearer" ||
		promCfg.ScrapeConfigs[0].Authorization.CredentialsFile == "" {
		t.Fatalf("unexpected prometheus.yml scrape_configs: %+v", promCfg.ScrapeConfigs)
	}

	// Standalone prometheus-rules.yml MUST stay 100% identical to spec.groups in deploy/observability/prometheus-alerts.yaml!
	crdBytes, err := os.ReadFile(filepath.Join(obsDir, "prometheus-alerts.yaml"))
	if err != nil {
		t.Fatalf("read prometheus-alerts.yaml: %v", err)
	}
	var crdRule struct {
		Spec struct {
			Groups []any `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(crdBytes, &crdRule); err != nil {
		t.Fatalf("parse prometheus-alerts.yaml: %v", err)
	}
	standaloneBytes, err := os.ReadFile(filepath.Join(obsDir, "prometheus-rules.yml"))
	if err != nil {
		t.Fatalf("read prometheus-rules.yml: %v", err)
	}
	var standaloneRule struct {
		Groups []any `json:"groups"`
	}
	if err := yaml.Unmarshal(standaloneBytes, &standaloneRule); err != nil {
		t.Fatalf("parse prometheus-rules.yml: %v", err)
	}
	if len(standaloneRule.Groups) == 0 || !reflect.DeepEqual(crdRule.Spec.Groups, standaloneRule.Groups) {
		t.Fatalf("deploy/observability/prometheus-rules.yml has drifted from deploy/observability/prometheus-alerts.yaml spec.groups")
	}

	amBytes, err := os.ReadFile(filepath.Join(composeDir, "alertmanager.yml"))
	if err != nil {
		t.Fatalf("read alertmanager.yml: %v", err)
	}
	var amCfg map[string]any
	if err := yaml.Unmarshal(amBytes, &amCfg); err != nil {
		t.Fatalf("parse alertmanager.yml: %v", err)
	}
	if !strings.Contains(string(amBytes), "http://controlhub:8080/api/v1/alert-webhooks/<REPLACE_WITH_INTEGRATION_KEY>") {
		t.Fatalf("alertmanager.yml missing documented ControlHub alert webhook receiver literal placeholder")
	}
	if strings.Contains(string(amBytes), "${CONTROLHUB_ALERTMANAGER_") {
		t.Fatalf("alertmanager.yml must not use non-expanded ${...} env syntax")
	}
	if !strings.Contains(string(amBytes), "chown 65534:65534") {
		t.Fatalf("alertmanager.yml must document Linux UID 65534 ownership for token file")
	}

	dsBytes, err := os.ReadFile(filepath.Join(composeDir, "grafana", "provisioning", "datasources", "prometheus.yml"))
	if err != nil {
		t.Fatalf("read grafana datasource provisioning: %v", err)
	}
	var dsCfg struct {
		APIVersion  int `json:"apiVersion"`
		Datasources []struct {
			Name      string `json:"name"`
			Type      string `json:"type"`
			UID       string `json:"uid"`
			URL       string `json:"url"`
			IsDefault bool   `json:"isDefault"`
		} `json:"datasources"`
	}
	if err := yaml.Unmarshal(dsBytes, &dsCfg); err != nil {
		t.Fatalf("parse grafana datasource yaml: %v", err)
	}
	if dsCfg.APIVersion != 1 || len(dsCfg.Datasources) != 1 || dsCfg.Datasources[0].UID != "Prometheus" ||
		dsCfg.Datasources[0].Type != "prometheus" || dsCfg.Datasources[0].URL != "http://prometheus:9090" || !dsCfg.Datasources[0].IsDefault {
		t.Fatalf("unexpected grafana datasource config: %+v", dsCfg)
	}

	dashProvBytes, err := os.ReadFile(filepath.Join(composeDir, "grafana", "provisioning", "dashboards", "dashboards.yml"))
	if err != nil {
		t.Fatalf("read grafana dashboards provisioning: %v", err)
	}
	var dashProvCfg struct {
		APIVersion int `json:"apiVersion"`
		Providers  []struct {
			Name    string            `json:"name"`
			Type    string            `json:"type"`
			Options map[string]string `json:"options"`
		} `json:"providers"`
	}
	if err := yaml.Unmarshal(dashProvBytes, &dashProvCfg); err != nil {
		t.Fatalf("parse grafana dashboards yaml: %v", err)
	}
	if dashProvCfg.APIVersion != 1 || len(dashProvCfg.Providers) != 1 || dashProvCfg.Providers[0].Options["path"] != "/etc/grafana/dashboards" {
		t.Fatalf("unexpected grafana dashboard provider config: %+v", dashProvCfg)
	}

	// 3. Validate deploy/compose/.env.example and deploy/systemd/controlhub.env.example have zero real secrets and single-quoted DATABASE_DSN.
	composeEnvExamplePath := filepath.Join(composeDir, ".env.example")
	composeEnvExample := parseEnvFile(t, composeEnvExamplePath)
	assertEnvFileSourcesInPOSIXShell(t, composeEnvExamplePath, composeEnvExample["DATABASE_DSN"])
	if composeEnvExample["CONTROLHUB_IMAGE"] != wantControlHubImage {
		t.Fatalf("deploy/compose/.env.example CONTROLHUB_IMAGE = %q, want %s", composeEnvExample["CONTROLHUB_IMAGE"], wantControlHubImage)
	}
	if DefaultInitImage != composeEnvExample["CONTROLHUB_IMAGE"] {
		t.Fatalf("DefaultInitImage = %q, want %q matching deploy/compose/.env.example", DefaultInitImage, composeEnvExample["CONTROLHUB_IMAGE"])
	}
	for _, k := range []string{"MYSQL_PASSWORD", "MYSQL_ROOT_PASSWORD", "JWT_SECRET", "CONTROLHUB_BFF_SESSION_KEY", "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY", "CONTROLHUB_METRICS_TOKEN", "GRAFANA_ADMIN_PASSWORD"} {
		if !strings.HasPrefix(composeEnvExample[k], "REPLACE_ME") {
			t.Fatalf("deploy/compose/.env.example %s must be a REPLACE_ME placeholder, got %q", k, composeEnvExample[k])
		}
	}

	systemdEnvExamplePath := filepath.Join(systemdDir, "controlhub.env.example")
	systemdEnvBytes, err := os.ReadFile(systemdEnvExamplePath)
	if err != nil {
		t.Fatalf("read deploy/systemd/controlhub.env.example: %v", err)
	}
	systemdEnvExample, err := godotenv.UnmarshalBytes(systemdEnvBytes)
	if err != nil {
		t.Fatalf("parse deploy/systemd/controlhub.env.example: %v", err)
	}
	assertEnvFileSourcesInPOSIXShell(t, systemdEnvExamplePath, systemdEnvExample["DATABASE_DSN"])
	for _, k := range []string{"JWT_SECRET", "CONTROLHUB_BFF_SESSION_KEY", "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY", "CONTROLHUB_METRICS_TOKEN"} {
		if !strings.HasPrefix(systemdEnvExample[k], "REPLACE_ME") {
			t.Fatalf("deploy/systemd/controlhub.env.example %s must be a REPLACE_ME placeholder, got %q", k, systemdEnvExample[k])
		}
	}

	// 4. Validate deploy/systemd/controlhub.service matches RenderSystemdUnit() and contains required hardening directives.
	unitBytes, err := os.ReadFile(filepath.Join(systemdDir, "controlhub.service"))
	if err != nil {
		t.Fatalf("read deploy/systemd/controlhub.service: %v", err)
	}
	unitText := string(unitBytes)
	if unitText != RenderSystemdUnit() {
		t.Fatalf("deploy/systemd/controlhub.service has drifted from opscli.RenderSystemdUnit()")
	}
	for _, directive := range []string{
		"User=controlhub",
		"Group=controlhub",
		"EnvironmentFile=/etc/controlhub/controlhub.env",
		"ExecStartPre=/usr/local/bin/controlhub doctor",
		"ExecStart=/usr/local/bin/controlhub serve",
		"Restart=on-failure",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ProtectHome=yes",
		"PrivateTmp=yes",
		"ProtectKernelTunables=yes",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX",
	} {
		if !strings.Contains(unitText, directive) {
			t.Fatalf("deploy/systemd/controlhub.service missing hardening directive %q", directive)
		}
	}
}

func assertComposeContainerHardened(t *testing.T, name string, svc composeServiceSpec) {
	t.Helper()
	if !svc.ReadOnly {
		t.Fatalf("compose service %q must set read_only: true", name)
	}
	if !slices.Contains(svc.CapDrop, "ALL") {
		t.Fatalf("compose service %q must set cap_drop: [ALL], got %v", name, svc.CapDrop)
	}
	if !slices.Contains(svc.SecurityOpt, "no-new-privileges:true") {
		t.Fatalf("compose service %q must set security_opt: [no-new-privileges:true], got %v", name, svc.SecurityOpt)
	}
	if svc.User != "65532:65532" {
		t.Fatalf("compose service %q must run as non-root user 65532:65532, got %q", name, svc.User)
	}
}

func assertComposeVolumeReferencesExistingFile(t *testing.T, composeDir string, volumes []string, relSrc string) {
	t.Helper()
	found := false
	for _, v := range volumes {
		if strings.HasPrefix(v, relSrc+":") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("compose volumes %v missing expected mount source %q", volumes, relSrc)
	}
	absPath := filepath.Clean(filepath.Join(composeDir, relSrc))
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		t.Fatalf("compose volume source %q resolved to %q is missing or a directory: %v", relSrc, absPath, err)
	}
}
