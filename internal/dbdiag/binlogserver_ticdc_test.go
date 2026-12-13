package dbdiag

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

func TestCollectBinlogServerBackup_SanitizedAuthSSRFAndNoRedirect(t *testing.T) {
	const secretToken = "super-secret-binlog-token-xyz"
	const rawErrSentinel = "RAW_INTERNAL_PATH_/var/lib/binlog/mysql-bin.000123_PASSWORD_LEAK"

	var sawAuthHeader string
	var sawLookupQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthHeader = r.Header.Get("X-API-Key")
		switch r.URL.Path {
		case "/api/sources/lookup":
			sawLookupQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"taskId":"task-orders-01"}`))
		case "/api/tasks/task-orders-01/replication":
			_, _ = w.Write([]byte(`{"state":"running","workerId":"worker-a","lagSeconds":4,"lastEventAt":"2026-12-13T10:00:00Z","lastError":"` + rawErrSentinel + `"}`))
		case "/api/tasks/task-orders-01/window":
			_, _ = w.Write([]byte(`{"windowStartAt":"2026-12-01T00:00:00Z","windowEndAt":"2026-12-13T10:00:00Z","uploadFailureCount":2,"storagePath":"/mnt/secret"}`))
		case "/api/tasks/task-orders-01/findings":
			_, _ = w.Write([]byte(`{"items":[{"severity":"warning","status":"open","message":"` + rawErrSentinel + `"},{"severity":"critical","status":"open","message":"` + rawErrSentinel + `"},{"severity":"critical","status":"resolved"}]}`))
		case "/redirect/api/sources/lookup":
			http.Redirect(w, r, "/api/sources/lookup", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Production SSRF guard refuses loopback HTTP BinlogServer URL!
	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
		MaxTimeout:   3 * time.Second,
	}
	deniedRes := CollectBinlogServerBackup(
		context.Background(),
		[]byte(fmt.Sprintf(`{"baseUrl":%q}`, srv.URL)),
		TargetPin{Host: "10.0.0.10", Port: 3306},
		prodPolicy,
		secretToken,
		"X-API-Key",
	)
	if deniedRes.Status != model.DBDiagExtStatusDenied {
		t.Fatalf("prod loopback BinlogServer status = %q, want denied", deniedRes.Status)
	}

	// 2. Nonprod loopback policy succeeds, passes server-side X-API-Key header, projects ONLY safe fields.
	nonProdPolicy := DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		MaxTimeout:   3 * time.Second,
	}
	okRes := CollectBinlogServerBackup(
		context.Background(),
		[]byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-orders.internal","lookupPort":3306}`, srv.URL)),
		TargetPin{Host: "10.0.0.10", Port: 3306},
		nonProdPolicy,
		secretToken,
		"X-API-Key",
	)
	if okRes.Status != model.DBDiagExtStatusAvailable {
		t.Fatalf("status = %q, want available (%+v)", okRes.Status, okRes)
	}
	if sawAuthHeader != secretToken {
		t.Fatalf("X-API-Key = %q, want %q", sawAuthHeader, secretToken)
	}
	if sawLookupQuery != "host=db-orders.internal&port=3306" {
		t.Fatalf("lookup query = %q, want host=db-orders.internal&port=3306", sawLookupQuery)
	}
	if okRes.TaskID != "task-orders-01" || okRes.TaskState != "running" || okRes.WorkerID != "worker-a" ||
		okRes.LagSeconds == nil || *okRes.LagSeconds != 4 ||
		okRes.OpenFindingsCount != 2 || okRes.CriticalFindingsCount != 1 || okRes.UploadFailureCount != 2 {
		t.Fatalf("unexpected BinlogServer projection: %+v", okRes)
	}
	rawJSON, _ := json.Marshal(okRes)
	if strings.Contains(string(rawJSON), rawErrSentinel) || strings.Contains(string(rawJSON), secretToken) || strings.Contains(string(rawJSON), "/mnt/secret") {
		t.Fatalf("BinlogServer response leaked raw error/path/token: %s", string(rawJSON))
	}

	// 3. Redirects are strictly refused (never followed!).
	redirRes := CollectBinlogServerBackup(
		context.Background(),
		[]byte(fmt.Sprintf(`{"baseUrl":%q}`, srv.URL+"/redirect")),
		TargetPin{Host: "10.0.0.10", Port: 3306},
		nonProdPolicy,
		secretToken,
		"",
	)
	if redirRes.Status != model.DBDiagExtStatusUnreachable {
		t.Fatalf("redirecting BinlogServer status = %q, want unreachable", redirRes.Status)
	}
}

