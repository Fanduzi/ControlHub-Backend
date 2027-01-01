package ddlrunner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

func TestWritePGPassFilePermissionsAndEscaping(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	tmp := t.TempDir()
	pgpassRecord := filepath.Join(tmp, "pgpass-cancel.txt")
	readyFile := filepath.Join(tmp, "ready")
	// Script traps SIGTERM and refuses to exit so runner MUST escalate to SIGKILL.
	script := writeFakePGRepackScript(t, `
trap '' TERM
echo "$PGPASSFILE" > "`+pgpassRecord+`"
echo "INFO: repacking table \"public\".\"orders\""
touch "`+readyFile+`"
while true; do sleep 1; done
`)

	lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
	readySeenCh := make(chan bool, 1)
	cancelAtCh := make(chan time.Time, 1)
	go func() {
		readySeen := false
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				readySeen = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		readySeenCh <- readySeen
		cancelAtCh <- time.Now()
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
			SignalSeq:      7,
			ControlSignal:  model.SQLExecSignalCancel,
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
	finishedAt := time.Now()
	cancelAt := <-cancelAtCh
	if !<-readySeenCh {
		t.Fatalf("timed out waiting for readyFile %q before cancel signal", readyFile)
	}
	elapsed := finishedAt.Sub(cancelAt)

	if res.Outcome != model.SQLExecStatusUnknown || res.ErrorCode != "sql_exec_cancelled" || res.AckedSignalSeq != 7 {
		t.Fatalf("in-flight cancel must return unknown for reconciliation: %+v", res)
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
	t.Parallel()
	t.Run("freezeActive aborts with change_freeze_active", func(t *testing.T) {
		t.Parallel()
		readyFile := filepath.Join(t.TempDir(), "ready")
		script := writeFakePGRepackScript(t, `echo "INFO: Copying data 20%"; touch "`+readyFile+`"; sleep 30`)
		lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
		readySeenCh := make(chan bool, 1)
		go func() {
			readySeen := false
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(readyFile); err == nil {
					readySeen = true
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			readySeenCh <- readySeen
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
		if !<-readySeenCh {
			t.Fatalf("timed out waiting for readyFile %q before freeze signal", readyFile)
		}
		if res.Outcome != model.SQLExecStatusUnknown || res.ErrorCode != model.SQLExecErrFreezeActive {
			t.Fatalf("in-flight freeze must return unknown for reconciliation: %+v", res)
		}
	})

	t.Run("leaseLost aborts with unknown + sql_exec_lease_lost", func(t *testing.T) {
		t.Parallel()
		readyFile := filepath.Join(t.TempDir(), "ready")
		script := writeFakePGRepackScript(t, `echo "INFO: Copying data 30%"; touch "`+readyFile+`"; sleep 30`)
		lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
		readySeenCh := make(chan bool, 1)
		go func() {
			readySeen := false
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(readyFile); err == nil {
					readySeen = true
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			readySeenCh <- readySeen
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
		if !<-readySeenCh {
			t.Fatalf("timed out waiting for readyFile %q before lease loss", readyFile)
		}
		if res.Outcome != model.SQLExecStatusUnknown || res.ErrorCode != "sql_exec_lease_lost" {
			t.Fatalf("unexpected leaseLost result: %+v", res)
		}
	})

	t.Run("stderr credential scrubbing on failure", func(t *testing.T) {
		t.Parallel()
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
		t.Parallel()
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
	if received.RunnerVersion != version.Tag() {
		t.Fatalf("received.RunnerVersion = %q, want %q", received.RunnerVersion, version.Tag())
	}
}

func TestRunPGRepackJob_PreservesQuotedTrailingSpaceRelationsSideBySide(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		schema     string
		table      string
		wantObject string
	}{
		{"plain orders", "public", "orders", `"public"."orders"`},
		{"trailing-space orders", "public", "orders ", `"public"."orders "`},
		{"trailing-space schema and table", "my schema ", "orders ", `"my schema "."orders "`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argvFile := filepath.Join(t.TempDir(), "argv.txt")
			script := writeFakePGRepackScript(t, `
for arg in "$@"; do
  printf '%s\n' "$arg" >> "`+argvFile+`"
done
echo 'INFO: repacking table `+tc.wantObject+`'
exit 0
`)
			job := baseClaimedPGRepackJob()
			job.SchemaName = tc.schema
			job.TableName = tc.table
			job.Step.SchemaName = tc.schema
			job.Step.TableName = tc.table
			job.Step.ObjectName = tc.wantObject

			var inspectedSchema, inspectedTable string
			res := RunPGRepackJob(context.Background(), job, PGRepackRunOptions{
				PGRepackBinary:        script,
				WorkDir:               t.TempDir(),
				AllowInsecureLocalDev: true,
				Precheck: func(_ context.Context, j model.DDLRunnerClaimedJob) error {
					_, s, tbl, obj, err := resolvePGRepackTarget(j)
					if err != nil {
						return err
					}
					if obj != tc.wantObject {
						t.Fatalf("precheck object = %q, want %q", obj, tc.wantObject)
					}
					inspectedSchema = s
					inspectedTable = tbl
					return nil
				},
			})
			if res.Outcome != model.SQLExecStatusSucceeded {
				t.Fatalf("Outcome = %q, summary=%q", res.Outcome, res.ErrorSummary)
			}
			if inspectedSchema != tc.schema || inspectedTable != tc.table {
				t.Fatalf("inspected = (%q, %q), want (%q, %q)", inspectedSchema, inspectedTable, tc.schema, tc.table)
			}
			rawArgs, err := os.ReadFile(argvFile)
			if err != nil {
				t.Fatalf("read argv file: %v", err)
			}
			lines := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
			tableIdx := slices.Index(lines, "--table")
			if tableIdx < 0 || tableIdx+1 >= len(lines) {
				t.Fatalf("missing --table in argv: %#v", lines)
			}
			if lines[tableIdx+1] != tc.wantObject {
				t.Fatalf("argv --table = %q, want %q", lines[tableIdx+1], tc.wantObject)
			}
		})
	}

	// Mismatched claimed table vs approved step object must be rejected before launch.
	marker := filepath.Join(t.TempDir(), "should-not-run")
	script := writeFakePGRepackScript(t, `touch "`+marker+`"; echo 'INFO: repacking table "public"."orders"'`)
	mismatchJob := baseClaimedPGRepackJob()
	mismatchJob.TableName = "orders"
	mismatchJob.Step.TableName = "orders "
	mismatchJob.Step.ObjectName = `"public"."orders "`
	res := RunPGRepackJob(context.Background(), mismatchJob, PGRepackRunOptions{
		PGRepackBinary:        script,
		WorkDir:               t.TempDir(),
		AllowInsecureLocalDev: true,
		Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
	})
	if res.Outcome != model.SQLExecStatusFailed {
		t.Fatalf("expected mismatch rejection, got %+v", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executable must not run when claimed table mismatches approved step")
	}
}

func TestRunPGRepackJob_ZeroExitSkipIndexFailureAndUnconfirmedOutput(t *testing.T) {
	t.Parallel()
	t.Run("real pg_repack 1.5.3 lock-timeout skip exiting 0 fails instead of succeeding", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `
echo 'INFO: repacking table "public"."orders"' >&2
echo 'WARNING: timed out, do not cancel conflicting backends' >&2
echo 'INFO: Skipping repack public.orders due to timeout' >&2
exit 0
`)
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed {
			t.Fatalf("Outcome = %q, want failed (summary=%q)", res.Outcome, res.ErrorSummary)
		}
		if !strings.Contains(strings.ToLower(res.ErrorSummary), "timeout") {
			t.Fatalf("expected timeout skip summary, got %q", res.ErrorSummary)
		}
	})

	t.Run("index mode failure exiting 0 fails instead of succeeding", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `
echo 'INFO: repacking indexes of "public"."orders"' >&2
echo 'WARNING: Error with create index: ERROR: could not create unique index "idx_orders_code"' >&2
exit 0
`)
		job := baseClaimedPGRepackJob()
		job.Bounds.PGRepackOptions.OnlyIndexes = true
		res := RunPGRepackJob(context.Background(), job, PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed {
			t.Fatalf("Outcome = %q, want failed (summary=%q)", res.Outcome, res.ErrorSummary)
		}
	})

	t.Run("skip marker before >24KiB of benign trailing logs is still detected independently of tail buffer", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `
echo 'WARNING: timed out, do not cancel conflicting backends' >&2
echo 'INFO: Skipping repack public.orders due to timeout' >&2
i=0
while [ $i -lt 400 ]; do
  echo "INFO: benign progress padding line number $i xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
  i=$((i + 1))
done
exit 0
`)
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed {
			t.Fatalf("expected failed even after tail buffer rollover, got %+v", res)
		}
	})

	t.Run("exit 0 without positive repack work evidence returns unknown", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `exit 0`)
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusUnknown {
			t.Fatalf("Outcome = %q, want unknown (summary=%q)", res.Outcome, res.ErrorSummary)
		}
	})

	t.Run("post-swap error exiting 0 returns unknown for reconciliation", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `
echo 'INFO: repacking table "public"."orders"' >&2
echo 'INFO: Swapping tables' >&2
echo 'ERROR: failed during cleanup drop of repack temp table' >&2
exit 0
`)
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusUnknown {
			t.Fatalf("Outcome = %q, want unknown (summary=%q)", res.Outcome, res.ErrorSummary)
		}
	})
}

