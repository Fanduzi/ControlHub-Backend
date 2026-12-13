package ddlrunner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestSanitizeFlashbackPlanJSONZeroPII(t *testing.T) {
	raw := []byte(`{
	  "plan_version": 2,
	  "experimental": true,
	  "transactions": 2,
	  "rows": 5,
	  "tables": [
	    {"table": "appdb.orders", "insert": 0, "update": 4, "delete": 1}
	  ],
	  "conflict_policy": "guard",
	  "conflicts": {
	    "count": 1,
	    "listed": [
	      {
	        "table": "appdb.orders",
	        "key": "email=alice.secret@example.com,ssn=123-45-6789",
	        "later_gtid": "11111111-1111-1111-1111-111111111111:9",
	        "later_position": "mysql-bin.000001:4096",
	        "later_op": "UPDATE"
	      }
	    ],
	    "omitted": 0
	  },
	  "guarded_statements": 5,
	  "would_refuse": false,
	  "refusal": null,
	  "warnings": [
	    {"code": "experimental_flashback", "message": "Flashback is experimental"}
	  ]
	}`)

	summary, err := SanitizeFlashbackPlanJSON(raw, model.FlashbackSourceLiveBinlog)
	if err != nil {
		t.Fatalf("SanitizeFlashbackPlanJSON failed: %v", err)
	}
	if summary.PlanVersion != 2 || summary.Transactions != 2 || summary.EstimatedRows != 5 {
		t.Fatalf("unexpected plan counts: %+v", summary)
	}
	if summary.ConflictCount != 1 || summary.GuardedStatements != 5 || summary.ConflictMode != "guard" {
		t.Fatalf("unexpected conflict summary: %+v", summary)
	}
	if summary.DMLCounts.Update != 4 || summary.DMLCounts.Delete != 1 || summary.DMLCounts.Insert != 0 {
		t.Fatalf("unexpected DMLCounts: %+v", summary.DMLCounts)
	}
	if len(summary.PlanSHA256) != 64 {
		t.Fatalf("expected 64-hex PlanSHA256, got %q", summary.PlanSHA256)
	}

	// Verify ZERO PII strings leak anywhere in serialized JSON!
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	for _, pii := range []string{"alice.secret@example.com", "123-45-6789", "later_gtid", "listed"} {
		if strings.Contains(string(encoded), pii) {
			t.Fatalf("PII or raw conflict list leaked into sanitized flashback plan: %s", string(encoded))
		}
	}

	// Refused plan must strip refusal.message (which may contain PK values) and keep only kind:reason.
	refusedRaw := []byte(`{
	  "plan_version": 2,
	  "experimental": true,
	  "transactions": 1,
	  "rows": 1,
	  "tables": [],
	  "conflict_policy": "refuse",
	  "conflicts": {"count": 1, "listed": [{"table":"appdb.orders","key":"customer_id=99999"}]},
	  "would_refuse": true,
	  "refusal": {"kind": "conflict", "reason": "later_write", "message": "conflict on customer_id=99999"},
	  "warnings": []
	}`)
	refused, err := SanitizeFlashbackPlanJSON(refusedRaw, model.FlashbackSourceBinlogServer)
	if err != nil {
		t.Fatalf("SanitizeFlashbackPlanJSON(refused) failed: %v", err)
	}
	if !refused.WouldRefuse || refused.RefusalReason != "conflict:later_write" || refused.SourceType != model.FlashbackSourceBinlogServer {
		t.Fatalf("unexpected refused summary: %+v", refused)
	}
	refEncoded, _ := json.Marshal(refused)
	if strings.Contains(string(refEncoded), "99999") {
		t.Fatalf("PK value leaked through refusal reason: %s", string(refEncoded))
	}

	// Unsupported plan_version must fail closed.
	if _, err := SanitizeFlashbackPlanJSON([]byte(`{"plan_version":1}`), model.FlashbackSourceLiveBinlog); err == nil {
		t.Fatal("expected plan_version != 2 to be rejected")
	}
}

