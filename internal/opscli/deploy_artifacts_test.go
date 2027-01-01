package opscli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/oasdiff/yaml"

	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/version"
)

type stubDeployDBStats struct{}

func (stubDeployDBStats) Stats() sql.DBStats {
	return sql.DBStats{
		OpenConnections: 5,
		InUse:           2,
		Idle:            3,
		WaitCount:       1,
		WaitDuration:    5 * time.Millisecond,
	}
}

func repoRootDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// exportedControlHubMetrics instantiates the real metrics.Registry with all
// providers wired and extracts every controlhub_* metric name from actual
// Prometheus exposition output so observability rules/dashboards can never drift.
func exportedControlHubMetrics(t *testing.T) map[string]struct{} {
	t.Helper()
	zero := func() int64 { return 0 }
	reg := metrics.NewRegistry("0.8.0").
		WithDBStats(stubDeployDBStats{}).
		WithAuditCounters(zero, zero, zero).
		WithWebhookCounters(zero, zero, zero)
	reg.ObserveHTTP("GET", "/resources", 200, 15*time.Millisecond)

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)

	re := regexp.MustCompile(`(?m)^(controlhub_[a-zA-Z0-9_]+)(?:\{|\s)`)
	exported := make(map[string]struct{})
	for _, match := range re.FindAllStringSubmatch(buf.String(), -1) {
		exported[match[1]] = struct{}{}
	}
	if len(exported) < 10 {
		t.Fatalf("expected >= 10 exported controlhub_* metrics, got %d (%v)", len(exported), exported)
	}
	return exported
}