func TestRunPGRepackJob_PreLaunchLeaseGatePreventsExecution(t *testing.T) {
	t.Parallel()
	t.Run("direct LeaseState freezeActive blocks launch without invoking binary", func(t *testing.T) {
		t.Parallel()
		marker := filepath.Join(t.TempDir(), "invoked")
		script := writeFakePGRepackScript(t, `touch "`+marker+`"; echo 'INFO: repacking table "public"."orders"'`)
		lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
			FreezeActive:   true,
		})
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			LeaseState:            lease,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed || res.ErrorCode != model.SQLExecErrFreezeActive {
			t.Fatalf("unexpected pre-launch freeze result: %+v", res)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("pg_repack binary must NEVER be invoked when freezeActive=true")
		}
	})

	t.Run("direct LeaseState cancel blocks launch and acknowledges signalSeq cleanly", func(t *testing.T) {
		t.Parallel()
		marker := filepath.Join(t.TempDir(), "invoked")
		script := writeFakePGRepackScript(t, `touch "`+marker+`"; echo 'INFO: repacking table "public"."orders"'`)
		lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
			SignalSeq:      7,
			ControlSignal:  model.SQLExecSignalCancel,
		})
		res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			LeaseState:            lease,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusCancelled || res.ErrorCode != "sql_exec_cancelled" || res.AckedSignalSeq != 7 {
			t.Fatalf("unexpected pre-launch cancel result: %+v", res)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("pg_repack binary must NEVER be invoked when controlSignal=cancel")
		}
	})

	t.Run("Runner.RunOnce renews lease immediately after precheck before launch", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			leaseResp       model.DDLRunnerLeaseResponse
			leaseStatusCode int
			wantComplete    bool
			wantOutcome     string
			wantErrCode     string
			wantAckSeq      uint64
		}{
			{
				name:            "freeze active from immediate renewal",
				leaseStatusCode: http.StatusOK,
				leaseResp:       model.DDLRunnerLeaseResponse{Renewed: true, LeaseExpiresAt: time.Now().UTC().Add(time.Minute), FreezeActive: true},
				wantComplete:    true,
				wantOutcome:     model.SQLExecStatusFailed,
				wantErrCode:     model.SQLExecErrFreezeActive,
			},
			{
				name:            "cancel signal from immediate renewal",
				leaseStatusCode: http.StatusOK,
				leaseResp:       model.DDLRunnerLeaseResponse{Renewed: true, LeaseExpiresAt: time.Now().UTC().Add(time.Minute), SignalSeq: 11, ControlSignal: model.SQLExecSignalCancel},
				wantComplete:    true,
				wantOutcome:     model.SQLExecStatusCancelled,
				wantErrCode:     "sql_exec_cancelled",
				wantAckSeq:      11,
			},
			{
				name:            "denied renewal fences launch without completing",
				leaseStatusCode: http.StatusOK,
				leaseResp:       model.DDLRunnerLeaseResponse{Renewed: false},
				wantComplete:    false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				marker := filepath.Join(t.TempDir(), "invoked")
				script := writeFakePGRepackScript(t, `
if [ "$1" = "--version" ]; then
  echo "pg_repack 1.5.3"
  exit 0
fi
touch "`+marker+`"
echo 'INFO: repacking table "public"."orders"'
`)
				var (
					renewCalls    atomic.Int32
					completeCalls atomic.Int32
					completeReq   model.DDLRunnerCompleteRequest
				)
				job := baseClaimedPGRepackJob()
				job.Claimed = true
				exp := time.Now().UTC().Add(2 * time.Minute)
				job.LeaseExpiresAt = &exp

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/ddl-runner/claim":
						_ = json.NewEncoder(w).Encode(job)
					case "/ddl-runner/executions/901/lease":
						renewCalls.Add(1)
						w.WriteHeader(tc.leaseStatusCode)
						_ = json.NewEncoder(w).Encode(tc.leaseResp)
					case "/ddl-runner/executions/901/complete":
						completeCalls.Add(1)
						_ = json.NewDecoder(r.Body).Decode(&completeReq)
						_ = json.NewEncoder(w).Encode(model.DDLRunnerCompleteResponse{ExecutionID: 901, Status: completeReq.Outcome})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer srv.Close()

				client, err := NewClient(ClientConfig{
					BaseURL:               srv.URL,
					Token:                 "chdr_" + strings.Repeat("b", 64),
					AllowInsecureLocalDev: true,
				})
				if err != nil {
					t.Fatalf("NewClient: %v", err)
				}
				runner := NewRunner(client, RunnerConfig{
					PGRepackBinary:        script,
					WorkDir:               t.TempDir(),
					LeaseRenewInterval:    30 * time.Second, // far longer than test duration so only immediate pre-launch renewal fires
					AllowInsecureLocalDev: true,
					PGRepackPrecheck:      func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
				})

				claimed, err := runner.RunOnce(context.Background())
				if err != nil || !claimed {
					t.Fatalf("RunOnce = (%v, %v), want (true, nil)", claimed, err)
				}
				if renewCalls.Load() < 1 {
					t.Fatalf("expected immediate pre-launch RenewLease call, got %d", renewCalls.Load())
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("pg_repack binary MUST NEVER be invoked when pre-launch lease gate rejects")
				}
				if tc.wantComplete {
					if completeCalls.Load() != 1 {
						t.Fatalf("completeCalls = %d, want 1", completeCalls.Load())
					}
					if completeReq.Outcome != tc.wantOutcome || completeReq.ErrorCode != tc.wantErrCode || completeReq.AckedSignalSeq != tc.wantAckSeq {
						t.Fatalf("unexpected completeReq: %+v", completeReq)
					}
				} else if completeCalls.Load() != 0 {
					t.Fatalf("expected 0 complete calls when fenced out, got %d", completeCalls.Load())
				}
			})
		}
	})
}

