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
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestWritePGPassFilePermissionsAndEscaping(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pgpass-priv")
	rawPass := `s3cr:et\pass:word\end`
	path, err := WritePGPassFile(dir, "10.0.0.15", 5432, "app:db", `repack\user`, rawPass)
	if err != nil {
		t.Fatalf("WritePGPassFile failed: %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir perm = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat .pgpass: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf(".pgpass perm = %o, want 0600", fileInfo.Mode().Perm())
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read .pgpass: %v", err)
	}
	want := `10.0.0.15:5432:app\:db:repack\\user:s3cr\:et\\pass\:word\\end` + "\n"
	if string(content) != want {
		t.Fatalf(".pgpass content = %q, want %q", string(content), want)
	}

	if _, err := WritePGPassFile(dir, "10.0.0.15", 5432, "appdb", "repack", "bad\nline"); err == nil {
		t.Fatal("expected newline injection in password to be rejected")
	}
}

func TestBuildPGRepackArgsClosedAndNoSecrets(t *testing.T) {
	args, err := BuildPGRepackArgs(PGRepackArgvInput{
		Host:           "10.0.0.22",
		Port:           5432,
		Database:       "orders_pg",
		Username:       "repack_svc",
		SchemaName:     "public",
		TableName:      `orders"2026`,
		WaitTimeoutSec: 90,
		Jobs:           2,
		OnlyIndexes:    true,
	})
	if err != nil {
		t.Fatalf("BuildPGRepackArgs failed: %v", err)
	}

	want := []string{
		"--host", "10.0.0.22",
		"--port", "5432",
		"--dbname", "orders_pg",
		"--username", "repack_svc",
		"--table", `"public"."orders""2026"`,
		"--wait-timeout", "90",
		"--no-kill-backend",
		"--jobs", "2",
		"--only-indexes",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}

	for _, a := range args {
		lower := strings.ToLower(a)
		if strings.Contains(lower, "password") || strings.Contains(lower, "pgpass") || a == "-c" || a == "sh" {
			t.Fatalf("forbidden secret or shell arg in argv: %q", a)
		}
	}

	// System schema and out-of-bounds options must be rejected.
	if _, err := BuildPGRepackArgs(PGRepackArgvInput{
		Host: "10.0.0.22", Port: 5432, Database: "orders_pg", Username: "u",
		SchemaName: "pg_catalog", TableName: "pg_class",
	}); err == nil {
		t.Fatal("expected pg_catalog schema to be rejected")
	}
	if _, err := BuildPGRepackArgs(PGRepackArgvInput{
		Host: "10.0.0.22", Port: 5432, Database: "orders_pg", Username: "u",
		SchemaName: "public", TableName: "orders", WaitTimeoutSec: 500,
	}); err == nil {
		t.Fatal("expected out-of-range waitTimeoutSec to be rejected")
	}
	if _, err := BuildPGRepackArgs(PGRepackArgvInput{
		Host: "10.0.0.22", Port: 5432, Database: "orders_pg", Username: "u",
		SchemaName: "public", TableName: "orders", Jobs: 9,
	}); err == nil {
		t.Fatal("expected out-of-range jobs to be rejected")
	}
}

func writeFakePGRepackScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-pg_repack.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake pg_repack script: %v", err)
	}
	return p
}

func baseClaimedPGRepackJob() model.DDLRunnerClaimedJob {
	return model.DDLRunnerClaimedJob{
		ExecutionID:           901,
		ExecutionKey:          "exec-pgrepack-901",
		JobKind:               model.DDLRunnerJobKindPGRepack,
		TargetResourceID:      42,
		TargetEnvironmentTier: "staging",
		DatabaseName:          "orders_pg",
		SchemaName:            "public",
		TableName:             "orders",
		TargetHost:            "127.0.0.1",
		TargetPort:            5432,
		TargetDSN:             "postgres://repack_svc:Sup3r%3ASec%5Cret%21@127.0.0.1:5432/orders_pg?sslmode=disable",
		LeaseToken:            "lease-token-901",
		AttemptEpoch:          1,
		Step: &model.SQLExecPlanStep{
			Ordinal:      1,
			Kind:         model.SQLExecModePGRepack,
			DDLSubKind:   "pg_repack_table",
			DatabaseName: "orders_pg",
			SchemaName:   "public",
			TableName:    "orders",
			ObjectName:   `"public"."orders"`,
		},
		Bounds: &model.SQLExecPlanBounds{
			PGRepackOptions: &model.SQLExecPGRepackBounds{
				OnlyIndexes:    false,
				WaitTimeoutSec: 60,
				Jobs:           2,
				NoKillBackend:  false, // runner MUST force --no-kill-backend anyway
			},
		},
	}
}

