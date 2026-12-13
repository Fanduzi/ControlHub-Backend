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

func TestCollectBinlogServerBackup_RealProducerContracts(t *testing.T) {
	const secretToken = "super-secret-binlog-token-xyz"
	const rawErrSentinel = "RAW_INTERNAL_PATH_/var/lib/binlog/mysql-bin.000123_PASSWORD_LEAK"

	var sawAuthHeader string
	var sawLookupQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthHeader = r.Header.Get("X-API-Key")
		switch r.URL.Path {
		case "/api/sources/lookup":
			sawLookupQuery = r.URL.RawQuery
			switch r.URL.Query().Get("host") {
			case "db-none.internal":
				_, _ = w.Write([]byte(`{"host":"db-none.internal","port":3306,"exists":false,"count":0,"task_ids":[]}`))
			case "db-multi.internal":
				_, _ = w.Write([]byte(`{"host":"db-multi.internal","port":3306,"exists":true,"count":2,"task_ids":["task-a","task-b"]}`))
			case "db-malformed.internal":
				_, _ = w.Write([]byte(`{"unexpected":true}`))
			case "db-broken.internal":
				_, _ = w.Write([]byte(`{"host":"db-broken.internal","port":3306,"exists":true,"count":1,"task_ids":["task-broken-01"]}`))
			case "db-zero.internal":
				_, _ = w.Write([]byte(`{"host":"db-zero.internal","port":3306,"exists":true,"count":1,"task_ids":["task-zero-01"]}`))
			case "db-null-delay.internal":
				_, _ = w.Write([]byte(`{"host":"db-null-delay.internal","port":3306,"exists":true,"count":1,"task_ids":["task-null-01"]}`))
			default:
				_, _ = w.Write([]byte(`{"host":"db-orders.internal","port":3306,"exists":true,"count":1,"task_ids":["task-orders-01"]}`))
			}
		case "/api/tasks/task-orders-01/replication":
			_, _ = w.Write([]byte(`{"task_id":"task-orders-01","state":"RUNNING","status":"NORMAL","has_progress":true,"delay_seconds":4,"last_event_at":"2026-12-13T10:00:00Z","last_error":"` + rawErrSentinel + `"}`))
		case "/api/tasks/task-orders-01/window":
			_, _ = w.Write([]byte(`{"continuous":true,"earliest":"2026-12-01T00:00:00Z","latest":"2026-12-13T10:00:00Z","breaks":[]}`))
		case "/api/tasks/task-orders-01/findings":
			_, _ = w.Write([]byte(`[
				{"task_id":"task-orders-01","kind":"UPLOAD_UNVERIFIED","subject":"bin.0001","severity":"WARNING","detail":"` + rawErrSentinel + `"},
				{"task_id":"task-orders-01","kind":"UPLOAD_RECORD_FAILED","subject":"bin.0002","severity":"WARNING","detail":"` + rawErrSentinel + `"},
				{"task_id":"task-orders-01","kind":"SEGMENT_UNREADABLE","subject":"bin.0003","severity":"CRITICAL","detail":"` + rawErrSentinel + `"},
				{"task_id":"task-orders-01","kind":"RETRY_LOOP_FAILED","subject":"bin.0004","severity":"WARNING","detail":"resolved","resolved_at":"2026-12-13T09:00:00Z"}
			]`))
		case "/api/tasks/task-zero-01/replication":
			_, _ = w.Write([]byte(`{"task_id":"task-zero-01","state":"RUNNING","status":"NORMAL","has_progress":true,"delay_seconds":0,"last_event_at":"2026-12-13T10:00:00Z"}`))
		case "/api/tasks/task-zero-01/window":
			_, _ = w.Write([]byte(`{"continuous":true,"earliest":"2026-12-01T00:00:00Z","latest":"2026-12-13T10:00:00Z","breaks":[]}`))
		case "/api/tasks/task-zero-01/findings":
			_, _ = w.Write([]byte(`[]`))
		case "/api/tasks/task-null-01/replication":
			_, _ = w.Write([]byte(`{"task_id":"task-null-01","state":"STARTING","status":"IDLE","has_progress":false}`))
		case "/api/tasks/task-null-01/window":
			_, _ = w.Write([]byte(`{"continuous":true,"earliest":null,"latest":null,"breaks":[]}`))
		case "/api/tasks/task-null-01/findings":
			_, _ = w.Write([]byte(`[]`))
		case "/api/tasks/task-broken-01/replication":
			_, _ = w.Write([]byte(`{"task_id":"task-broken-01","state":"RUNNING","status":"NORMAL","has_progress":true,"delay_seconds":0}`))
		case "/api/tasks/task-broken-01/window":
			_, _ = w.Write([]byte(`{"continuous":false,"earliest":"2026-12-01T00:00:00Z","latest":"2026-12-13T09:00:00Z","breaks":[{"files":["bin.0005"],"reason":"` + rawErrSentinel + `"}]}`))
		case "/api/tasks/task-broken-01/findings":
			_, _ = w.Write([]byte(`[]`))
		case "/api/tasks/task-bad-json/replication":
			_, _ = w.Write([]byte(`not-json`))
		case "/redirect/api/sources/lookup":
			http.Redirect(w, r, "/api/sources/lookup", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
		MaxTimeout:   3 * time.Second,
	}
	nonProdPolicy := DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		MaxTimeout:   3 * time.Second,
	}

	// 1. Production SSRF guard refuses loopback HTTP BinlogServer URL.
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

	// 2. Real one-task lookup + replication + window + findings projection.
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
	if sawAuthHeader != secretToken || sawLookupQuery != "host=db-orders.internal&port=3306" {
		t.Fatalf("auth=%q query=%q", sawAuthHeader, sawLookupQuery)
	}
	if okRes.TaskID != "task-orders-01" || okRes.TaskState != "running" ||
		okRes.LagSeconds == nil || *okRes.LagSeconds != 4 ||
		okRes.WindowStartAt == nil || okRes.WindowEndAt == nil ||
		okRes.WindowContinuous == nil || !*okRes.WindowContinuous ||
		okRes.OpenFindingsCount != 3 || okRes.CriticalFindingsCount != 1 || okRes.UploadFailureCount != 2 {
		t.Fatalf("unexpected real BinlogServer projection: %+v", okRes)
	}
	rawJSON, _ := json.Marshal(okRes)
	if strings.Contains(string(rawJSON), rawErrSentinel) || strings.Contains(string(rawJSON), secretToken) {
		t.Fatalf("BinlogServer response leaked raw error/token: %s", string(rawJSON))
	}

	// 3. Zero vs missing delay_seconds distinction.
	zeroRes := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-zero.internal","lookupPort":3306}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if zeroRes.Status != model.DBDiagExtStatusAvailable || zeroRes.LagSeconds == nil || *zeroRes.LagSeconds != 0 {
		t.Fatalf("expected measured delay_seconds=0 preserved, got %+v", zeroRes)
	}
	nullRes := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-null-delay.internal","lookupPort":3306}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if nullRes.Status != model.DBDiagExtStatusAvailable || nullRes.LagSeconds != nil {
		t.Fatalf("expected missing delay_seconds to remain nil (not 0), got %+v", nullRes)
	}

	// 4. Zero, multiple (ambiguous), and malformed lookup responses.
	noneRes := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-none.internal","lookupPort":3306}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if noneRes.Status != model.DBDiagExtStatusNotFound {
		t.Fatalf("0-match status = %q, want not_found", noneRes.Status)
	}
	multiRes := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-multi.internal","lookupPort":3306}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if multiRes.Status != model.DBDiagExtStatusAmbiguous || multiRes.MatchedTaskCount != 2 {
		t.Fatalf("multi-match = %+v, want ambiguous with matchedTaskCount=2", multiRes)
	}
	malLookup := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-malformed.internal","lookupPort":3306}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if malLookup.Status != model.DBDiagExtStatusUnreachable {
		t.Fatalf("malformed lookup status = %q, want unreachable", malLookup.Status)
	}
	malRep := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"taskId":"task-bad-json"}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if malRep.Status != model.DBDiagExtStatusUnreachable {
		t.Fatalf("malformed replication JSON status = %q, want unreachable", malRep.Status)
	}

	// 5. Broken window chain surfaces continuous=false, windowBreakCount=1, never leaks break reason, and evaluates critical!
	brokenRes := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"lookupHost":"db-broken.internal","lookupPort":3306}`, srv.URL)), TargetPin{}, nonProdPolicy, secretToken, "X-API-Key")
	if brokenRes.Status != model.DBDiagExtStatusAvailable || brokenRes.WindowContinuous == nil || *brokenRes.WindowContinuous || brokenRes.WindowBreakCount != 1 {
		t.Fatalf("broken window projection = %+v, want continuous=false breakCount=1", brokenRes)
	}
	brokenJSON, _ := json.Marshal(brokenRes)
	if strings.Contains(string(brokenJSON), rawErrSentinel) {
		t.Fatalf("broken window leaked raw break reason: %s", string(brokenJSON))
	}
	st, breaches := EvaluateOverviewStatusAndBreaches(model.DBDiagLockSummary{}, model.DBDiagReplicationSummary{}, model.DBDiagDeadlocksSummary{}, nil, brokenRes, model.DefaultDBDiagThresholds())
	if st != model.DBDiagStatusCritical || len(breaches) != 1 || breaches[0].Category != "binlog_backup_failed" {
		t.Fatalf("broken window chain must evaluate critical/binlog_backup_failed, got status=%q breaches=%+v", st, breaches)
	}

	// 6. Redirects are strictly refused.
	redirRes := CollectBinlogServerBackup(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q}`, srv.URL+"/redirect")), TargetPin{Host: "10.0.0.10", Port: 3306}, nonProdPolicy, secretToken, "")
	if redirRes.Status != model.DBDiagExtStatusUnreachable {
		t.Fatalf("redirecting BinlogServer status = %q, want unreachable", redirRes.Status)
	}
}