func TestBuildBinlogvizFlashbackArgs(t *testing.T) {
	// Remote mode prefers --start-file/--start-pos and NEVER combines with --start-gtid.
	args, err := BuildBinlogvizFlashbackArgs(BinlogvizArgsInput{
		Plan:           true,
		ConflictMode:   "guard",
		IncludeTable:   "appdb.orders",
		IncludeGTIDs:   "11111111-1111-1111-1111-111111111111:5-7",
		SchemaFilePath: "/tmp/run/schema.sql",
		SchemaFileDB:   "appdb",
		Remote:         true,
		DefaultsFile:   "/tmp/run/.my.cnf",
		Host:           "10.0.0.5",
		Port:           3306,
		SSLMode:        "required",
		StartFile:      "mysql-bin.000003",
		StartPos:       154,
		StartGTID:      "11111111-1111-1111-1111-111111111111:1-4",
	})
	if err != nil {
		t.Fatalf("BuildBinlogvizFlashbackArgs(remote) failed: %v", err)
	}
	if slices.Contains(args, "--start-gtid") {
		t.Fatalf("must NOT combine --start-gtid with --start-file/--start-pos: %v", args)
	}
	if slices.Contains(args, "--password") {
		t.Fatalf("must NEVER put --password on argv: %v", args)
	}
	for _, want := range []string{"flashback", "--conflict", "guard", "--plan", "--include-table", "appdb.orders", "--include-gtids", "--schema-file", "/tmp/run/schema.sql", "--defaults-file", "/tmp/run/.my.cnf", "--start-file", "mysql-bin.000003", "--start-pos", "154"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing expected arg %q in %v", want, args)
		}
	}

	// Local BinlogServer fallback mode MUST NOT include remote flags.
	localArgs, err := BuildBinlogvizFlashbackArgs(BinlogvizArgsInput{
		Plan:            false,
		ConflictMode:    "guard",
		IncludeTable:    "appdb.orders",
		IncludeGTIDs:    "11111111-1111-1111-1111-111111111111:5",
		Remote:          false,
		LocalBinlogPath: []string{"/tmp/run/binlogs/mysql-bin.000003"},
	})
	if err != nil {
		t.Fatalf("BuildBinlogvizFlashbackArgs(local) failed: %v", err)
	}
	for _, forbidden := range []string{"--defaults-file", "--host", "--port", "--start-file", "--start-gtid", "--plan"} {
		if slices.Contains(localArgs, forbidden) {
			t.Fatalf("unexpected remote/plan flag %q in local args: %v", forbidden, localArgs)
		}
	}
	if localArgs[len(localArgs)-1] != "/tmp/run/binlogs/mysql-bin.000003" {
		t.Fatalf("expected binlog path as trailing positional arg, got %v", localArgs)
	}

	// P0 #1: Missing --include-gtids MUST fail closed.
	if _, err := BuildBinlogvizFlashbackArgs(BinlogvizArgsInput{
		Plan:         true,
		ConflictMode: "guard",
		IncludeTable: "appdb.orders",
		Remote:       true,
		DefaultsFile: "/tmp/run/.my.cnf",
		Host:         "10.0.0.5",
		Port:         3306,
	}); err == nil {
		t.Fatal("expected missing --include-gtids to fail closed")
	}
}

func TestResolveFlashbackTLSModesAndMySQLArgs(t *testing.T) {
	// P1 #9: tls=true MUST map to verified verify_identity / VERIFY_IDENTITY, never unverified required!
	bv, my, err := ResolveFlashbackTLSModes("true", true)
	if err != nil || bv != "verify_identity" || my != "VERIFY_IDENTITY" {
		t.Fatalf("ResolveFlashbackTLSModes(true, prod) = (%q, %q, %v)", bv, my, err)
	}
	bv, my, err = ResolveFlashbackTLSModes("verify_ca", true)
	if err != nil || bv != "verify_ca" || my != "VERIFY_CA" {
		t.Fatalf("ResolveFlashbackTLSModes(verify_ca, prod) = (%q, %q, %v)", bv, my, err)
	}
	for _, weak := range []string{"", "preferred", "false", "skip-verify", "required"} {
		if _, _, err := ResolveFlashbackTLSModes(weak, true); err == nil {
			t.Fatalf("expected production TLS mode %q to be rejected", weak)
		}
	}
	// Non-prod allows preferred / disabled cleanly.
	bv, my, err = ResolveFlashbackTLSModes("", false)
	if err != nil || bv != "preferred" || my != "PREFERRED" {
		t.Fatalf("ResolveFlashbackTLSModes('', nonprod) = (%q, %q, %v)", bv, my, err)
	}

	mysqlArgs := BuildMySQLApplyArgs("/tmp/run/.my.cnf", MySQLTargetConfig{Host: "db.prod", Port: 3306}, "VERIFY_IDENTITY", "/etc/ssl/ca.pem")
	if mysqlArgs[0] != "--defaults-file=/tmp/run/.my.cnf" {
		t.Fatalf("--defaults-file must be first mysql arg, got %v", mysqlArgs)
	}
	if !slices.Contains(mysqlArgs, "--ssl-mode=VERIFY_IDENTITY") || !slices.Contains(mysqlArgs, "--ssl-ca=/etc/ssl/ca.pem") {
		t.Fatalf("missing verified TLS flags in mysql args: %v", mysqlArgs)
	}
}

