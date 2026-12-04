//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	mobynet "github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

const investigationPrometheusImage = "prom/prometheus:v3.5.0"

// One bounded latency rollup must come from a live Prometheus that actually
// scraped the service, with samples on both sides of the selected deployment.
func TestInvestigationLatencyFromLivePrometheus(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("investigation_metrics")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail, editorEmail = "m11-metrics-admin@example.invalid", "m11-metrics-editor@example.invalid"
	insertAuthzTestUser(t, db, adminEmail, "admin")
	insertAuthzTestUser(t, db, editorEmail, "editor")
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	create := func(name, subtype string, environment uint64) uint64 {
		t.Helper()
		resource, err := mysql.NewResourceRepository(db).CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeService, ResourceSubtype: subtype, Name: name, DisplayName: name,
			EnvironmentID: environment, OwnerID: owner, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resource.ID
	}
	service := create("m11-metrics-prometheus", "api", envStaging)
	unscraped := create("m11-unscraped-api", "api", envStaging)

	prometheusURL := startInvestigationPrometheus(t, service, envStaging)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	driveTraffic(ctx, t, prometheusURL, 35*time.Second)

	cfg := config.Config{
		JWTSecret:                       authzIntegrationSecret,
		DeploymentInvestigation:         true,
		InvestigationMetricsMetric:      "prometheus_http_request_duration_seconds_bucket",
		InvestigationMetricsErrorMetric: "prometheus_http_requests_total",
	}
	parsed, err := url.Parse(prometheusURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.InvestigationMetricsURL = parsed
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	deployedAt := time.Now().UTC().Truncate(time.Microsecond)
	source := prometheusFixtureSource(t, prometheusURL, "3.5.0")
	body, err := json.Marshal(model.DeploymentReceipt{EventID: "m11-metrics-1", ServiceID: service, EnvironmentID: envStaging, DeployedAt: deployedAt, SourceURL: source})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", admin, string(body)); rec.Code != http.StatusOK {
		t.Fatalf("recording the receipt returned %d", rec.Code)
	}
	// Samples must keep arriving after the deployment so both sides are real.
	driveTraffic(ctx, t, prometheusURL, 20*time.Second)

	read := func(id uint64, event string) model.ServiceInvestigation {
		t.Helper()
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/service-investigation?deployment=%s", id, event), editor)
		if rec.Code != http.StatusOK {
			t.Fatalf("investigation returned %d: %s", rec.Code, rec.Body.String())
		}
		var result model.ServiceInvestigation
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	second, err := json.Marshal(model.DeploymentReceipt{EventID: "m11-metrics-2", ServiceID: unscraped, EnvironmentID: envStaging, DeployedAt: deployedAt, SourceURL: source})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", admin, string(second)); rec.Code != http.StatusOK {
		t.Fatalf("recording the unscraped receipt returned %d", rec.Code)
	}
	result := read(service, "m11-metrics-1")
	latency := result.Latency
	if latency == nil {
		t.Fatal("the selected receipt must carry its latency evidence")
	}
	if latency.State != "available" || latency.SampledAt == nil {
		t.Fatalf("state=%s sampledAt=%v, want live samples", latency.State, latency.SampledAt)
	}
	if latency.Source != "Prometheus" || latency.Metric != "prometheus_http_request_duration_seconds_bucket" || latency.StepSeconds != 15 {
		t.Fatalf("evidence must name its source, metric and step: %+v", latency)
	}
	if !latency.Start.Equal(deployedAt.Add(-15*time.Minute).Truncate(time.Second)) || latency.End.Before(deployedAt) {
		t.Fatalf("window must centre on the deployment: %s..%s", latency.Start, latency.End)
	}
	deploySecond := deployedAt.Truncate(time.Second)
	var before, after int
	for _, point := range latency.Points {
		if point.At.Before(latency.Start) || point.At.After(time.Now().UTC()) || point.Seconds <= 0 {
			t.Fatalf("sample outside the recorded window or not a positive latency: %+v", point)
		}
		if point.At.Before(deploySecond) {
			before++
		} else {
			after++
		}
	}
	if before == 0 || after == 0 {
		t.Fatalf("expected real samples on both sides of the deployment, before=%d after=%d of %d", before, after, len(latency.Points))
	}
	errorRate := result.ErrorRate
	if errorRate == nil || errorRate.State != "available" || errorRate.SampledAt == nil || errorRate.Metric != "prometheus_http_requests_total" || len(errorRate.Points) == 0 {
		t.Fatalf("expected live error-rate samples alongside latency, got %+v", errorRate)
	}
	var errBefore, errAfter int
	for _, point := range errorRate.Points {
		if point.At.Before(errorRate.Start) || point.At.After(time.Now().UTC()) || point.Ratio < 0 || point.Ratio > 1 {
			t.Fatalf("invalid error-rate point: %+v", point)
		}
		if point.At.Before(deploySecond) {
			errBefore++
		} else {
			errAfter++
		}
	}
	if errBefore == 0 || errAfter == 0 {
		t.Fatalf("expected error-rate samples on both sides of deployment, before=%d after=%d", errBefore, errAfter)
	}
	other := read(unscraped, "m11-metrics-2")
	if other.Latency == nil || other.Latency.State != "no_data" || len(other.Latency.Points) != 0 {
		t.Fatalf("a service Prometheus never scraped must report no data, got %+v", other.Latency)
	}
	if other.ErrorRate == nil || other.ErrorRate.State != "no_data" || len(other.ErrorRate.Points) != 0 {
		t.Fatalf("an unscraped service must report no_data for error rate, got %+v", other.ErrorRate)
	}
}