func TestRunPGRepackJob_HappyPathPGPassCleanupArgvAndProgress(t *testing.T) {
	probeFile := filepath.Join(t.TempDir(), "probe.txt")
	pgpassPathRecord := filepath.Join(t.TempDir(), "pgpass-path.txt")

	script := writeFakePGRepackScript(t, `
echo "ARGV=$*" > "`+probeFile+`"
echo "PGPASSFILE=$PGPASSFILE" >> "`+probeFile+`"
echo "PGPASSWORD_SET=${PGPASSWORD:-unset}" >> "`+probeFile+`"
if [ -f "$PGPASSFILE" ]; then
  echo "PGPASS_EXISTS=1" >> "`+probeFile+`"
  ls -l "$PGPASSFILE" | awk '{print "PGPASS_MODE=" $1}' >> "`+probeFile+`"
  echo "$PGPASSFILE" > "`+pgpassPathRecord+`"
fi
echo "INFO: repacking table \"public\".\"orders\""
echo "INFO: Copying data (1/4) 25.0%"
echo "INFO: Creating index (3/4) 75.0%"
echo "INFO: Swapping tables"
exit 0
`)

	lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
	job := baseClaimedPGRepackJob()
	res := RunPGRepackJob(context.Background(), job, PGRepackRunOptions{
		PGRepackBinary:        script,
		WorkDir:               t.TempDir(),
		AllowInsecureLocalDev: true,
		Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		LeaseState:            lease,
	})

	if res.Outcome != model.SQLExecStatusSucceeded {
		t.Fatalf("Outcome = %q, errCode=%q, summary=%q, log=%q", res.Outcome, res.ErrorCode, res.ErrorSummary, res.LogTail)
	}
	if res.ProgressPercent == nil || *res.ProgressPercent != 100.0 {
		t.Fatalf("ProgressPercent = %v, want 100.0", res.ProgressPercent)
	}

	probeBytes, err := os.ReadFile(probeFile)
	if err != nil {
		t.Fatalf("read probe file: %v", err)
	}
	probe := string(probeBytes)
	if !strings.Contains(probe, "--no-kill-backend") || !strings.Contains(probe, "--table \"public\".\"orders\"") {
		t.Fatalf("unexpected argv probe:\n%s", probe)
	}
	if !strings.Contains(probe, "PGPASSWORD_SET=unset") {
		t.Fatalf("PGPASSWORD must NEVER be set in subprocess env:\n%s", probe)
	}
	if strings.Contains(probe, "Sup3r") {
		t.Fatalf("raw password leaked into probe:\n%s", probe)
	}
	if !strings.Contains(probe, "PGPASS_EXISTS=1") || !strings.Contains(probe, "PGPASS_MODE=-rw-------") {
		t.Fatalf("expected ephemeral 0600 PGPASSFILE during execution:\n%s", probe)
	}

	// Ephemeral PGPASSFILE and run dir MUST be removed after exit.
	recordedPathBytes, err := os.ReadFile(pgpassPathRecord)
	if err != nil {
		t.Fatalf("read recorded pgpass path: %v", err)
	}
	recordedPGPass := strings.TrimSpace(string(recordedPathBytes))
	if _, err := os.Stat(recordedPGPass); !os.IsNotExist(err) {
		t.Fatalf("expected PGPASSFILE %q to be deleted after exit, stat err=%v", recordedPGPass, err)
	}
	if _, err := os.Stat(filepath.Dir(recordedPGPass)); !os.IsNotExist(err) {
		t.Fatalf("expected job runDir %q to be deleted after exit, stat err=%v", filepath.Dir(recordedPGPass), err)
	}

	// Lease coordinator must have recorded live progress updates.
	req := lease.BuildLeaseRequest(job.LeaseToken, job.AttemptEpoch)
	if req.ProgressPercent == nil || *req.ProgressPercent < 75.0 {
		t.Fatalf("expected lease progress >= 75.0 from parsed output, got %v", req.ProgressPercent)
	}
}

func TestRunPGRepackJob_CancelEscalatesSIGTERMToSIGKILL(t *testing.T) {
	pgpassRecord := filepath.Join(t.TempDir(), "pgpass-cancel.txt")
	// Script traps SIGTERM and refuses to exit so runner MUST escalate to SIGKILL.
	script := writeFakePGRepackScript(t, `
trap '' TERM
echo "$PGPASSFILE" > "`+pgpassRecord+`"
echo "INFO: repacking table \"public\".\"orders\""
while true; do sleep 1; done
`)

	lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
	go func() {
		time.Sleep(150 * time.Millisecond)
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
			SignalSeq:      7,
			ControlSignal:  model.SQLExecSignalCancel,
		})
	}()

	start := time.Now()
	res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
		PGRepackBinary:        script,
		WorkDir:               t.TempDir(),
		SignalPollInterval:    40 * time.Millisecond,
		KillGrace:             150 * time.Millisecond,
		AllowInsecureLocalDev: true,
		Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		LeaseState:            lease,
	})
	elapsed := time.Since(start)

	if res.Outcome != model.SQLExecStatusCancelled || res.ErrorCode != "sql_exec_cancelled" || res.AckedSignalSeq != 7 {
		t.Fatalf("unexpected cancel result: %+v", res)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("cancel escalation took too long: %v", elapsed)
	}
	if b, err := os.ReadFile(pgpassRecord); err == nil {
		if _, stErr := os.Stat(strings.TrimSpace(string(b))); !os.IsNotExist(stErr) {
			t.Fatalf("expected PGPASSFILE cleaned up after cancel, stat err=%v", stErr)
		}
	}
}