func TestRunFlashbackPlanRejectsIncompleteGTIDsAndNeverLeaksStderrPII(t *testing.T) {
	// P0 #1: server_global or incomplete coords must fail closed with sql_exec_rollback_unavailable.
	jobGlobal := model.DDLRunnerClaimedJob{
		ExecutionKey: "exec_global",
		DatabaseName: "appdb",
		TableName:    "orders",
		TargetDSN:    "u:p@tcp(127.0.0.1:3306)/appdb",
		RecoveryCoords: &model.SQLExecRecoveryCoords{
			Engine:       model.DBExecEngineMySQL,
			PreMySQLGTID: "11111111-1111-1111-1111-111111111111:1",
			MySQLGTID:    "11111111-1111-1111-1111-111111111111:2",
			GTIDScope:    model.GTIDScopeServerGlobal,
		},
	}
	resGlobal := RunFlashbackPlan(context.Background(), jobGlobal, BinlogvizRunOptions{WorkDir: t.TempDir()})
	if resGlobal.Outcome != model.SQLExecStatusFailed || resGlobal.ErrorCode != model.SQLExecErrRollbackUnavailable {
		t.Fatalf("expected sql_exec_rollback_unavailable for server_global coords, got %+v", resGlobal)
	}

	// P1 #11: Failing binlogviz binary emitting PII sentinel on stderr MUST NOT leak PII into ErrorSummary!
	fakeBin := filepath.Join(t.TempDir(), "fake-binlogviz")
	script := "#!/bin/sh\necho \"ERROR: Duplicate entry 'PII_ROW_SENTINEL_999'\" >&2\nexit 6\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake binlogviz: %v", err)
	}
	jobExact := model.DDLRunnerClaimedJob{
		ExecutionKey: "exec_pii",
		DatabaseName: "appdb",
		TableName:    "orders",
		TargetHost:   "127.0.0.1",
		TargetPort:   3306,
		TargetDSN:    "u:p@tcp(127.0.0.1:3306)/appdb",
		RecoveryCoords: &model.SQLExecRecoveryCoords{
			Engine:         model.DBExecEngineMySQL,
			GTIDScope:      model.GTIDScopeSessionExact,
			CommittedGTIDs: []string{"11111111-1111-1111-1111-111111111111:5"},
			PreBinlogFile:  "mysql-bin.000001",
			PreBinlogPos:   154,
		},
	}
	resPII := RunFlashbackPlan(context.Background(), jobExact, BinlogvizRunOptions{
		BinlogvizBinary:       fakeBin,
		WorkDir:               t.TempDir(),
		AllowInsecureLocalDev: true,
	})
	if resPII.Outcome != model.SQLExecStatusFailed {
		t.Fatalf("expected failed outcome, got %+v", resPII)
	}
	if strings.Contains(resPII.ErrorSummary, "PII_ROW_SENTINEL_999") {
		t.Fatalf("SECURITY VIOLATION: raw binlogviz stderr PII leaked into ErrorSummary: %q", resPII.ErrorSummary)
	}
}

func TestParseBinlogvizApplyOutput(t *testing.T) {
	cases := []struct {
		name        string
		stdout      string
		wantOutcome string
		wantRest    uint64
		wantSkip    uint64
		wantVerify  bool
	}{
		{
			name:        "clean commit",
			stdout:      "binlogviz: undo committed, 7 statements\n",
			wantOutcome: model.SQLExecStatusSucceeded,
			wantRest:    7,
			wantSkip:    0,
			wantVerify:  true,
		},
		{
			name:        "commit with drift skips emits both lines",
			stdout:      "binlogviz: undo committed with skips, 4 applied, 1 skipped\nbinlogviz: undo skipped, 1 rows\n",
			wantOutcome: model.SQLExecStatusSucceeded,
			wantRest:    4,
			wantSkip:    1,
			wantVerify:  true,
		},
		{
			name:        "all rows skipped due to drift",
			stdout:      "binlogviz: undo skipped, 3 rows\n",
			wantOutcome: model.SQLExecStatusSucceeded,
			wantRest:    0,
			wantSkip:    3,
			wantVerify:  true,
		},
		{
			name:        "rolled back cleanly",
			stdout:      "binlogviz: undo rolled back, no rows changed; fix the cause and apply verify output again (ERROR 1205)\n",
			wantOutcome: model.SQLExecStatusFailed,
			wantVerify:  false,
		},
		{
			name:        "missing sentinel fails closed to unknown",
			stdout:      "some unexpected output\n",
			wantOutcome: model.SQLExecStatusUnknown,
			wantVerify:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseBinlogvizApplyOutput(tc.stdout)
			if got.Outcome != tc.wantOutcome || got.RestoredRows != tc.wantRest || got.SkippedDriftedRows != tc.wantSkip || got.Verified != tc.wantVerify {
				t.Fatalf("ParseBinlogvizApplyOutput = %+v, want outcome=%s rest=%d skip=%d verify=%v", got, tc.wantOutcome, tc.wantRest, tc.wantSkip, tc.wantVerify)
			}
		})
	}
}