// startInvestigationPrometheus runs Prometheus scraping itself so the samples
// are produced by Prometheus's own instrumentation, relabelled with the
// service identity the investigation binds to.
func startInvestigationPrometheus(t *testing.T, serviceID, environmentID uint64) string {
	t.Helper()
	_, address := startInvestigationPrometheusVersion(t, serviceID, environmentID, investigationPrometheusImage, "")
	return address
}

func startInvestigationPrometheusVersion(t *testing.T, serviceID, environmentID uint64, image, volumeFrom string) (testcontainers.Container, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	configPath := filepath.Join(t.TempDir(), "prometheus.yml")
	config := fmt.Sprintf(`global:
  scrape_interval: 1s
scrape_configs:
  - job_name: self
    static_configs:
      - targets: ["127.0.0.1:9090"]
    metric_relabel_configs:
      - action: replace
        target_label: controlhub_service_id
        replacement: "%d"
      - action: replace
        target_label: controlhub_environment_id
        replacement: "%d"
`, serviceID, environmentID)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			Cmd:          []string{"--config.file=/etc/prometheus/prometheus.yml", "--storage.tsdb.path=/prometheus", "--storage.tsdb.retention.time=10m"},
			ExposedPorts: []string{"9090/tcp"},
			ConfigModifier: func(c *containertypes.Config) {
				c.Healthcheck = &containertypes.HealthConfig{
					Test:     []string{"CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:9090/-/ready"},
					Interval: time.Second, Timeout: time.Second, Retries: 3,
				}
			},
			HostConfigModifier: func(hc *containertypes.HostConfig) {
				if volumeFrom != "" {
					hc.VolumesFrom = []string{volumeFrom}
				}
				hc.PortBindings = mobynet.PortMap{
					mobynet.MustParsePort("9090/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1")}},
				}
			},
			Files:      []testcontainers.ContainerFile{{HostFilePath: configPath, ContainerFilePath: "/etc/prometheus/prometheus.yml", FileMode: 0o644}},
			Labels:     map[string]string{"controlhub.test-scope": "m11-investigation-metrics"},
			WaitingFor: wait.ForHealthCheck().WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	if container != nil {
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopCancel()
			if err := container.Terminate(stopCtx); err != nil {
				t.Errorf("terminating the Prometheus fixture: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("starting the Prometheus fixture: %v", err)
	}
	port, err := container.MappedPort(ctx, "9090/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return container, "http://127.0.0.1:" + strconv.Itoa(int(port.Num()))
}

// prometheusFixtureSource ties the receipt to the commit reported by the sampled service.
func prometheusFixtureSource(t *testing.T, base, version string) string {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(base + "/api/v1/status/buildinfo")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var info struct {
		Data struct{ Version, Revision string }
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&info) != nil || info.Data.Version != version || len(info.Data.Revision) != 40 {
		t.Fatal("the sampled Prometheus must report the pinned version and source revision")
	}
	return "https://github.com/prometheus/prometheus/commit/" + info.Data.Revision
}

// driveTraffic keeps the target busy long enough for the 1m rate to see it.
func driveTraffic(ctx context.Context, t *testing.T, base string, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/query?query=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatalf("driving traffic: %v", err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		time.Sleep(20 * time.Millisecond)
	}
}
