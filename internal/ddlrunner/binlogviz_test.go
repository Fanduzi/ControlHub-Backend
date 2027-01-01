package ddlrunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

func writeFakeBinlogvizScript(t *testing.T, planJSON, undoSQL, markerPath string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-binlogviz.sh")
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	if markerPath != "" {
		b.WriteString(fmt.Sprintf("printf '%%s\\n' \"$*\" >> %q\n", markerPath))
	}
	b.WriteString(`if [ "$1" = "flashback" ] && [ "$2" = "verify" ]; then
  for a in "$@"; do
    if [ "$a" = "json" ]; then
      printf '%s\n' '{"schema_version":1,"command":"flashback verify","ok":true,"statements":5,"digest":"deadbeef"}'
      exit 0
    fi
  done
  cat "$3"
  exit 0
fi
for a in "$@"; do
  if [ "$a" = "--plan" ]; then
    cat <<'EOF_PLAN'
`)
	b.WriteString(strings.TrimSuffix(planJSON, "\n"))
	b.WriteString("\nEOF_PLAN\n    exit 0\n  fi\ndone\n")
	b.WriteString("cat <<'EOF_UNDO'\n")
	b.WriteString(strings.TrimSuffix(undoSQL, "\n"))
	b.WriteString("\nEOF_UNDO\nexit 0\n")
	if err := os.WriteFile(p, []byte(b.String()), 0o700); err != nil {
		t.Fatalf("write fake binlogviz script: %v", err)
	}
	return p
}

func writeFakeMySQLApplyScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-mysql.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("write fake mysql script: %v", err)
	}
	return p
}

func baseFlashbackApplyJob(execKey, expectedSHA string) model.DDLRunnerClaimedJob {
	return model.DDLRunnerClaimedJob{
		Claimed:                     true,
		JobKind:                     model.DDLRunnerJobKindFlashbackApply,
		ExecutionID:                 701,
		ExecutionKey:                execKey,
		TargetEnvironmentTier:       "staging",
		Engine:                      model.DBExecEngineMySQL,
		DatabaseName:                "appdb",
		TableName:                   "orders",
		TargetHost:                  "127.0.0.1",
		TargetPort:                  3306,
		TargetDSN:                   "fbuser:fbpass@tcp(127.0.0.1:3306)/appdb",
		ExpectedFlashbackPlanSHA256: expectedSHA,
		RecoveryCoords: &model.SQLExecRecoveryCoords{
			Engine:         model.DBExecEngineMySQL,
			GTIDScope:      model.GTIDScopeSessionExact,
			CommittedGTIDs: []string{"11111111-1111-1111-1111-111111111111:5"},
			PreBinlogFile:  "mysql-bin.000001",
			PreBinlogPos:   154,
		},
	}
}

func computeExpectedFlashbackPlanSHA(t *testing.T, planJSON, undoSQL string, job model.DDLRunnerClaimedJob) string {
	t.Helper()
	summary, err := SanitizeFlashbackPlanJSON([]byte(planJSON), model.FlashbackSourceLiveBinlog)
	if err != nil {
		t.Fatalf("SanitizeFlashbackPlanJSON: %v", err)
	}
	// Match the exact newline-terminated bytes emitted by the heredoc in writeFakeBinlogvizScript.
	undoBytes := []byte(strings.TrimSuffix(undoSQL, "\n") + "\n")
	sum := sha256.Sum256(undoBytes)
	summary.ArtifactSHA256 = hex.EncodeToString(sum[:])
	summary.DatabaseName = job.DatabaseName
	summary.TableName = job.TableName
	summary.CommittedGTIDs = append([]string(nil), job.RecoveryCoords.CommittedGTIDs...)
	return model.ComputeFlashbackPlanSHA256(summary)
}