func TestHelmChartArtifactsValidAndSecure(t *testing.T) {
	root := repoRootDir(t)
	chartDir := filepath.Join(root, "charts", "controlhub")

	// 1. Chart.yaml must be valid YAML v2 matching internal/version.
	chartBytes, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
	if err != nil {
		t.Fatalf("read Chart.yaml: %v", err)
	}
	var chartMeta struct {
		APIVersion string `yaml:"apiVersion"`
		Name       string `yaml:"name"`
		Type       string `yaml:"type"`
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(chartBytes, &chartMeta); err != nil {
		t.Fatalf("parse Chart.yaml: %v", err)
	}
	if chartMeta.APIVersion != "v2" || chartMeta.Name != "controlhub" || chartMeta.Type != "application" ||
		chartMeta.Version != version.Bare() || chartMeta.AppVersion != version.Bare() {
		t.Fatalf("unexpected Chart.yaml metadata: %+v (want version/appVersion %q)", chartMeta, version.Bare())
	}

	// 2. values.yaml must parse cleanly and encode secure defaults.
	valuesBytes, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	if err != nil {
		t.Fatalf("read values.yaml: %v", err)
	}
	var values struct {
		ReplicaCount int `yaml:"replicaCount"`
		Image        struct {
			Repository string `yaml:"repository"`
		} `yaml:"image"`
		SecurityContext struct {
			AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
			ReadOnlyRootFilesystem   *bool `yaml:"readOnlyRootFilesystem"`
			RunAsNonRoot             *bool `yaml:"runAsNonRoot"`
		} `yaml:"securityContext"`
		Probes struct {
			Liveness  struct{ Path string } `yaml:"liveness"`
			Readiness struct{ Path string } `yaml:"readiness"`
		} `yaml:"probes"`
		MigrationJob struct {
			Enabled *bool `yaml:"enabled"`
		} `yaml:"migrationJob"`
		HealthCollector struct {
			Enabled                    *bool  `yaml:"enabled"`
			Schedule                   string `yaml:"schedule"`
			ConcurrencyPolicy          string `yaml:"concurrencyPolicy"`
			SuccessfulJobsHistoryLimit int    `yaml:"successfulJobsHistoryLimit"`
			FailedJobsHistoryLimit     int    `yaml:"failedJobsHistoryLimit"`
			Timeout                    string `yaml:"timeout"`
			Concurrency                int    `yaml:"concurrency"`
			TokenSecretKey             string `yaml:"tokenSecretKey"`
		} `yaml:"healthCollector"`
		K8sDiscoveryCollector struct {
			Enabled                    *bool  `yaml:"enabled"`
			Schedule                   string `yaml:"schedule"`
			ConcurrencyPolicy          string `yaml:"concurrencyPolicy"`
			SuccessfulJobsHistoryLimit int    `yaml:"successfulJobsHistoryLimit"`
			FailedJobsHistoryLimit     int    `yaml:"failedJobsHistoryLimit"`
			Timeout                    string `yaml:"timeout"`
			MaxItems                   int    `yaml:"maxItems"`
			AutoConfirm                *bool  `yaml:"autoConfirm"`
			CreateClusterRole          *bool  `yaml:"createClusterRole"`
			ServiceAccount             struct {
				Create    *bool  `yaml:"create"`
				Automount *bool  `yaml:"automount"`
				Name      string `yaml:"name"`
			} `yaml:"serviceAccount"`
			TokenSecretKey string `yaml:"tokenSecretKey"`
		} `yaml:"k8sDiscoveryCollector"`
		DeploymentInvestigation struct {
			Enabled               *bool  `yaml:"enabled"`
			PrometheusURL         string `yaml:"prometheusUrl"`
			PrometheusMetric      string `yaml:"prometheusMetric"`
			PrometheusErrorMetric string `yaml:"prometheusErrorMetric"`
		} `yaml:"deploymentInvestigation"`
		PersonalQueryTokens struct {
			Enabled *bool `yaml:"enabled"`
		} `yaml:"personalQueryTokens"`
		PGLockEvidence struct {
			Enabled *bool `yaml:"enabled"`
		} `yaml:"pgLockEvidence"`
		CatalogCollectorID string `yaml:"catalogCollectorId"`
		BuiltinScheduler   struct {
			Enabled           *bool  `yaml:"enabled"`
			PollInterval      string `yaml:"pollInterval"`
			LeaseDuration     string `yaml:"leaseDuration"`
			Concurrency       int    `yaml:"concurrency"`
			ProbeAllowPrivate *bool  `yaml:"probeAllowPrivate"`
			ProbeAllowCidrs   string `yaml:"probeAllowCidrs"`
		} `yaml:"builtinScheduler"`
		DBDiagnostics struct {
			AllowPrivate       *bool  `yaml:"allowPrivate"`
			AllowHardTerminate *bool  `yaml:"allowHardTerminate"`
			AllowCidrs         string `yaml:"allowCidrs"`
		} `yaml:"dbDiagnostics"`
		SQLExecution struct {
			WorkerEnabled *bool  `yaml:"workerEnabled"`
			AllowPrivate  *bool  `yaml:"allowPrivate"`
			AllowCidrs    string `yaml:"allowCidrs"`
			DeltaScope    struct {
				Enabled            *bool  `yaml:"enabled"`
				BaseURL            string `yaml:"baseUrl"`
				Preset             string `yaml:"preset"`
				Timeout            string `yaml:"timeout"`
				APITokenSecretName string `yaml:"apiTokenSecretName"`
				APITokenSecretKey  string `yaml:"apiTokenSecretKey"`
			} `yaml:"deltascope"`
		} `yaml:"sqlExecution"`
		DDLRunner struct {
			Enabled  *bool `yaml:"enabled"`
			Replicas int   `yaml:"replicas"`
			Image    struct {
				Repository string `yaml:"repository"`
				PullPolicy string `yaml:"pullPolicy"`
				Tag        string `yaml:"tag"`
			} `yaml:"image"`
			ControlHubURL         string `yaml:"controlhubUrl"`
			TokenSecretName       string `yaml:"tokenSecretName"`
			TokenSecretKey        string `yaml:"tokenSecretKey"`
			ImageDigest           string `yaml:"imageDigest"`
			AllowInsecureLocalDev *bool  `yaml:"allowInsecureLocalDev"`
		} `yaml:"ddlRunner"`
		KMS struct {
			Provider       string `yaml:"provider"`
			LegacyProvider string `yaml:"legacyProvider"`
			KeyID          string `yaml:"keyId"`
			LegacyKeyID    string `yaml:"legacyKeyId"`
			UnwrapCacheTTL string `yaml:"unwrapCacheTtl"`
			CAFile         string `yaml:"caFile"`
			ClientCertFile string `yaml:"clientCertFile"`
			ClientKeyFile  string `yaml:"clientKeyFile"`
			AllowLoopback  *bool  `yaml:"allowLoopback"`
			Vault          struct {
				Addr      string `yaml:"addr"`
				Mount     string `yaml:"mount"`
				Key       string `yaml:"key"`
				Namespace string `yaml:"namespace"`
				TokenFile string `yaml:"tokenFile"`
				Derived   *bool  `yaml:"derived"`
			} `yaml:"vault"`
			AWS struct {
				Region   string `yaml:"region"`
				KeyID    string `yaml:"keyId"`
				Endpoint string `yaml:"endpoint"`
			} `yaml:"aws"`
			HTTP struct {
				Endpoint string `yaml:"endpoint"`
				KeyID    string `yaml:"keyId"`
			} `yaml:"http"`
		} `yaml:"kms"`
	}
	if err := yaml.Unmarshal(valuesBytes, &values); err != nil {
		t.Fatalf("parse values.yaml: %v", err)
	}
	if values.Image.Repository != "ghcr.io/fanduzi/controlhub" || values.ReplicaCount < 2 {
		t.Fatalf("unexpected image/replicas defaults: repo=%q replicas=%d", values.Image.Repository, values.ReplicaCount)
	}
	if values.SecurityContext.AllowPrivilegeEscalation == nil || *values.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("values.yaml must default allowPrivilegeEscalation to false")
	}
	if values.SecurityContext.ReadOnlyRootFilesystem == nil || !*values.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("values.yaml must default readOnlyRootFilesystem to true")
	}
	if values.SecurityContext.RunAsNonRoot == nil || !*values.SecurityContext.RunAsNonRoot {
		t.Fatal("values.yaml must default runAsNonRoot to true")
	}
	if values.Probes.Liveness.Path != "/health" || values.Probes.Readiness.Path != "/readyz" {
		t.Fatalf("unexpected probe paths: liveness=%q readiness=%q", values.Probes.Liveness.Path, values.Probes.Readiness.Path)
	}
	if values.MigrationJob.Enabled == nil || !*values.MigrationJob.Enabled {
		t.Fatal("values.yaml must enable migrationJob by default")
	}
	if values.HealthCollector.Enabled == nil || *values.HealthCollector.Enabled {
		t.Fatal("values.yaml must default healthCollector.enabled to false")
	}
	if values.HealthCollector.Schedule != "*/5 * * * *" || values.HealthCollector.ConcurrencyPolicy != "Forbid" ||
		values.HealthCollector.SuccessfulJobsHistoryLimit != 3 || values.HealthCollector.FailedJobsHistoryLimit != 3 ||
		values.HealthCollector.Timeout != "3s" || values.HealthCollector.Concurrency != 8 ||
		values.HealthCollector.TokenSecretKey != "CONTROLHUB_COLLECTOR_TOKEN" {
		t.Fatalf("unexpected healthCollector defaults: %+v", values.HealthCollector)
	}
	if values.K8sDiscoveryCollector.Enabled == nil || *values.K8sDiscoveryCollector.Enabled {
		t.Fatal("values.yaml must default k8sDiscoveryCollector.enabled to false")
	}
	if values.K8sDiscoveryCollector.CreateClusterRole == nil || *values.K8sDiscoveryCollector.CreateClusterRole {
		t.Fatal("values.yaml must default k8sDiscoveryCollector.createClusterRole to false")
	}
	if values.K8sDiscoveryCollector.ServiceAccount.Create == nil || !*values.K8sDiscoveryCollector.ServiceAccount.Create {
		t.Fatal("values.yaml must default k8sDiscoveryCollector.serviceAccount.create to true")
	}
	if values.K8sDiscoveryCollector.ServiceAccount.Automount == nil || !*values.K8sDiscoveryCollector.ServiceAccount.Automount {
		t.Fatal("values.yaml must default k8sDiscoveryCollector.serviceAccount.automount to true")
	}
	if values.K8sDiscoveryCollector.ServiceAccount.Name != "" {
		t.Fatalf("values.yaml must default k8sDiscoveryCollector.serviceAccount.name to empty, got %q", values.K8sDiscoveryCollector.ServiceAccount.Name)
	}
	if values.K8sDiscoveryCollector.Schedule != "*/15 * * * *" || values.K8sDiscoveryCollector.ConcurrencyPolicy != "Forbid" ||
		values.K8sDiscoveryCollector.MaxItems != 500 || values.K8sDiscoveryCollector.TokenSecretKey != "CONTROLHUB_COLLECTOR_TOKEN" {
		t.Fatalf("unexpected k8sDiscoveryCollector defaults: %+v", values.K8sDiscoveryCollector)
	}
	if values.DeploymentInvestigation.Enabled == nil || *values.DeploymentInvestigation.Enabled {
		t.Fatal("values.yaml must default deploymentInvestigation.enabled to false")
	}
	if values.DeploymentInvestigation.PrometheusURL != "" || values.DeploymentInvestigation.PrometheusMetric != "" || values.DeploymentInvestigation.PrometheusErrorMetric != "" {
		t.Fatalf("values.yaml must default deploymentInvestigation prometheus fields to empty: %+v", values.DeploymentInvestigation)
	}
	if values.PersonalQueryTokens.Enabled == nil || *values.PersonalQueryTokens.Enabled {
		t.Fatal("values.yaml must default personalQueryTokens.enabled to false")
	}
	if values.PGLockEvidence.Enabled == nil || *values.PGLockEvidence.Enabled {
		t.Fatal("values.yaml must default pgLockEvidence.enabled to false")
	}
	if values.CatalogCollectorID != "" {
		t.Fatalf("values.yaml must default catalogCollectorId to empty, got %q", values.CatalogCollectorID)
	}
	if values.BuiltinScheduler.Enabled == nil || !*values.BuiltinScheduler.Enabled ||
		values.BuiltinScheduler.PollInterval != "10s" ||
		values.BuiltinScheduler.LeaseDuration != "60s" ||
		values.BuiltinScheduler.Concurrency != 8 ||
		values.BuiltinScheduler.ProbeAllowPrivate == nil || *values.BuiltinScheduler.ProbeAllowPrivate ||
		values.BuiltinScheduler.ProbeAllowCidrs != "" {
		t.Fatalf("unexpected builtinScheduler defaults in values.yaml: %+v", values.BuiltinScheduler)
	}
	if values.DBDiagnostics.AllowPrivate == nil || !*values.DBDiagnostics.AllowPrivate ||
		values.DBDiagnostics.AllowHardTerminate == nil || *values.DBDiagnostics.AllowHardTerminate ||
		values.DBDiagnostics.AllowCidrs != "" {
		t.Fatalf("unexpected dbDiagnostics defaults in values.yaml: %+v", values.DBDiagnostics)
	}
	if values.SQLExecution.WorkerEnabled == nil || !*values.SQLExecution.WorkerEnabled ||
		values.SQLExecution.AllowPrivate == nil || !*values.SQLExecution.AllowPrivate ||
		values.SQLExecution.AllowCidrs != "" ||
		values.SQLExecution.DeltaScope.Enabled == nil || *values.SQLExecution.DeltaScope.Enabled ||
		values.SQLExecution.DeltaScope.BaseURL != "" ||
		values.SQLExecution.DeltaScope.Preset != "safety" ||
		values.SQLExecution.DeltaScope.Timeout != "3s" ||
		values.SQLExecution.DeltaScope.APITokenSecretName != "controlhub-deltascope-secret" ||
		values.SQLExecution.DeltaScope.APITokenSecretKey != "CONTROLHUB_DELTASCOPE_API_TOKEN" {
		t.Fatalf("unexpected sqlExecution defaults in values.yaml: %+v", values.SQLExecution)
	}
	if values.DDLRunner.Enabled == nil || *values.DDLRunner.Enabled ||
		values.DDLRunner.Replicas != 1 ||
		values.DDLRunner.Image.Repository != "ghcr.io/fanduzi/controlhub-ddl-runner" ||
		values.DDLRunner.TokenSecretName != "controlhub-ddl-runner-secret" ||
		values.DDLRunner.TokenSecretKey != "CONTROLHUB_DDL_RUNNER_TOKEN" ||
		values.DDLRunner.ImageDigest != "" ||
		values.DDLRunner.AllowInsecureLocalDev == nil || *values.DDLRunner.AllowInsecureLocalDev {
		t.Fatalf("unexpected ddlRunner defaults in values.yaml: %+v", values.DDLRunner)
	}
	if values.KMS.Provider != "env" || values.KMS.LegacyProvider != "" || values.KMS.KeyID != "" ||
		values.KMS.UnwrapCacheTTL != "60s" || values.KMS.CAFile != "" ||
		values.KMS.AllowLoopback == nil || *values.KMS.AllowLoopback ||
		values.KMS.Vault.Mount != "transit" || values.KMS.Vault.Addr != "" ||
		values.KMS.Vault.Derived == nil || *values.KMS.Vault.Derived ||
		values.KMS.AWS.Region != "" || values.KMS.AWS.KeyID != "" ||
		values.KMS.HTTP.Endpoint != "" || values.KMS.HTTP.KeyID != "" {
		t.Fatalf("unexpected kms defaults in values.yaml: %+v", values.KMS)
	}
	// Verify zero KMS secret fields exist in values.yaml (ADR-9: all KMS credentials strictly in existingSecret).
	var rawValues map[string]any
	if err := yaml.Unmarshal(valuesBytes, &rawValues); err != nil {
		t.Fatalf("parse raw values.yaml: %v", err)
	}
	if kmsRaw, ok := rawValues["kms"].(map[string]any); ok {
		for _, section := range []string{"vault", "aws", "http"} {
			if sub, ok := kmsRaw[section].(map[string]any); ok {
				for k := range sub {
					lk := strings.ToLower(k)
					if lk == "token" || strings.Contains(lk, "secret") || strings.Contains(lk, "accesskey") {
						t.Fatalf("values.yaml kms.%s must NEVER expose secret field %q (keep strictly in existingSecret)", section, k)
					}
				}
			}
		}
	}
	if dbDiagRaw, ok := rawValues["dbDiagnostics"].(map[string]any); ok {
		for k := range dbDiagRaw {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "dsn") || strings.Contains(lk, "password") {
				t.Fatalf("values.yaml dbDiagnostics must NEVER expose secret field %q (keep strictly in existingSecret)", k)
			}
		}
	}

	// 3. Required templates must exist, have balanced Helm delimiters, and enforce security/probe/hook contracts.
	requiredTemplates := []string{
		"_helpers.tpl",
		"collector-cronjob.yaml",
		"ddl-runner-deployment.yaml",
		"k8s-discovery-cronjob.yaml",
		"deployment.yaml",
		"migration-job.yaml",
		"service.yaml",
		"ingress.yaml",
		"hpa.yaml",
		"pdb.yaml",
		"serviceaccount.yaml",
		"servicemonitor.yaml",
		"NOTES.txt",
	}
	for _, name := range requiredTemplates {
		raw, err := os.ReadFile(filepath.Join(chartDir, "templates", name))
		if err != nil {
			t.Fatalf("read template %s: %v", name, err)
		}
		text := string(raw)
		if strings.TrimSpace(text) == "" {
			t.Fatalf("template %s is empty", name)
		}
		if opens, closes := strings.Count(text, "{{"), strings.Count(text, "}}"); opens != closes {
			t.Fatalf("template %s has unbalanced Helm delimiters: {{=%d }}=%d", name, opens, closes)
		}
	}

	deployBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "deployment.yaml"))
	deployText := string(deployBytes)
	for _, want := range []string{
		"/health",
		"/readyz",
		"readOnlyRootFilesystem",
		"allowPrivilegeEscalation",
		"runAsNonRoot",
		"CONTROLHUB_DEPLOYMENT_INVESTIGATION",
		"CONTROLHUB_PERSONAL_QUERY_TOKENS",
		"CONTROLHUB_PG_LOCK_EVIDENCE",
		"CONTROLHUB_CATALOG_COLLECTOR_ID",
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
		"CONTROLHUB_DELTASCOPE_API_TOKEN",
		"CONTROLHUB_KMS_PROVIDER",
		"CONTROLHUB_KMS_KEY_ID",
		"CONTROLHUB_KMS_UNWRAP_CACHE_TTL",
		"CONTROLHUB_KMS_VAULT_ADDR",
		"CONTROLHUB_KMS_VAULT_TOKEN_FILE",
		"CONTROLHUB_KMS_AWS_REGION",
		"CONTROLHUB_KMS_AWS_KEY_ID",
		"CONTROLHUB_KMS_HTTP_ENDPOINT",
		"CONTROLHUB_KMS_HTTP_KEY_ID",
		"CONTROLHUB_KMS_CA_FILE",
		"CONTROLHUB_KMS_ALLOW_LOOPBACK",
		`ne (toString .Values.kms.unwrapCacheTtl) ""`,
		".Values.extraVolumeMounts",
		".Values.extraVolumes",
	} {
		if !strings.Contains(deployText, want) {
			t.Fatalf("deployment.yaml missing required clause %q", want)
		}
	}
	// ADR-9: deployment.yaml must NEVER render KMS secret tokens or insecure-HTTP bypass from Helm values.
	// ADR-9: deployment.yaml must NEVER render KMS secret tokens or insecure-HTTP bypass from Helm values.
	for _, forbiddenEnv := range []string{
		"CONTROLHUB_KMS_VAULT_TOKEN\"",
		"CONTROLHUB_KMS_VAULT_TOKEN\n",
		"CONTROLHUB_KMS_AWS_ACCESS_KEY_ID",
		"CONTROLHUB_KMS_AWS_SECRET_ACCESS_KEY",
		"CONTROLHUB_KMS_AWS_SESSION_TOKEN",
		"CONTROLHUB_KMS_HTTP_TOKEN",
		"CONTROLHUB_KMS_ALLOW_INSECURE_HTTP",
	} {
		if strings.Contains(deployText, forbiddenEnv) {
			t.Fatalf("deployment.yaml must NEVER render forbidden KMS secret/insecure env %q from values.yaml", forbiddenEnv)
		}
	}
	// Dedicated companion secret isolation: API Deployment must never reference CONTROLHUB_DDL_RUNNER_TOKEN
	// or fall back to existingSecret for DeltaScope token.
	if strings.Contains(deployText, "CONTROLHUB_DDL_RUNNER_TOKEN") {
		t.Fatal("deployment.yaml must NEVER inject CONTROLHUB_DDL_RUNNER_TOKEN into API pods")
	}
	if strings.Contains(deployText, "default .Values.existingSecret .Values.sqlExecution.deltascope.apiTokenSecretName") {
		t.Fatal("deployment.yaml must use dedicated sqlExecution.deltascope.apiTokenSecretName, never falling back to existingSecret")
	}

	migBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "migration-job.yaml"))
	migText := string(migBytes)
	for _, want := range []string{"pre-install,pre-upgrade", "before-hook-creation", `"migrate"`, `"up"`} {
		if !strings.Contains(migText, want) {
			t.Fatalf("migration-job.yaml missing required clause %q", want)
		}
	}

	cjBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "collector-cronjob.yaml"))
	cjText := string(cjBytes)
	for _, want := range []string{
		"apiVersion: batch/v1",
		"kind: CronJob",
		"readOnlyRootFilesystem",
		"allowPrivilegeEscalation",
		"runAsNonRoot",
		`"collect"`,
		`"health"`,
		"CONTROLHUB_COLLECTOR_TOKEN",
		"secretKeyRef",
	} {
		if !strings.Contains(cjText, want) {
			t.Fatalf("collector-cronjob.yaml missing required clause %q", want)
		}
	}

	k8sBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "k8s-discovery-cronjob.yaml"))
	k8sText := string(k8sBytes)
	for _, want := range []string{
		"apiVersion: v1",
		"kind: ServiceAccount",
		"controlhub.k8sDiscoveryServiceAccountName",
		"apiVersion: batch/v1",
		"kind: CronJob",
		"kind: ClusterRole",
		"kind: ClusterRoleBinding",
		`"nodes", "services"`,
		`"deployments", "statefulsets"`,
		`"ingresses"`,
		`"get", "list"`,
		`"collect"`,
		`"k8s"`,
		"CONTROLHUB_COLLECTOR_TOKEN",
		"secretKeyRef",
	} {
		if !strings.Contains(k8sText, want) {
			t.Fatalf("k8s-discovery-cronjob.yaml missing required clause %q", want)
		}
	}
	// Main API server ServiceAccount MUST NEVER be bound to the discovery ClusterRole or CronJob.
	if strings.Contains(k8sText, "controlhub.serviceAccountName") {
		t.Fatal("k8s-discovery-cronjob.yaml must use the dedicated discovery ServiceAccount (controlhub.k8sDiscoveryServiceAccountName), never controlhub.serviceAccountName")
	}
	helpersBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "_helpers.tpl"))
	if !strings.Contains(string(helpersBytes), `define "controlhub.k8sDiscoveryServiceAccountName"`) {
		t.Fatal("_helpers.tpl must define controlhub.k8sDiscoveryServiceAccountName")
	}
	for _, forbidden := range []string{`"secrets"`, `"configmaps"`, `"pods"`, `"delete"`, `"patch"`, `"create"`} {
		if strings.Contains(k8sText, forbidden) {
			t.Fatalf("k8s-discovery-cronjob.yaml must NEVER grant forbidden RBAC resource/verb %s", forbidden)
		}
	}

	ddlBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "ddl-runner-deployment.yaml"))
	ddlText := string(ddlBytes)
	for _, want := range []string{
		"apiVersion: apps/v1",
		"kind: Deployment",
		`include "controlhub.ddlRunnerLabels"`,
		`include "controlhub.ddlRunnerSelectorLabels"`,
		`include "controlhub.ddlRunnerImageTag"`,
		"replicas: {{ .Values.ddlRunner.replicas }}",
		"runAsUser: 65532",
		"runAsGroup: 65532",
		"readOnlyRootFilesystem: true",
		"allowPrivilegeEscalation: false",
		"runAsNonRoot: true",
		"emptyDir: {}",
		"mountPath: /tmp",
		"CONTROLHUB_DDL_RUNNER_TOKEN",
		"CONTROLHUB_DDL_RUNNER_WORK_DIR",
		"CONTROLHUB_DDL_RUNNER_IMAGE_DIGEST",
		"secretKeyRef",
	} {
		if !strings.Contains(ddlText, want) {
			t.Fatalf("ddl-runner-deployment.yaml missing required clause %q", want)
		}
	}
	// Runner Deployment MUST use distinct selector labels so runner pods never match API Service or PDB,
	// MUST isolate its token Secret from existingSecret, and MUST allow scaling to replicas=0.
	for _, forbidden := range []string{
		`include "controlhub.selectorLabels"`,
		`include "controlhub.labels"`,
		".Values.existingSecret",
		".Values.ddlRunner.replicas | default 1",
	} {
		if strings.Contains(ddlText, forbidden) {
			t.Fatalf("ddl-runner-deployment.yaml must NEVER contain %q", forbidden)
		}
	}
	pdbBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "pdb.yaml"))
	svcBytes, _ := os.ReadFile(filepath.Join(chartDir, "templates", "service.yaml"))
	if !strings.Contains(string(pdbBytes), `include "controlhub.selectorLabels"`) || !strings.Contains(string(svcBytes), `include "controlhub.selectorLabels"`) {
		t.Fatal("pdb.yaml and service.yaml must preserve controlhub.selectorLabels")
	}
	if !strings.Contains(string(helpersBytes), `define "controlhub.ddlRunnerSelectorLabels"`) || !strings.Contains(string(helpersBytes), `define "controlhub.ddlRunnerImageTag"`) {
		t.Fatal("_helpers.tpl must define controlhub.ddlRunnerSelectorLabels and controlhub.ddlRunnerImageTag")
	}
}