func TestFetchBinlogServerSegments(t *testing.T) {
	var sawHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHeader = r.Header.Get("X-API-Key")
		switch r.URL.Path {
		case "/api/sources/lookup":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"exists":true,"count":1,"task_ids":["task-1"]}`))
		case "/api/tasks/task-1/files":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"file_name":"mysql-bin.000001"},
				{"file_name":"../evil.bin"},
				{"file_name":"mysql-bin.000002"},
				{"file_name":"mysql-bin.000003"}
			]`))
		case "/api/tasks/task-1/files/mysql-bin.000002":
			_, _ = w.Write([]byte("BINLOG2"))
		case "/api/tasks/task-1/files/mysql-bin.000003":
			_, _ = w.Write([]byte("BINLOG3"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	destDir := filepath.Join(t.TempDir(), "segments")
	paths, err := FetchBinlogServerSegments(context.Background(), model.DDLRunnerBinlogServerBundle{
		BaseURL:    srv.URL,
		LookupHost: "db.internal",
		LookupPort: 3306,
		AuthHeader: "X-API-Key",
		AuthToken:  "secret-archive-token",
	}, "mysql-bin.000002", destDir, true)
	if err != nil {
		t.Fatalf("FetchBinlogServerSegments failed: %v", err)
	}
	if sawHeader != "secret-archive-token" {
		t.Fatalf("auth header = %q, want secret-archive-token", sawHeader)
	}
	if len(paths) != 2 {
		t.Fatalf("downloaded %d files, want 2 (filtering older & traversal): %v", len(paths), paths)
	}
	if filepath.Base(paths[0]) != "mysql-bin.000002" || filepath.Base(paths[1]) != "mysql-bin.000003" {
		t.Fatalf("unexpected downloaded files: %v", paths)
	}
	info, err := os.Stat(paths[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("segment file mode = %v (err=%v), want 0600", info.Mode().Perm(), err)
	}

	// P1 #10: Authorization header formats as "Bearer <token>", ambiguous multi-task lookup fails closed, and >32 segments fails closed!
	var sawBearer string
	ambigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawBearer = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"exists":true,"count":2,"task_ids":["t1","t2"]}`))
	}))
	defer ambigSrv.Close()
	if _, err := FetchBinlogServerSegments(context.Background(), model.DDLRunnerBinlogServerBundle{
		BaseURL:    ambigSrv.URL,
		LookupHost: "db.internal",
		LookupPort: 3306,
		AuthHeader: "Authorization",
		AuthToken:  "tok-123",
	}, "", filepath.Join(t.TempDir(), "ambig"), true); err == nil {
		t.Fatal("expected ambiguous multi-task BinlogServer lookup to fail closed")
	}
	if sawBearer != "Bearer tok-123" {
		t.Fatalf("Authorization header = %q, want 'Bearer tok-123'", sawBearer)
	}

	manySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var items []map[string]string
		for i := 1; i <= maxBinlogServerDownloadFiles+1; i++ {
			items = append(items, map[string]string{"file_name": "mysql-bin." + strings.Repeat("0", 4) + string(rune('a'+(i%26))) + string(rune('a'+(i/26)))})
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
	defer manySrv.Close()
	if _, err := FetchBinlogServerSegments(context.Background(), model.DDLRunnerBinlogServerBundle{
		BaseURL: manySrv.URL,
		TaskID:  "task-many",
	}, "", filepath.Join(t.TempDir(), "many"), true); err == nil {
		t.Fatal("expected >32 BinlogServer segments to fail closed instead of silently truncating")
	}
}