func TestRunFlashbackApply(t *testing.T) {
	t.Parallel()

	const validPlanJSON = `{
  "plan_version": 2,
  "experimental": true,
  "transactions": 1,
  "rows": 5,
  "tables": [
    {"table": "appdb.orders", "insert": 0, "update": 5, "delete": 0}
  ],
  "conflict_policy": "guard",
  "conflicts": {"count": 1},
  "guarded_statements": 5,
  "would_refuse": false,
  "refusal": null,
  "warnings": []
}`
	const refusedPlanJSON = `{
  "plan_version": 2,
  "experimental": true,
  "transactions": 1,
  "rows": 2,
  "tables": [],
  "conflict_policy": "refuse",
  "conflicts": {"count": 1},
  "would_refuse": true,
  "refusal": {"kind": "conflict", "reason": "later_write"},
  "warnings": []
}`
	const undoSQL = "START TRANSACTION;\nUPDATE `appdb`.`orders` SET `status`='old' WHERE `id`=1;\nCOMMIT;"

	// Reuse one immutable fake binlogviz script for subtests sharing validPlanJSON + undoSQL
	// to avoid redundant per-file OS executable scanning under parallel test runs.
	sharedValidFakeBV := writeFakeBinlogvizScript(t, validPlanJSON, undoSQL, "")

	t.Run("invalid_or_missing_expected_sha256", func(t *testing.T) {
		t.Parallel()
		bvMarker := filepath.Join(t.TempDir(), "binlogviz.called")
		mysqlMarker := filepath.Join(t.TempDir(), "mysql.called")
		fakeBV := writeFakeBinlogvizScript(t, validPlanJSON, undoSQL, bvMarker)
		fakeMySQL := writeFakeMySQLApplyScript(t, fmt.Sprintf("touch %q\nexit 0\n", mysqlMarker))

		for _, badSHA := range []string{"", "not-a-hex-digest", strings.Repeat("g", 64), strings.Repeat("a", 63)} {
			res := RunFlashbackApply(context.Background(), baseFlashbackApplyJob("exec_fb_badsha", badSHA), BinlogvizRunOptions{
				BinlogvizBinary:       fakeBV,
				MySQLBinary:           fakeMySQL,
				WorkDir:               t.TempDir(),
				AllowInsecureLocalDev: true,
			})
			if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != "validation_failed" {
				t.Fatalf("badSHA=%q: got %+v, want outcome=failed errorCode=validation_failed", badSHA, res)
			}
		}
		if _, err := os.Stat(bvMarker); !os.IsNotExist(err) {
			t.Fatalf("binlogviz must never be invoked when expectedFlashbackPlanSha256 is invalid (stat err=%v)", err)
		}
		if _, err := os.Stat(mysqlMarker); !os.IsNotExist(err) {
			t.Fatalf("mysql must never be invoked when expectedFlashbackPlanSha256 is invalid (stat err=%v)", err)
		}
	})

	t.Run("plan_would_refuse", func(t *testing.T) {
		t.Parallel()
		mysqlMarker := filepath.Join(t.TempDir(), "mysql.called")
		fakeBV := writeFakeBinlogvizScript(t, refusedPlanJSON, undoSQL, "")
		fakeMySQL := writeFakeMySQLApplyScript(t, fmt.Sprintf("touch %q\nexit 0\n", mysqlMarker))

		job := baseFlashbackApplyJob("exec_fb_refuse", strings.Repeat("a", 64))
		res := RunFlashbackApply(context.Background(), job, BinlogvizRunOptions{
			BinlogvizBinary:       fakeBV,
			MySQLBinary:           fakeMySQL,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != "sql_exec_precheck_failed" {
			t.Fatalf("got %+v, want outcome=failed errorCode=sql_exec_precheck_failed", res)
		}
		if _, err := os.Stat(mysqlMarker); !os.IsNotExist(err) {
			t.Fatalf("mysql must never be invoked when plan.WouldRefuse is true (stat err=%v)", err)
		}
	})

	t.Run("anti_toctou_sha256_mismatch", func(t *testing.T) {
		t.Parallel()
		mysqlMarker := filepath.Join(t.TempDir(), "mysql.called")
		job := baseFlashbackApplyJob("exec_fb_mismatch", "")
		// Compute expected digest for the originally previewed undo SQL, then serve mutated undo SQL at apply time.
		job.ExpectedFlashbackPlanSHA256 = computeExpectedFlashbackPlanSHA(t, validPlanJSON, undoSQL, job)

		driftedUndoSQL := undoSQL + "\n-- mutated between preview and apply"
		fakeBV := writeFakeBinlogvizScript(t, validPlanJSON, driftedUndoSQL, "")
		fakeMySQL := writeFakeMySQLApplyScript(t, fmt.Sprintf("touch %q\nexit 0\n", mysqlMarker))

		res := RunFlashbackApply(context.Background(), job, BinlogvizRunOptions{
			BinlogvizBinary:       fakeBV,
			MySQLBinary:           fakeMySQL,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != model.SQLExecErrPlanMismatch {
			t.Fatalf("got %+v, want outcome=failed errorCode=%s", res, model.SQLExecErrPlanMismatch)
		}
		if _, err := os.Stat(mysqlMarker); !os.IsNotExist(err) {
			t.Fatalf("mysql must never be invoked on anti-TOCTOU SHA-256 mismatch (stat err=%v)", err)
		}
	})

	t.Run("fresh_pre_apply_check_freeze_and_lease_abort", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name        string
			checkErr    error
			wantErrCode string
		}{
			{
				name:        "active freeze blocks apply",
				checkErr:    errors.New("active change freeze blocked flashback apply"),
				wantErrCode: model.SQLExecErrFreezeActive,
			},
			{
				name:        "lease lost API error blocks apply",
				checkErr:    &APIError{StatusCode: http.StatusConflict, Code: "sql_exec_lease_lost", Message: "lease superseded"},
				wantErrCode: model.SQLExecErrLeaseExpired,
			},
			{
				name:        "context canceled blocks apply",
				checkErr:    context.Canceled,
				wantErrCode: model.SQLExecErrLeaseExpired,
			},
		}

		for _, tc := range cases {
			mysqlMarker := filepath.Join(t.TempDir(), "mysql.called")
			job := baseFlashbackApplyJob("exec_fb_preapply", "")
			job.ExpectedFlashbackPlanSHA256 = computeExpectedFlashbackPlanSHA(t, validPlanJSON, undoSQL, job)

			fakeMySQL := writeFakeMySQLApplyScript(t, fmt.Sprintf("touch %q\nexit 0\n", mysqlMarker))

			checkCalled := false
			res := RunFlashbackApply(context.Background(), job, BinlogvizRunOptions{
				BinlogvizBinary:       sharedValidFakeBV,
				MySQLBinary:           fakeMySQL,
				WorkDir:               t.TempDir(),
				AllowInsecureLocalDev: true,
				PreApplyCheck: func(context.Context) error {
					checkCalled = true
					return tc.checkErr
				},
			})
			if !checkCalled {
				t.Fatalf("%s: expected PreApplyCheck to be invoked after flashback verify", tc.name)
			}
			if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != tc.wantErrCode {
				t.Fatalf("%s: got %+v, want outcome=failed errorCode=%s", tc.name, res, tc.wantErrCode)
			}
			if _, err := os.Stat(mysqlMarker); !os.IsNotExist(err) {
				t.Fatalf("%s: mysql must never be invoked when PreApplyCheck fails (stat err=%v)", tc.name, err)
			}
		}
	})

	t.Run("clean_commit_with_drifted_rows_skipped", func(t *testing.T) {
		t.Parallel()
		job := baseFlashbackApplyJob("exec_fb_ok", "")
		job.ExpectedFlashbackPlanSHA256 = computeExpectedFlashbackPlanSHA(t, validPlanJSON, undoSQL, job)

		fakeMySQL := writeFakeMySQLApplyScript(t, `cat >/dev/null
printf '%s\n' 'binlogviz: undo committed with skips, 4 applied, 1 skipped'
printf '%s\n' 'binlogviz: undo skipped, 1 rows'
exit 0
`)

		res := RunFlashbackApply(context.Background(), job, BinlogvizRunOptions{
			BinlogvizBinary:       sharedValidFakeBV,
			MySQLBinary:           fakeMySQL,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			PreApplyCheck:         func(context.Context) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusSucceeded {
			t.Fatalf("got %+v, want outcome=succeeded", res)
		}
		if res.Telemetry == nil {
			t.Fatal("expected populated RollbackTelemetry on succeeded apply")
		}
		if res.Telemetry.RestoredRows != 4 || res.Telemetry.SkippedDriftedRows != 1 || !res.Telemetry.Verified {
			t.Fatalf("unexpected telemetry counts/verified: %+v", res.Telemetry)
		}
		if res.Telemetry.FlashbackPlanSHA256 != job.ExpectedFlashbackPlanSHA256 {
			t.Fatalf("telemetry plan SHA = %q, want %q", res.Telemetry.FlashbackPlanSHA256, job.ExpectedFlashbackPlanSHA256)
		}
		if res.Telemetry.SourceType != model.FlashbackSourceLiveBinlog {
			t.Fatalf("telemetry SourceType = %q, want %q", res.Telemetry.SourceType, model.FlashbackSourceLiveBinlog)
		}
	})

	t.Run("ambiguous_commit_on_nonzero_exit_without_failed_marker", func(t *testing.T) {
		t.Parallel()
		job := baseFlashbackApplyJob("exec_fb_ambig", "")
		job.ExpectedFlashbackPlanSHA256 = computeExpectedFlashbackPlanSHA(t, validPlanJSON, undoSQL, job)

		fakeMySQL := writeFakeMySQLApplyScript(t, `printf '%s\n' 'partial output before connection reset'
exit 1
`)

		res := RunFlashbackApply(context.Background(), job, BinlogvizRunOptions{
			BinlogvizBinary:       sharedValidFakeBV,
			MySQLBinary:           fakeMySQL,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			PreApplyCheck:         func(context.Context) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusUnknown || res.ErrorCode != model.SQLExecErrCommitAmbiguous {
			t.Fatalf("got %+v, want outcome=%s errorCode=%s", res, model.SQLExecStatusUnknown, model.SQLExecErrCommitAmbiguous)
		}
	})

	t.Run("startup_failure_when_mysql_binary_missing", func(t *testing.T) {
		t.Parallel()
		job := baseFlashbackApplyJob("exec_fb_nomysql", "")
		job.ExpectedFlashbackPlanSHA256 = computeExpectedFlashbackPlanSHA(t, validPlanJSON, undoSQL, job)

		missingMySQL := filepath.Join(t.TempDir(), "nonexistent-mysql-binary")

		res := RunFlashbackApply(context.Background(), job, BinlogvizRunOptions{
			BinlogvizBinary:       sharedValidFakeBV,
			MySQLBinary:           missingMySQL,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			PreApplyCheck:         func(context.Context) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != "sql_exec_failed" {
			t.Fatalf("got %+v, want outcome=%s errorCode=sql_exec_failed (NOT unknown)", res, model.SQLExecStatusFailed)
		}
	})
}

func TestBinlogvizAndMySQLSubprocesses_StripRunnerToken(t *testing.T) {
	syntheticToken := "chdr_" + strings.Repeat("9", 64)
	t.Setenv("CONTROLHUB_DDL_RUNNER_TOKEN", syntheticToken)
	t.Setenv("MYSQL_PWD", "synthetic-mysql-pwd")
	t.Setenv("PGPASSWORD", "synthetic-pg-pwd")

	const validPlanJSON = `{
  "plan_version": 2,
  "experimental": true,
  "transactions": 1,
  "rows": 5,
  "tables": [
    {"table": "appdb.orders", "insert": 0, "update": 5, "delete": 0}
  ],
  "conflict_policy": "guard",
  "conflicts": {"count": 0},
  "guarded_statements": 5,
  "would_refuse": false,
  "refusal": null,
  "warnings": []
}`
	const undoSQL = "START TRANSACTION;\nUPDATE `appdb`.`orders` SET `status`='old' WHERE `id`=1;\nCOMMIT;"

	tmpDir := t.TempDir()
	leakFile := filepath.Join(tmpDir, "secret.leaked")
	bvCallsFile := filepath.Join(tmpDir, "bv.calls")
	bvEnvFile := filepath.Join(tmpDir, "bv.env")
	mysqlCallsFile := filepath.Join(tmpDir, "mysql.calls")
	mysqlEnvFile := filepath.Join(tmpDir, "mysql.env")

	fakeBV := filepath.Join(tmpDir, "fake-binlogviz-env.sh")
	var bvBody strings.Builder
	bvBody.WriteString("#!/bin/sh\n")
	bvBody.WriteString(fmt.Sprintf("if [ -n \"${CONTROLHUB_DDL_RUNNER_TOKEN:-}\" ] || [ -n \"${MYSQL_PWD:-}\" ] || [ -n \"${PGPASSWORD:-}\" ]; then printf 'LEAK\\n' >> %q; exit 99; fi\n", leakFile))
	bvBody.WriteString(fmt.Sprintf("env >> %q\n", bvEnvFile))
	bvBody.WriteString(fmt.Sprintf("printf 'call\\n' >> %q\n", bvCallsFile))
	bvBody.WriteString(`if [ "$1" = "flashback" ] && [ "$2" = "verify" ]; then
  for a in "$@"; do
    if [ "$a" = "json" ]; then
      printf '%s\n' '{"schema_version":1,"command":"flashback verify","ok":true,"statements":5,"digest":"deadbeef"}'
      exit 0
    fi
  done
  cat "$3"
  exit 0
fi
for a in "$@"; do
  if [ "$a" = "--plan" ]; then
    cat <<'EOF_PLAN'
`)
	bvBody.WriteString(validPlanJSON)
	bvBody.WriteString("\nEOF_PLAN\n    exit 0\n  fi\ndone\ncat <<'EOF_UNDO'\n")
	bvBody.WriteString(undoSQL)
	bvBody.WriteString("\nEOF_UNDO\nexit 0\n")
	if err := os.WriteFile(fakeBV, []byte(bvBody.String()), 0o700); err != nil {
		t.Fatalf("write fake binlogviz script: %v", err)
	}

	fakeMySQL := writeFakeMySQLApplyScript(t, fmt.Sprintf(`if [ -n "${CONTROLHUB_DDL_RUNNER_TOKEN:-}" ] || [ -n "${MYSQL_PWD:-}" ] || [ -n "${PGPASSWORD:-}" ]; then
  printf 'LEAK\n' >> %q
  exit 99
fi
env >> %q
printf 'call\n' >> %q
cat >/dev/null
printf '%%s\n' 'binlogviz: undo committed, 5 statements'
exit 0
`, leakFile, mysqlEnvFile, mysqlCallsFile))

	planJob := baseFlashbackApplyJob("exec_fb_env_plan", "")
	planJob.JobKind = model.DDLRunnerJobKindFlashbackPlan
	planRes := RunFlashbackPlan(context.Background(), planJob, BinlogvizRunOptions{
		BinlogvizBinary:       fakeBV,
		MySQLBinary:           fakeMySQL,
		WorkDir:               tmpDir,
		AllowInsecureLocalDev: true,
	})
	if planRes.Outcome != model.SQLExecStatusSucceeded || planRes.Plan == nil {
		t.Fatalf("RunFlashbackPlan failed: %+v", planRes)
	}

	applyJob := baseFlashbackApplyJob("exec_fb_env_apply", planRes.Plan.PlanSHA256)
	applyRes := RunFlashbackApply(context.Background(), applyJob, BinlogvizRunOptions{
		BinlogvizBinary:       fakeBV,
		MySQLBinary:           fakeMySQL,
		WorkDir:               tmpDir,
		AllowInsecureLocalDev: true,
		PreApplyCheck:         func(context.Context) error { return nil },
	})
	if applyRes.Outcome != model.SQLExecStatusSucceeded || applyRes.Telemetry == nil || !applyRes.Telemetry.Verified {
		t.Fatalf("RunFlashbackApply failed: %+v", applyRes)
	}

	if _, err := os.Stat(leakFile); !os.IsNotExist(err) {
		t.Fatalf("SECURITY VIOLATION: secret env leaked to binlogviz or mysql subprocess (stat err=%v)", err)
	}

	// Verify every expected subprocess invocation actually ran (2 in plan + 4 in apply = 6 binlogviz, 1 mysql).
	bvCallsBytes, err := os.ReadFile(bvCallsFile)
	if err != nil {
		t.Fatalf("read bv calls: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(bvCallsBytes)), "\n")); got != 6 {
		t.Fatalf("expected 6 binlogviz subprocess invocations across plan+apply, got %d", got)
	}
	mysqlCallsBytes, err := os.ReadFile(mysqlCallsFile)
	if err != nil {
		t.Fatalf("read mysql calls: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(mysqlCallsBytes)), "\n")); got != 1 {
		t.Fatalf("expected 1 mysql subprocess invocation during apply, got %d", got)
	}

	for name, p := range map[string]string{"binlogviz": bvEnvFile, "mysql": mysqlEnvFile} {
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			t.Fatalf("read %s env: %v", name, rErr)
		}
		text := string(raw)
		for _, forbidden := range []string{
			"CONTROLHUB_DDL_RUNNER_TOKEN",
			syntheticToken,
			"MYSQL_PWD",
			"synthetic-mysql-pwd",
			"PGPASSWORD",
			"synthetic-pg-pwd",
		} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("SECURITY VIOLATION: %s child env leaked %q:\n%s", name, forbidden, text)
			}
		}
	}
}