func TestRunPGRepackJob_FreezeActiveLeaseLostScrubbingAndAntiDrift(t *testing.T) {
	t.Run("freezeActive aborts with change_freeze_active", func(t *testing.T) {
		script := writeFakePGRepackScript(t, `echo "INFO: Copying data 20%"; sleep 30`)
		lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
		go func() {
			time.Sleep(120 * time.Millisecond)
			lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
				LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
				FreezeActive:   true,
			})
		}()

		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			SignalPollInterval:    40 * time.Millisecond,
			KillGrace:             150 * time.Millisecond,
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
			LeaseState:            lease,
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != model.SQLExecErrFreezeActive {
			t.Fatalf("unexpected freeze result: %+v", res)
		}
	})

	t.Run("leaseLost aborts with unknown + sql_exec_lease_lost", func(t *testing.T) {
		script := writeFakePGRepackScript(t, `echo "INFO: Copying data 30%"; sleep 30`)
		lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
		go func() {
			time.Sleep(120 * time.Millisecond)
			lease.MarkLeaseLost()
		}()

		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			SignalPollInterval:    40 * time.Millisecond,
			KillGrace:             150 * time.Millisecond,
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
			LeaseState:            lease,
		})
		if res.Outcome != model.SQLExecStatusUnknown || res.ErrorCode != "sql_exec_lease_lost" {
			t.Fatalf("unexpected leaseLost result: %+v", res)
		}
	})

	t.Run("stderr credential scrubbing on failure", func(t *testing.T) {
		script := writeFakePGRepackScript(t, `
printf '%s\n' 'ERROR: failed connecting to postgres://repack_svc:Sup3r%3ASec%5Cret%21@127.0.0.1:5432/orders_pg' >&2
printf '%s\n' 'ERROR: bad pgpass 127.0.0.1:5432:orders_pg:repack_svc:Sup3r\:Sec\\ret!' >&2
printf '%s\n' 'password=Sup3r:Sec\ret!' >&2
exit 1
`)
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != "sql_exec_failed" {
			t.Fatalf("unexpected failure result: %+v", res)
		}
		for _, leaked := range []string{"Sup3r", `Sec\ret!`, `Sec\\ret!`} {
			if strings.Contains(res.ErrorSummary, leaked) || strings.Contains(res.LogTail, leaked) {
				t.Fatalf("secret %q leaked! summary=%q logTail=%q", leaked, res.ErrorSummary, res.LogTail)
			}
		}
	})

	t.Run("CMDB endpoint anti-drift rejects mismatched DSN host", func(t *testing.T) {
		job := baseClaimedPGRepackJob()
		job.TargetHost = "10.0.0.99" // mismatches DSN host 127.0.0.1
		res := RunPGRepackJob(context.Background(), job, PGRepackRunOptions{
			PGRepackBinary:        "/bin/false",
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != "sql_exec_precheck_failed" {
			t.Fatalf("expected anti-drift precheck failure, got %+v", res)
		}
		if strings.Contains(res.ErrorSummary, "Sup3r") {
			t.Fatalf("password leaked in anti-drift error: %q", res.ErrorSummary)
		}
	})
}

func TestRunnerHeartbeatReportsPGRepackVersion(t *testing.T) {
	fakeRepack := writeFakePGRepackScript(t, `
if [ "$1" = "--version" ]; then
  echo "pg_repack 1.5.0"
  exit 0
fi
exit 1
`)

	var received model.DDLRunnerHeartbeatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ddl-runner/heartbeat" {
			_ = json.NewDecoder(r.Body).Decode(&received)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runnerId":1,"runnerKey":"rk_pg","status":"active","lastHeartbeatAt":"2026-12-17T00:00:00Z"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		BaseURL:               srv.URL,
		Token:                 "chdr_" + strings.Repeat("a", 64),
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	runner := NewRunner(client, RunnerConfig{
		PGRepackBinary: fakeRepack,
		WorkDir:        t.TempDir(),
	})
	if _, err := runner.SendHeartbeat(context.Background()); err != nil {
		t.Fatalf("SendHeartbeat: %v", err)
	}
	if received.PgRepackVersion != "pg_repack 1.5.0" {
		t.Fatalf("received.PgRepackVersion = %q, want %q", received.PgRepackVersion, "pg_repack 1.5.0")
	}
	if received.RunnerVersion != "v1.19.0" {
		t.Fatalf("received.RunnerVersion = %q, want v1.19.0", received.RunnerVersion)
	}
}