func TestCollectBinlogServerBackup_IdleStatusNeverFabricatesStoppedCritical(t *testing.T) {
	// Producer BinlogServer emits status=IDLE for LEASE_DEGRADED, REBUILDING_FILE,
	// CREATED, STARTING, and STOPPED. Only genuine STOPPED/FAILED lifecycle state
	// (or broken window / critical findings) may trigger critical binlog_backup_failed!
	cases := []struct {
		name          string
		state         string
		repStatus     string
		wantTaskState string
		wantRepStatus string
		wantSeverity  string
		wantBreaches  int
	}{
		{
			name:          "LEASE_DEGRADED_with_IDLE",
			state:         "LEASE_DEGRADED",
			repStatus:     "IDLE",
			wantTaskState: "lease_degraded",
			wantRepStatus: "idle",
			wantSeverity:  model.DBDiagStatusWarning,
			wantBreaches:  0,
		},
		{
			name:          "REBUILDING_FILE_with_IDLE",
			state:         "REBUILDING_FILE",
			repStatus:     "IDLE",
			wantTaskState: "rebuilding_file",
			wantRepStatus: "idle",
			wantSeverity:  model.DBDiagStatusWarning,
			wantBreaches:  0,
		},
		{
			name:          "CREATED_with_IDLE",
			state:         "CREATED",
			repStatus:     "IDLE",
			wantTaskState: "created",
			wantRepStatus: "idle",
			wantSeverity:  model.DBDiagStatusHealthy,
			wantBreaches:  0,
		},
		{
			name:          "missing_state_with_IDLE_stays_unknown",
			state:         "",
			repStatus:     "IDLE",
			wantTaskState: "unknown",
			wantRepStatus: "idle",
			wantSeverity:  model.DBDiagStatusHealthy,
			wantBreaches:  0,
		},
		{
			name:          "STOPPED_with_IDLE_is_critical",
			state:         "STOPPED",
			repStatus:     "IDLE",
			wantTaskState: "stopped",
			wantRepStatus: "idle",
			wantSeverity:  model.DBDiagStatusCritical,
			wantBreaches:  1,
		},
		{
			name:          "FAILED_with_ABNORMAL_is_critical",
			state:         "FAILED",
			repStatus:     "ABNORMAL",
			wantTaskState: "failed",
			wantRepStatus: "abnormal",
			wantSeverity:  model.DBDiagStatusCritical,
			wantBreaches:  1,
		},
	}

	nonProdPolicy := DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		MaxTimeout:   3 * time.Second,
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/tasks/task-idle-test/replication":
					_, _ = fmt.Fprintf(w, `{"task_id":"task-idle-test","state":%q,"status":%q,"has_progress":false}`, tc.state, tc.repStatus)
				case "/api/tasks/task-idle-test/window":
					_, _ = w.Write([]byte(`{"continuous":true,"earliest":"2026-12-01T00:00:00Z","latest":"2026-12-13T10:00:00Z","breaks":[]}`))
				case "/api/tasks/task-idle-test/findings":
					_, _ = w.Write([]byte(`[]`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			res := CollectBinlogServerBackup(
				context.Background(),
				[]byte(fmt.Sprintf(`{"baseUrl":%q,"taskId":"task-idle-test"}`, srv.URL)),
				TargetPin{},
				nonProdPolicy,
				"",
				"",
			)
			if res.Status != model.DBDiagExtStatusAvailable || res.TaskState != tc.wantTaskState || res.ReplicationStatus != tc.wantRepStatus {
				t.Fatalf("projection = %+v, want status=available taskState=%q repStatus=%q", res, tc.wantTaskState, tc.wantRepStatus)
			}
			sev, breaches := EvaluateOverviewStatusAndBreaches(
				model.DBDiagLockSummary{},
				model.DBDiagReplicationSummary{},
				model.DBDiagDeadlocksSummary{},
				nil,
				res,
				model.DefaultDBDiagThresholds(),
			)
			if sev != tc.wantSeverity || len(breaches) != tc.wantBreaches {
				t.Fatalf("EvaluateOverviewStatusAndBreaches(%s) = (sev=%q, breaches=%+v), want (sev=%q, breaches=%d)",
					tc.name, sev, breaches, tc.wantSeverity, tc.wantBreaches)
			}
		})
	}
}