func TestRunPGRepackJob_PostSwapInterruptionReturnsUnknown(t *testing.T) {
	swapReady := filepath.Join(t.TempDir(), "swap-done")
	script := writeFakePGRepackScript(t, `
echo 'INFO: repacking table "public"."orders"'
echo 'INFO: Swapping tables'
touch "`+swapReady+`"
echo 'INFO: Analyzing table "public"."orders"'
sleep 30
`)
	lease := newLeaseCoordinator(time.Now().UTC().Add(time.Minute), 0, "")
	swapReadySeenCh := make(chan bool, 1)
	go func() {
		swapReadySeen := false
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(swapReady); err == nil {
				swapReadySeen = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		swapReadySeenCh <- swapReadySeen
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
			SignalSeq:      9,
			ControlSignal:  model.SQLExecSignalCancel,
		})
	}()

	res := RunPGRepackJob(context.Background(), baseClaimedPGRepackJob(), PGRepackRunOptions{
		PGRepackBinary:        script,
		WorkDir:               t.TempDir(),
		SignalPollInterval:    30 * time.Millisecond,
		KillGrace:             150 * time.Millisecond,
		AllowInsecureLocalDev: true,
		Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		LeaseState:            lease,
	})
	if !<-swapReadySeenCh {
		t.Fatalf("timed out waiting for swapReady %q before cancel signal", swapReady)
	}
	if res.Outcome != model.SQLExecStatusUnknown || res.ErrorCode != "sql_exec_cancelled" || res.AckedSignalSeq != 9 {
		t.Fatalf("post-swap interruption must return unknown for reconciliation: %+v", res)
	}
}