func TestCollectTiCDCLag_LosslessUint64TSOAndSanitization(t *testing.T) {
	const bearerSecret = "ticdc-bearer-token-999"
	const sinkURISentinel = "mysql://root:TopSecretPass@10.0.0.99:3306/?max-txn-row=256"
	const errSentinel = "RAW_TICDC_INTERNAL_ERR_STACKTRACE"

	// Construct a real 64-bit TiDB TSO > 2^53 (float64 would round low bits!)
	now := time.Date(2026, 12, 13, 12, 0, 10, 0, time.UTC)
	checkpointPhysMs := now.Add(-2500 * time.Millisecond).UnixMilli()
	// Logical bits = 12345 (non-zero lower bits to verify exact uint64 string formatting).
	const logical uint64 = 12345
	tso := (uint64(checkpointPhysMs) << 18) | logical

	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		_, _ = fmt.Fprintf(w, `{
			"items": [
				{
					"id": "cf-orders",
					"namespace": "default",
					"state": "normal",
					"checkpoint_tso": %d,
					"sink_uri": %q,
					"error": {"code":"CDC:Err","message":%q}
				}
			]
		}`, tso, sinkURISentinel, errSentinel)
	}))
	defer srv.Close()

	// Production SSRF blocks loopback HTTP URL.
	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
		MaxTimeout:   3 * time.Second,
	}
	if res := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q}`, srv.URL)), prodPolicy, bearerSecret, now); res.Status != model.DBDiagExtStatusDenied {
		t.Fatalf("prod loopback TiCDC status = %q, want denied", res.Status)
	}

	// Nonprod verifies exact uint64 TSO string, physical ms = tso >> 18, lag = 2500ms, zero sink_uri/error leakage!
	nonProdPolicy := DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		MaxTimeout:   3 * time.Second,
	}
	res := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"namespace":"default"}`, srv.URL)), nonProdPolicy, bearerSecret, now)
	if res.Status != model.DBDiagExtStatusAvailable {
		t.Fatalf("TiCDC status = %q, want available (%+v)", res.Status, res)
	}
	if sawAuth != "Bearer "+bearerSecret {
		t.Fatalf("Authorization = %q, want Bearer token", sawAuth)
	}
	if len(res.Changefeeds) != 1 {
		t.Fatalf("changefeeds len = %d, want 1", len(res.Changefeeds))
	}
	cf := res.Changefeeds[0]
	wantTSOStr := fmt.Sprintf("%d", tso)
	if cf.CheckpointTSO != wantTSOStr {
		t.Fatalf("checkpointTso = %q, want exact lossless uint64 %q", cf.CheckpointTSO, wantTSOStr)
	}
	if cf.LagMs != 2500 || res.MaxLagMs == nil || *res.MaxLagMs != 2500 {
		t.Fatalf("lagMs = %d (max=%v), want 2500", cf.LagMs, res.MaxLagMs)
	}
	if cf.ClockSkewDetected {
		t.Fatal("expected clockSkewDetected=false")
	}
	rawJSON, _ := json.Marshal(res)
	if strings.Contains(string(rawJSON), sinkURISentinel) || strings.Contains(string(rawJSON), errSentinel) || strings.Contains(string(rawJSON), bearerSecret) {
		t.Fatalf("TiCDC response leaked sink_uri/error/token: %s", string(rawJSON))
	}
}