func TestCollectTiCDCLag_ListSingleFeedZeroSkewAndIndex51(t *testing.T) {
	const bearerSecret = "ticdc-bearer-token-999"
	const sinkURISentinel = "mysql://root:TopSecretPass@10.0.0.99:3306/?max-txn-row=256"
	const errSentinel = "RAW_TICDC_INTERNAL_ERR_STACKTRACE"

	now := time.Date(2026, 12, 13, 12, 0, 10, 0, time.UTC)
	mkTSO := func(delta time.Duration, logical uint64) uint64 {
		return (uint64(now.Add(delta).UnixMilli()) << 18) | logical
	}
	tsoNormal := mkTSO(-2500*time.Millisecond, 12345)
	tsoSkew := mkTSO(10*time.Second, 7)            // 10s ahead of nowUTC (clock skew!)
	tsoWorst := mkTSO(-60000*time.Millisecond, 99) // 60s behind (at index 50 = 51st feed!)

	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/v2/changefeeds/cf-single":
			// Real TiFlow v7.5 & v8.5 single-feed response uses checkpoint_ts!
			_, _ = fmt.Fprintf(w, `{
				"id": "cf-single",
				"namespace": "default",
				"state": "normal",
				"checkpoint_ts": %d,
				"sink_uri": %q,
				"error": {"code":"CDC:Err","message":%q}
			}`, tsoNormal, sinkURISentinel, errSentinel)
		case "/api/v2/changefeeds":
			ns := r.URL.Query().Get("namespace")
			switch ns {
			case "empty":
				_, _ = w.Write([]byte(`{"total":0,"items":[]}`))
			case "malformed":
				_, _ = w.Write([]byte(`{"unexpected":"shape"}`))
			case "zero-and-skew":
				_, _ = fmt.Fprintf(w, `{
					"total": 2,
					"items": [
						{"id":"cf-absent","namespace":"zero-and-skew","state":"normal","checkpoint_tso":0},
						{"id":"cf-skew","namespace":"zero-and-skew","state":"normal","checkpoint_tso":%d}
					]
				}`, tsoSkew)
			case "many":
				items := make([]string, 0, 52)
				for i := 0; i < 50; i++ {
					items = append(items, fmt.Sprintf(`{"id":"cf-%02d","namespace":"many","state":"normal","checkpoint_tso":%d}`, i, tsoNormal))
				}
				// Position 51 (index 50): worst 60s lag! Position 52 (index 51): failed feed with checkpoint_tso=0!
				items = append(items, fmt.Sprintf(`{"id":"cf-worst","namespace":"many","state":"normal","checkpoint_tso":%d}`, tsoWorst))
				items = append(items, `{"id":"cf-failed","namespace":"many","state":"failed","checkpoint_tso":0}`)
				_, _ = fmt.Fprintf(w, `{"total":52,"items":[%s]}`, strings.Join(items, ","))
			default:
				_, _ = fmt.Fprintf(w, `{"total":1,"items":[{"id":"cf-orders","namespace":"default","state":"normal","checkpoint_tso":%d,"sink_uri":%q}]}`, tsoNormal, sinkURISentinel)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
		MaxTimeout:   3 * time.Second,
	}
	if res := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q}`, srv.URL)), prodPolicy, bearerSecret, now); res.Status != model.DBDiagExtStatusDenied {
		t.Fatalf("prod loopback TiCDC status = %q, want denied", res.Status)
	}

	nonProdPolicy := DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		MaxTimeout:   3 * time.Second,
	}

	// 1. Single-feed endpoint using checkpoint_ts decodes lossless uint64 TSO and strips sink_uri/error.
	singleRes := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"changefeedId":"cf-single","namespace":"default"}`, srv.URL)), nonProdPolicy, bearerSecret, now)
	if singleRes.Status != model.DBDiagExtStatusAvailable || len(singleRes.Changefeeds) != 1 || sawAuth != "Bearer "+bearerSecret {
		t.Fatalf("single-feed TiCDC = %+v auth=%q", singleRes, sawAuth)
	}
	cf := singleRes.Changefeeds[0]
	if cf.CheckpointTSO != fmt.Sprintf("%d", tsoNormal) || cf.LagMs == nil || *cf.LagMs != 2500 || singleRes.MaxLagMs == nil || *singleRes.MaxLagMs != 2500 {
		t.Fatalf("single-feed TSO/lag = %+v max=%v", cf, singleRes.MaxLagMs)
	}
	rawJSON, _ := json.Marshal(singleRes)
	if strings.Contains(string(rawJSON), sinkURISentinel) || strings.Contains(string(rawJSON), errSentinel) || strings.Contains(string(rawJSON), bearerSecret) {
		t.Fatalf("TiCDC response leaked sink_uri/error/token: %s", string(rawJSON))
	}

	// 2. Absent checkpoint (0) and clock-skewed feed MUST NOT fabricate 1970 lag OR 0 lag!
	zsRes := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"namespace":"zero-and-skew"}`, srv.URL)), nonProdPolicy, bearerSecret, now)
	if zsRes.Status != model.DBDiagExtStatusAvailable || len(zsRes.Changefeeds) != 2 {
		t.Fatalf("zero-and-skew = %+v", zsRes)
	}
	if zsRes.MaxLagMs != nil {
		t.Fatalf("absent/skewed feeds must leave MaxLagMs nil, got %d", *zsRes.MaxLagMs)
	}
	if zsRes.Changefeeds[0].LagMs != nil || zsRes.Changefeeds[0].CheckpointTSO != "" || zsRes.Changefeeds[0].CheckpointPhysicalAt != nil {
		t.Fatalf("checkpoint_tso=0 must stay unmeasured, got %+v", zsRes.Changefeeds[0])
	}
	if !zsRes.Changefeeds[1].ClockSkewDetected || zsRes.Changefeeds[1].LagMs != nil || zsRes.ClockSkewCount != 1 {
		t.Fatalf("clock-skewed feed must expose skew with nil LagMs, got %+v (skewCount=%d)", zsRes.Changefeeds[1], zsRes.ClockSkewCount)
	}

	// 3. Full aggregation across 52 feeds BEFORE capping display to 50 (worst feed at pos 51, failed at pos 52)!
	manyRes := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"namespace":"many"}`, srv.URL)), nonProdPolicy, bearerSecret, now)
	if manyRes.Status != model.DBDiagExtStatusAvailable || len(manyRes.Changefeeds) != 50 || !manyRes.Truncated || manyRes.TotalChangefeeds != 52 {
		t.Fatalf("many feeds summary = %+v (len=%d)", manyRes, len(manyRes.Changefeeds))
	}
	if manyRes.MaxLagMs == nil || *manyRes.MaxLagMs != 60000 {
		t.Fatalf("expected MaxLagMs=60000 from position 51, got %v", manyRes.MaxLagMs)
	}
	if manyRes.FailedOrStoppedCount != 1 {
		t.Fatalf("expected FailedOrStoppedCount=1 from position 52, got %d", manyRes.FailedOrStoppedCount)
	}

	// 4. Valid empty list vs malformed JSON response.
	emptyRes := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"namespace":"empty"}`, srv.URL)), nonProdPolicy, bearerSecret, now)
	if emptyRes.Status != model.DBDiagExtStatusAvailable || len(emptyRes.Changefeeds) != 0 || emptyRes.MaxLagMs != nil {
		t.Fatalf("valid empty list = %+v", emptyRes)
	}
	malRes := CollectTiCDCLag(context.Background(), []byte(fmt.Sprintf(`{"baseUrl":%q,"namespace":"malformed"}`, srv.URL)), nonProdPolicy, bearerSecret, now)
	if malRes.Status != model.DBDiagExtStatusUnreachable {
		t.Fatalf("malformed list status = %q, want unreachable", malRes.Status)
	}
}

func TestValidateAndCanonicalizeExtConfigs_StrictTypedContract(t *testing.T) {
	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
		MaxTimeout:   5 * time.Second,
	}

	// Valid canonical TiCDC & BinlogServer configs.
	canonTiCDC, err := ValidateAndCanonicalizeTiCDCConfig([]byte(`{"baseUrl":"https://ticdc.internal:8300","changefeedId":"cf-1","namespace":"prod"}`), prodPolicy)
	if err != nil {
		t.Fatalf("valid TiCDC config rejected: %v", err)
	}
	if !strings.Contains(string(canonTiCDC), `"baseUrl":"https://ticdc.internal:8300"`) {
		t.Fatalf("unexpected canonical TiCDC JSON: %s", string(canonTiCDC))
	}

	canonBinlog, err := ValidateAndCanonicalizeBinlogServerConfig([]byte(`{"baseUrl":"https://binlog.internal:8080","lookupHost":"mysql.internal","lookupPort":3306}`), prodPolicy)
	if err != nil {
		t.Fatalf("valid BinlogServer config rejected: %v", err)
	}
	if !strings.Contains(string(canonBinlog), `"lookupPort":3306`) {
		t.Fatalf("unexpected canonical BinlogServer JSON: %s", string(canonBinlog))
	}

	// Invalid configs rejected strictly on write.
	badTiCDC := []string{
		`{"baseUrl":"http://ticdc.internal:8300"}`,                             // HTTP forbidden in prod
		`{"baseUrl":"https://user:pass@ticdc.internal:8300"}`,                  // userinfo forbidden
		`{"baseUrl":"https://ticdc.internal:8300?foo=bar"}`,                    // query forbidden
		`{"baseUrl":"https://ticdc.internal:8300#frag"}`,                       // fragment forbidden
		`{"baseUrl":"https://169.254.169.254:8300"}`,                           // metadata SSRF
		`{"baseUrl":"https://ticdc.internal:8300","unknownField":"nope"}`,      // unknown field
		`{"baseUrl":"https://ticdc.internal:8300","token":"secret"}`,           // secret field
		`{"baseUrl":"https://ticdc.internal:8300","changefeedId":"../escape"}`, // path traversal
	}
	for _, raw := range badTiCDC {
		if _, err := ValidateAndCanonicalizeTiCDCConfig([]byte(raw), prodPolicy); err == nil {
			t.Fatalf("expected TiCDC config %s to be rejected", raw)
		}
	}

	badBinlog := []string{
		`{"baseUrl":"http://binlog.internal:8080"}`,
		`{"baseUrl":"https://user:pw@binlog.internal:8080"}`,
		`{"baseUrl":"https://binlog.internal:8080","lookupPort":99999}`,
		`{"baseUrl":"https://binlog.internal:8080","apiKey":"secret"}`,
		`{"baseUrl":"https://binlog.internal:8080","taskId":"a/b"}`,
		`{"baseUrl":"https://binlog.internal:8080","extra":123}`,
	}
	for _, raw := range badBinlog {
		if _, err := ValidateAndCanonicalizeBinlogServerConfig([]byte(raw), prodPolicy); err == nil {
			t.Fatalf("expected BinlogServer config %s to be rejected", raw)
		}
	}
}
