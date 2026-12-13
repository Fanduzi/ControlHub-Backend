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
}