func TestObservabilityPackValidAndMetricsMatchRegistry(t *testing.T) {
	root := repoRootDir(t)
	exported := exportedControlHubMetrics(t)
	metricRefRe := regexp.MustCompile(`\bcontrolhub_[a-zA-Z0-9_]+\b`)

	// 1. Validate prometheus-alerts.yaml structure and metric names.
	alertsBytes, err := os.ReadFile(filepath.Join(root, "deploy", "observability", "prometheus-alerts.yaml"))
	if err != nil {
		t.Fatalf("read prometheus-alerts.yaml: %v", err)
	}
	var promRule struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Spec       struct {
			Groups []struct {
				Name  string `yaml:"name"`
				Rules []struct {
					Alert string `yaml:"alert"`
					Expr  string `yaml:"expr"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(alertsBytes, &promRule); err != nil {
		t.Fatalf("parse prometheus-alerts.yaml: %v", err)
	}
	if promRule.Kind != "PrometheusRule" || len(promRule.Spec.Groups) == 0 {
		t.Fatalf("unexpected PrometheusRule: kind=%q groups=%d", promRule.Kind, len(promRule.Spec.Groups))
	}
	alertCount := 0
	for _, g := range promRule.Spec.Groups {
		for _, r := range g.Rules {
			if r.Alert == "" || strings.TrimSpace(r.Expr) == "" {
				t.Fatalf("group %q contains incomplete alert rule: %+v", g.Name, r)
			}
			alertCount++
			for _, m := range metricRefRe.FindAllString(r.Expr, -1) {
				if _, ok := exported[m]; !ok {
					t.Fatalf("prometheus alert %q references unknown metric %q (not exported by internal/metrics)", r.Alert, m)
				}
			}
		}
	}
	if alertCount < 5 {
		t.Fatalf("expected >= 5 alert rules, got %d", alertCount)
	}

	// 2. Validate grafana-dashboard.json structure and metric names.
	dashBytes, err := os.ReadFile(filepath.Join(root, "deploy", "observability", "grafana-dashboard.json"))
	if err != nil {
		t.Fatalf("read grafana-dashboard.json: %v", err)
	}
	var dashboard struct {
		Title  string `json:"title"`
		Panels []struct {
			Type    string `json:"type"`
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(dashBytes, &dashboard); err != nil {
		t.Fatalf("parse grafana-dashboard.json: %v", err)
	}
	if dashboard.Title == "" || len(dashboard.Panels) < 5 {
		t.Fatalf("unexpected Grafana dashboard: title=%q panels=%d", dashboard.Title, len(dashboard.Panels))
	}
	for _, p := range dashboard.Panels {
		if p.Title == "" {
			t.Fatalf("Grafana panel missing title: %+v", p)
		}
		if p.Type == "row" {
			continue
		}
		if len(p.Targets) == 0 {
			t.Fatalf("Grafana panel missing targets: %+v", p)
		}
		for _, tgt := range p.Targets {
			if strings.TrimSpace(tgt.Expr) == "" {
				t.Fatalf("Grafana panel %q has empty PromQL expr", p.Title)
			}
			for _, m := range metricRefRe.FindAllString(tgt.Expr, -1) {
				if _, ok := exported[m]; !ok {
					t.Fatalf("Grafana panel %q references unknown metric %q (not exported by internal/metrics)", p.Title, m)
				}
			}
		}
	}
}

func TestReleaseWorkflowSupplyChainValid(t *testing.T) {
	root := repoRootDir(t)
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release.yml: %v", err)
	}
	var wf struct {
		Name        string            `yaml:"name"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Steps []struct {
				ID   string         `yaml:"id"`
				Name string         `yaml:"name"`
				Uses string         `yaml:"uses"`
				With map[string]any `yaml:"with"`
				Run  string         `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse release.yml YAML: %v", err)
	}
	for _, perm := range []string{"contents", "packages", "id-token", "attestations"} {
		if wf.Permissions[perm] != "write" {
			t.Fatalf("release.yml permissions.%s = %q, want write", perm, wf.Permissions[perm])
		}
	}
	job, ok := wf.Jobs["release-single-binary"]
	if !ok || len(job.Steps) == 0 {
		t.Fatal("release.yml missing release-single-binary job steps")
	}

	var (
		hasSBOM             bool
		hasHelmSetup        bool
		hasHelmPackage      bool
		hasHelmPushID       bool
		hasHelmChecksums    bool
		hasBinaryTgzAttest  bool
		hasDockerPushID     bool
		hasDDLRunnerPushID  bool
		attestCount         int
		registryAttestCount int
		hasCosignInstall    bool
		hasCosignSign       bool
	)
	for _, step := range job.Steps {
		if step.Uses == "anchore/sbom-action@v0" && step.With["format"] == "spdx-json" {
			hasSBOM = true
		}
		if step.Uses == "azure/setup-helm@v5" && step.With["version"] == "v3.17.3" {
			hasHelmSetup = true
		}
		if strings.Contains(step.Run, "helm lint charts/controlhub") && strings.Contains(step.Run, "helm package charts/controlhub") {
			hasHelmPackage = true
		}
		if step.ID == "helm_push" && strings.Contains(step.Run, "helm push") && strings.Contains(step.Run, "oci://ghcr.io/${OWNER_LC}/charts") {
			hasHelmPushID = true
		}
		if strings.Contains(step.Run, "sha256sum") && strings.Contains(step.Run, "controlhub-*.tgz") {
			hasHelmChecksums = true
		}
		if step.Uses == "docker/build-push-action@v7" && step.ID == "docker_push" {
			hasDockerPushID = true
		}
		if step.Uses == "docker/build-push-action@v7" && step.ID == "ddl_runner_docker_push" && step.With["file"] == "Dockerfile.ddl-runner" {
			hasDDLRunnerPushID = true
		}
		if step.Uses == "actions/attest@v4" {
			attestCount++
			if sp, ok := step.With["subject-path"].(string); ok && strings.Contains(sp, "dist-release/controlhub-*.tgz") {
				hasBinaryTgzAttest = true
			}
			if pushReg, ok := step.With["push-to-registry"].(bool); ok && pushReg {
				registryAttestCount++
				csr, hasCSR := step.With["create-storage-record"].(bool)
				if !hasCSR || csr {
					t.Fatalf("release.yml registry attestation step %q must set create-storage-record: false", step.Name)
				}
			}
		}
		if step.Uses == "sigstore/cosign-installer@v4.1.4" {
			hasCosignInstall = true
		}
		if strings.Contains(step.Run, "cosign sign --yes") {
			hasCosignSign = true
		}
	}
	if !hasSBOM {
		t.Fatal("release.yml missing anchore/sbom-action@v0 spdx-json step")
	}
	if !hasHelmSetup {
		t.Fatal("release.yml missing azure/setup-helm@v5 (v3.17.3) step")
	}
	if !hasHelmPackage {
		t.Fatal("release.yml missing helm lint + helm package step")
	}
	if !hasHelmPushID {
		t.Fatal("release.yml missing id: helm_push step pushing to oci://ghcr.io/${OWNER_LC}/charts")
	}
	if !hasHelmChecksums {
		t.Fatal("release.yml SHA256SUMS.txt step must include controlhub-*.tgz")
	}
	if !hasBinaryTgzAttest {
		t.Fatal("release.yml binary provenance attestation must include dist-release/controlhub-*.tgz")
	}
	if !hasDockerPushID {
		t.Fatal("release.yml docker/build-push-action@v7 step missing id: docker_push")
	}
	if !hasDDLRunnerPushID {
		t.Fatal("release.yml docker/build-push-action@v7 step missing id: ddl_runner_docker_push for Dockerfile.ddl-runner")
	}
	if attestCount < 5 {
		t.Fatalf("release.yml expected >= 5 actions/attest@v4 steps (binary/tgz provenance + binary SBOM + image provenance + image SBOM + OCI Helm chart provenance), got %d", attestCount)
	}
	if registryAttestCount < 3 {
		t.Fatalf("release.yml expected >= 3 registry-pushed attestations with create-storage-record: false, got %d", registryAttestCount)
	}
	if !hasCosignInstall || !hasCosignSign {
		t.Fatalf("release.yml missing keyless Cosign signing (install=%v sign=%v)", hasCosignInstall, hasCosignSign)
	}
}

func TestBackendWorkflowsUseNode24NativeActions(t *testing.T) {
	root := repoRootDir(t)
	requiredMajor := map[string]string{
		"actions/checkout":           "v7",
		"actions/setup-go":           "v7",
		"actions/setup-node":         "v7",
		"actions/upload-artifact":    "v7",
		"docker/setup-buildx-action": "v4",
		"docker/login-action":        "v4",
		"docker/build-push-action":   "v7",
		"azure/setup-helm":           "v5",
	}

	workflows := []string{
		filepath.Join(root, ".github", "workflows", "backend-ci.yml"),
		filepath.Join(root, ".github", "workflows", "release.yml"),
	}
	seenActions := make(map[string]int)
	for _, wfPath := range workflows {
		raw, err := os.ReadFile(wfPath)
		if err != nil {
			t.Fatalf("read %s: %v", wfPath, err)
		}
		var wf struct {
			Jobs map[string]struct {
				Steps []struct {
					Name string `yaml:"name"`
					Uses string `yaml:"uses"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("parse %s: %v", wfPath, err)
		}
		for jobID, job := range wf.Jobs {
			for _, step := range job.Steps {
				if step.Uses == "" {
					continue
				}
				action, ref, ok := strings.Cut(step.Uses, "@")
				if !ok {
					t.Fatalf("%s job %s step %q has unpinned uses %q", filepath.Base(wfPath), jobID, step.Name, step.Uses)
				}
				seenActions[action]++
				if wantMajor, tracked := requiredMajor[action]; tracked && ref != wantMajor {
					t.Fatalf("%s job %s uses %s@%s, want Node 24-native %s@%s", filepath.Base(wfPath), jobID, action, ref, action, wantMajor)
				}
			}
		}
	}
	for action := range requiredMajor {
		if seenActions[action] == 0 {
			t.Fatalf("expected at least one usage of %s across backend workflows", action)
		}
	}
}

func TestSingleBinaryDockerfileAvoidsDuplicateZoneinfo(t *testing.T) {
	root := repoRootDir(t)

	dockerfileRaw, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	for _, line := range strings.Split(string(dockerfileRaw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "/usr/share/zoneinfo") {
			t.Fatalf("Dockerfile must not copy /usr/share/zoneinfo (duplicates embedded time/tzdata): %s", trimmed)
		}
	}

	fset := token.NewFileSet()
	mainFile, err := parser.ParseFile(fset, filepath.Join(root, "cmd", "server", "main.go"), nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse cmd/server/main.go imports: %v", err)
	}
	foundTzdataImport := false
	for _, imp := range mainFile.Imports {
		importPath, unquoteErr := strconv.Unquote(imp.Path.Value)
		if unquoteErr != nil {
			continue
		}
		if importPath == "time/tzdata" && imp.Name != nil && imp.Name.Name == "_" {
			foundTzdataImport = true
			break
		}
	}
	if !foundTzdataImport {
		t.Fatalf("cmd/server/main.go must contain an active blank import _ \"time/tzdata\" so scratch runtime needs no /usr/share/zoneinfo")
	}

	for _, tz := range []string{"Asia/Shanghai", "America/New_York", "Europe/Berlin"} {
		if _, err := time.LoadLocation(tz); err != nil {
			t.Fatalf("time.LoadLocation(%q) failed: %v", tz, err)
		}
	}
}