func TestRunPGRepackJob_ContextExpirySingleGroupSIGTERMThenSIGKILLWithDescendant(t *testing.T) {
	tmp := t.TempDir()
	leaderTermFile := filepath.Join(tmp, "leader-term")
	childTermFile := filepath.Join(tmp, "child-term")
	childPIDFile := filepath.Join(tmp, "child-pid")
	childReadyFile := filepath.Join(tmp, "child-ready")
	readyFile := filepath.Join(tmp, "ready")

	// Leader and descendant both trap SIGTERM using interruptible `sleep & wait`
	// so trap handlers run immediately on SIGTERM, record receipt, and refuse to
	// exit so the single Cmd.Cancel handler MUST deliver SIGTERM first, honor
	// KillGrace, and then SIGKILL the entire process group (-pgid).
	script := writeFakePGRepackScript(t, `
sh -c 'trap "echo CHILD_GOT_TERM > \"`+childTermFile+`\"" TERM; touch "`+childReadyFile+`"; while true; do sleep 10 & wait; done' &
child=$!
echo "$child" > "`+childPIDFile+`"
while [ ! -f "`+childReadyFile+`" ]; do sleep 0.02; done
trap 'echo LEADER_GOT_TERM > "`+leaderTermFile+`"' TERM
echo 'INFO: repacking table "public"."orders"'
touch "`+readyFile+`"
while true; do sleep 10 & wait; done
`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var cancelAt time.Time
	cancelAtCh := make(chan time.Time, 1)
	readySeenCh := make(chan bool, 1)
	go func() {
		readySeen := false
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				readySeen = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		readySeenCh <- readySeen
		if readySeen {
			// Trigger a real context deadline expiry shortly after both traps are armed.
			time.Sleep(50 * time.Millisecond)
		}
		cancelAtCh <- time.Now()
		cancel()
	}()

	res := RunPGRepackJob(ctx, baseClaimedPGRepackJob(), PGRepackRunOptions{
		PGRepackBinary:        script,
		WorkDir:               t.TempDir(),
		SignalPollInterval:    50 * time.Millisecond,
		KillGrace:             250 * time.Millisecond,
		AllowInsecureLocalDev: true,
		Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
	})
	finishedAt := time.Now()
	cancelAt = <-cancelAtCh
	if !<-readySeenCh {
		t.Fatalf("timed out waiting for readyFile %q before cancel", readyFile)
	}
	afterCancel := finishedAt.Sub(cancelAt)

	if res.Outcome != model.SQLExecStatusUnknown {
		t.Fatalf("Outcome = %q, want unknown", res.Outcome)
	}
	if _, err := os.Stat(leaderTermFile); err != nil {
		t.Fatalf("leader never received SIGTERM before SIGKILL (Process.Kill raced Cmd.Cancel?): %v", err)
	}
	if _, err := os.Stat(childTermFile); err != nil {
		t.Fatalf("descendant never received group SIGTERM: %v", err)
	}
	if afterCancel < 200*time.Millisecond {
		t.Fatalf("expected KillGrace (~250ms) honored after context expiry, got %v", afterCancel)
	}

	childPIDBytes, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(childPIDBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(childPIDBytes), err)
	}
	// Wait briefly for OS reaping and verify descendant is dead.
	dead := false
	for i := 0; i < 80; i++ {
		if syscall.Kill(childPID, 0) != nil {
			dead = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("descendant process %d survived process-group teardown", childPID)
	}
}

func TestRunPGRepackJob_DrainsTwoMegabyteSingleLineWithoutBlocking(t *testing.T) {
	t.Parallel()
	t.Run("2MB line followed by normal repack output succeeds swiftly", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `
head -c 2000000 /dev/zero | tr '\000' 'A' >&2
printf '\nINFO: repacking table "public"."orders"\n' >&2
exit 0
`)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		res := RunPGRepackJob(ctx, baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if ctx.Err() != nil {
			t.Fatalf("2MB output blocked until context deadline: %v", ctx.Err())
		}
		if res.Outcome != model.SQLExecStatusSucceeded {
			t.Fatalf("Outcome = %q, want succeeded (summary=%q)", res.Outcome, res.ErrorSummary)
		}
		if res.LogTail == "" || !strings.Contains(res.LogTail, "repacking table") {
			t.Fatalf("expected non-empty bounded LogTail with trailing line, got %q", res.LogTail)
		}
	})

	t.Run("2MB line followed by timeout skip fails cleanly without blocking", func(t *testing.T) {
		t.Parallel()
		script := writeFakePGRepackScript(t, `
head -c 2000000 /dev/zero | tr '\000' 'B' >&2
printf '\nWARNING: timed out, do not cancel conflicting backends\nINFO: Skipping repack public.orders due to timeout\n' >&2
exit 0
`)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		res := RunPGRepackJob(ctx, baseClaimedPGRepackJob(), PGRepackRunOptions{
			PGRepackBinary:        script,
			WorkDir:               t.TempDir(),
			AllowInsecureLocalDev: true,
			Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
		})
		if res.Outcome != model.SQLExecStatusFailed {
			t.Fatalf("Outcome = %q, want failed (summary=%q)", res.Outcome, res.ErrorSummary)
		}
	})
}

func TestProbeBinaryVersion_SanitizedEnvAndExitZeroOnly(t *testing.T) {
	t.Setenv("CONTROLHUB_DDL_RUNNER_TOKEN", "chdr_probe_secret_token_should_never_leak")

	envCheckScript := writeFakePGRepackScript(t, `
if [ -n "${CONTROLHUB_DDL_RUNNER_TOKEN:-}" ]; then
  echo "LEAKED:$CONTROLHUB_DDL_RUNNER_TOKEN"
  exit 0
fi
echo "pg_repack 1.5.3"
exit 0
`)
	got := probeBinaryVersion(envCheckScript, "--version")
	if got != "pg_repack 1.5.3" {
		t.Fatalf("probeBinaryVersion(envCheck) = %q, want %q", got, "pg_repack 1.5.3")
	}

	nonZeroScript := writeFakePGRepackScript(t, `
echo "pg_repack 1.5.3"
exit 1
`)
	if bad := probeBinaryVersion(nonZeroScript, "--version"); bad != "" {
		t.Fatalf("probeBinaryVersion(non-zero exit) = %q, want empty string", bad)
	}
}
