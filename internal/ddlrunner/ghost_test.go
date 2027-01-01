package ddlrunner

import (
	"bufio"
	"context"
	"fmt"
	"net"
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

func TestClientSecurityConstraints(t *testing.T) {
	t.Parallel()
	validToken := "chdr_" + strings.Repeat("a", 64)

	// Plain HTTP must be rejected unless AllowInsecureLocalDev is explicitly true.
	if _, err := NewClient(ClientConfig{
		BaseURL: "http://controlhub.internal:8080",
		Token:   validToken,
	}); err == nil {
		t.Fatal("expected plain http ControlHub URL to be rejected by default")
	}

	// Embedded credentials and query strings must be rejected.
	if _, err := NewClient(ClientConfig{
		BaseURL: "https://user:pass@controlhub.internal",
		Token:   validToken,
	}); err == nil {
		t.Fatal("expected embedded credentials in URL to be rejected")
	}
	if _, err := NewClient(ClientConfig{
		BaseURL: "https://controlhub.internal?foo=bar",
		Token:   validToken,
	}); err == nil {
		t.Fatal("expected query string in URL to be rejected")
	}

	// Non-chdr tokens must be rejected.
	if _, err := NewClient(ClientConfig{
		BaseURL: "https://controlhub.internal",
		Token:   "chmp_" + strings.Repeat("a", 64),
	}); err == nil {
		t.Fatal("expected non-chdr token to be rejected")
	}

	// Redirects must NOT be followed and X-ControlHub-Runner-Image-Digest must be sent.
	var sawAuth, sawDigest string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawDigest = r.Header.Get(model.DDLRunnerImageDigestHeader)
		if r.URL.Path == "/ddl-runner/claim" {
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runnerId":1,"runnerKey":"rk_1","status":"active","lastHeartbeatAt":"2026-12-13T00:00:00Z"}`))
	}))
	defer srv.Close()

	digest := "sha256:" + strings.Repeat("b", 64)
	client, err := NewClient(ClientConfig{
		BaseURL:               srv.URL,
		Token:                 validToken,
		ImageDigest:           digest,
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if _, err := client.Heartbeat(context.Background(), model.DDLRunnerHeartbeatRequest{RunnerVersion: "v1.9.0"}); err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}
	if sawAuth != "Bearer "+validToken {
		t.Fatalf("Authorization = %q, want Bearer chdr_...", sawAuth)
	}
	if sawDigest != digest {
		t.Fatalf("digest header = %q, want %q", sawDigest, digest)
	}
	if _, err := client.Claim(context.Background()); err == nil {
		t.Fatal("expected HTTP 302 redirect on /ddl-runner/claim to fail without following")
	}
}

func TestWriteMyCNFZeroSixHundredAndQuoting(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "priv")
	path, err := WriteMyCNF(dir, "ddl_user", `p#ss"w\ord 1`)
	if err != nil {
		t.Fatalf("WriteMyCNF failed: %v", err)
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
		t.Fatalf("stat file: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf(".my.cnf perm = %o, want 0600", fileInfo.Mode().Perm())
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read .my.cnf: %v", err)
	}
	want := "[client]\nuser=ddl_user\npassword=\"p#ss\\\"w\\\\ord 1\"\n"
	if string(body) != want {
		t.Fatalf(".my.cnf content = %q, want %q", string(body), want)
	}

	// Reject newline injection.
	if _, err := WriteMyCNF(dir, "root", "bad\npassword"); err == nil {
		t.Fatal("expected newline in password to be rejected")
	}
}

func TestBuildGhostArgsClosedAndNoSecrets(t *testing.T) {
	t.Parallel()
	args, err := BuildGhostArgs(GhostArgvInput{
		Host:             "10.0.0.5",
		Port:             3306,
		Database:         "appdb",
		Table:            "orders",
		AlterClause:      "ADD COLUMN note VARCHAR(64)",
		MyCNFPath:        "/tmp/run/.my.cnf",
		SocketPath:       "/tmp/run/gh-ost.sock",
		PostponeFlagPath: "/tmp/run/postpone.flag",
		PanicFlagPath:    "/tmp/run/panic.flag",
		CutoverRequired:  true,
		AllowOnMaster:    false,
		ChunkSize:        500,
		MaxLagMillis:     1500,
		CriticalLoad:     "Threads_running=40",
	})
	if err != nil {
		t.Fatalf("BuildGhostArgs failed: %v", err)
	}

	for _, a := range args {
		lower := strings.ToLower(a)
		if strings.Contains(lower, "password") || strings.Contains(lower, "sh -c") || a == "-c" {
			t.Fatalf("forbidden secret or shell arg found in gh-ost argv: %q", a)
		}
	}
	for _, must := range []string{
		"--conf=/tmp/run/.my.cnf",
		"--host=10.0.0.5",
		"--port=3306",
		"--assume-master-host=10.0.0.5:3306",
		"--database=appdb",
		"--table=orders",
		"--alter=ADD COLUMN note VARCHAR(64)",
		"--execute",
		"--serve-socket-file=/tmp/run/gh-ost.sock",
		"--panic-flag-file=/tmp/run/panic.flag",
		"--postpone-cut-over-flag-file=/tmp/run/postpone.flag",
		"--chunk-size=500",
		"--max-lag-millis=1500",
		"--critical-load=Threads_running=40",
		"--initially-drop-old-table=false",
		"--initially-drop-ghost-table=false",
		"--initially-drop-socket-file",
	} {
		if !slices.Contains(args, must) {
			t.Fatalf("missing required gh-ost arg %q in %v", must, args)
		}
	}
	if slices.Contains(args, "--allow-on-master") {
		t.Fatalf("--allow-on-master must NOT be present when AllowOnMaster is false")
	}

	// Verify AllowOnMaster=true adds --allow-on-master and CutoverRequired=false omits postpone flag.
	args2, err := BuildGhostArgs(GhostArgvInput{
		Host:            "10.0.0.5",
		Port:            3306,
		Database:        "appdb",
		Table:           "orders",
		AlterClause:     "ADD COLUMN note VARCHAR(64)",
		MyCNFPath:       "/tmp/run/.my.cnf",
		SocketPath:      "/tmp/run/gh-ost.sock",
		PanicFlagPath:   "/tmp/run/panic.flag",
		CutoverRequired: false,
		AllowOnMaster:   true,
	})
	if err != nil {
		t.Fatalf("BuildGhostArgs(allowOnMaster) failed: %v", err)
	}
	if !slices.Contains(args2, "--allow-on-master") {
		t.Fatalf("expected --allow-on-master in %v", args2)
	}
	for _, a := range args2 {
		if strings.HasPrefix(a, "--postpone-cut-over-flag-file=") {
			t.Fatalf("unexpected postpone flag when CutoverRequired=false: %q", a)
		}
	}

	// CutoverRequired=true without PostponeFlagPath must fail closed.
	if _, err := BuildGhostArgs(GhostArgvInput{
		Host:            "10.0.0.5",
		Port:            3306,
		Database:        "appdb",
		Table:           "orders",
		AlterClause:     "ADD COLUMN note VARCHAR(64)",
		MyCNFPath:       "/tmp/run/.my.cnf",
		SocketPath:      "/tmp/run/gh-ost.sock",
		PanicFlagPath:   "/tmp/run/panic.flag",
		CutoverRequired: true,
	}); err == nil {
		t.Fatal("expected error when CutoverRequired=true and PostponeFlagPath is empty")
	}
}

func TestGhostSocketClientRealUnixSocket(t *testing.T) {
	t.Parallel()
	// P2 #16: Use short /tmp dir so macOS 104-byte sun_path limit never overflows under default TMPDIR.
	sockDir, err := os.MkdirTemp("/tmp", "ch-ghost-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "g.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	var received []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			cmd := strings.TrimSpace(line)
			received = append(received, cmd)
			if cmd == "status" {
				_, _ = conn.Write([]byte("# Migrating `appdb`.`orders`; Ghost table is `appdb`.`_orders_gho`\nCopy: 1000/1000 100.0%; Lag: 0.25s, State: postponing cut-over; Chunk size: 500; Max lag: 1500ms\n"))
			} else {
				_, _ = conn.Write([]byte("ok\n"))
			}
			_ = conn.Close()
		}
	}()

	client := NewGhostSocketClient(sockPath)
	ctx := context.Background()

	st, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if !st.HasPercent || st.PercentDone != 100.0 || !st.PostponingCutOver || st.LagMillis != 250 || st.ChunkSize != 500 || st.MaxLagMillis != 1500 {
		t.Fatalf("unexpected GhostStatus: %+v", st)
	}
	if err := client.Throttle(ctx); err != nil {
		t.Fatalf("Throttle failed: %v", err)
	}
	if err := client.NoThrottle(ctx); err != nil {
		t.Fatalf("NoThrottle failed: %v", err)
	}
	if err := client.SetChunkSize(ctx, 250); err != nil {
		t.Fatalf("SetChunkSize failed: %v", err)
	}
	if err := client.SetMaxLagMillis(ctx, 900); err != nil {
		t.Fatalf("SetMaxLagMillis failed: %v", err)
	}
	if err := client.Panic(ctx); err != nil {
		t.Fatalf("Panic failed: %v", err)
	}
	_ = ln.Close()
	<-done

	want := []string{"status", "throttle", "no-throttle", "chunk-size=250", "max-lag-millis=900", "panic"}
	if !slices.Equal(received, want) {
		t.Fatalf("received socket commands = %v, want %v", received, want)
	}
}

// TestFakeGhostHelperProcess is invoked as a subprocess by TestRunGhostJobPostponeFlagInvariants.
// It simulates gh-ost v1.1.11's Unix socket, --postpone-cut-over-flag-file, and --panic-flag-file.
func TestFakeGhostHelperProcess(t *testing.T) {
	if os.Getenv("CONTROLHUB_FAKE_GHOST_HELPER") != "1" {
		return
	}
	mode := os.Getenv("CONTROLHUB_FAKE_GHOST_MODE")
	var sockPath, postponePath, panicPath string
	for _, arg := range os.Args {
		switch {
		case strings.HasPrefix(arg, "--serve-socket-file="):
			sockPath = strings.TrimPrefix(arg, "--serve-socket-file=")
		case strings.HasPrefix(arg, "--postpone-cut-over-flag-file="):
			postponePath = strings.TrimPrefix(arg, "--postpone-cut-over-flag-file=")
		case strings.HasPrefix(arg, "--panic-flag-file="):
			panicPath = strings.TrimPrefix(arg, "--panic-flag-file=")
		}
	}
	if sockPath == "" {
		os.Exit(2)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer func() { _ = ln.Close() }()

	panicked := make(chan struct{}, 1)
	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			cmd := strings.TrimSpace(line)
			switch cmd {
			case "status":
				_, _ = conn.Write([]byte("Copy: 100/100 100.0%; Lag: 0.05s, State: postponing cut-over; Chunk size: 500\n"))
			case "panic":
				_, _ = conn.Write([]byte("panicking\n"))
				select {
				case panicked <- struct{}{}:
				default:
				}
			default:
				_, _ = conn.Write([]byte("ok\n"))
			}
			_ = conn.Close()
		}
	}()

	if mode == "crash_before_cutover" {
		time.Sleep(120 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "Duplicate entry 'PII_ROW_SENTINEL_999' for key 'uk_email'")
		os.Exit(1)
	}

	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-panicked:
			fmt.Fprintln(os.Stderr, "panic received via socket")
			os.Exit(1)
		default:
		}
		if panicPath != "" {
			if _, err := os.Stat(panicPath); err == nil {
				fmt.Fprintln(os.Stderr, "panic flag detected")
				os.Exit(1)
			}
		}
		if postponePath != "" {
			if _, err := os.Stat(postponePath); os.IsNotExist(err) {
				// Cut-over flag removed by authorized ControlHub approve_cutover!
				os.Exit(0)
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	os.Exit(3)
}

func makeFakeGhostWrapperScript(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-gh-ost")
	body := fmt.Sprintf("#!/bin/sh\nexport CONTROLHUB_FAKE_GHOST_HELPER=1\nexport CONTROLHUB_FAKE_GHOST_MODE=%s\nexec %q -test.run=^TestFakeGhostHelperProcess$ -- \"$@\"\n", mode, exe)
	if err := os.WriteFile(scriptPath, []byte(body), 0o700); err != nil {
		t.Fatalf("write fake-gh-ost wrapper: %v", err)
	}
	return scriptPath
}

func baseGhostClaimedJob(execKey string) model.DDLRunnerClaimedJob {
	return model.DDLRunnerClaimedJob{
		Claimed:               true,
		JobKind:               model.DDLRunnerJobKindMySQLGhost,
		ExecutionID:           42,
		ExecutionKey:          execKey,
		TargetEnvironmentTier: "production",
		Engine:                model.DBExecEngineMySQL,
		DatabaseName:          "appdb",
		TableName:             "orders",
		TargetHost:            "127.0.0.1",
		TargetPort:            3306,
		TargetDSN:             "ddluser:secretpass@tcp(127.0.0.1:3306)/appdb",
		Step: &model.SQLExecPlanStep{
			Ordinal:          1,
			Kind:             model.SQLExecModeMySQLGhost,
			DatabaseName:     "appdb",
			TableName:        "orders",
			GhostAlterClause: "ADD COLUMN note VARCHAR(64)",
			RenderedSQL:      "ALTER TABLE `appdb`.`orders` ADD COLUMN note VARCHAR(64)",
		},
		Bounds: &model.SQLExecPlanBounds{
			BatchSize:       500,
			MaxLagMs:        1500,
			CutoverRequired: true,
			AllowOnMaster:   true,
			CriticalLoad:    "Threads_running=40",
		},
	}
}

func TestRunGhostJobPostponeFlagInvariants(t *testing.T) {
	t.Parallel()
	noopPrecheck := func(context.Context, model.DDLRunnerClaimedJob) error { return nil }
	normalGhostBin := makeFakeGhostWrapperScript(t, "normal")

	t.Run("freeze blocks cutover until freeze clears then succeeds", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		lease := newLeaseCoordinator(time.Now().UTC().Add(2*time.Minute), 0, "")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		doneCh := make(chan GhostRunResult, 1)
		go func() {
			doneCh <- RunGhostJob(ctx, baseGhostClaimedJob("exec_freeze"), GhostRunOptions{
				GhOstBinary:        normalGhostBin,
				WorkDir:            workDir,
				SocketPollInterval: 40 * time.Millisecond,
				KillGrace:          150 * time.Millisecond,
				Precheck:           noopPrecheck,
				LeaseState:         lease,
			})
		}()

		// Wait until gh-ost reports awaiting_cutover.
		waitDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(waitDeadline) {
			if lease.BuildLeaseRequest("tok", 1).Status == model.SQLExecStatusAwaitingCutover {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if got := lease.BuildLeaseRequest("tok", 1).Status; got != model.SQLExecStatusAwaitingCutover {
			cancel()
			<-doneCh
			t.Fatalf("status = %q, want awaiting_cutover", got)
		}

		// Deliver approve_cutover while freezeActive == true -> MUST NOT remove postpone flag!
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			Renewed:        true,
			LeaseExpiresAt: time.Now().UTC().Add(2 * time.Minute),
			SignalSeq:      1,
			ControlSignal:  model.SQLExecSignalApproveCutover,
			FreezeActive:   true,
		})
		select {
		case r := <-doneCh:
			t.Fatalf("gh-ost cut over despite active freeze! result=%+v", r)
		case <-time.After(200 * time.Millisecond):
		}

		// Clear freeze -> flag file removed -> succeeds!
		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			Renewed:        true,
			LeaseExpiresAt: time.Now().UTC().Add(2 * time.Minute),
			SignalSeq:      1,
			ControlSignal:  model.SQLExecSignalApproveCutover,
			FreezeActive:   false,
		})
		res := <-doneCh
		if res.Outcome != model.SQLExecStatusSucceeded || !res.CutoverApproved {
			t.Fatalf("unexpected result after cutover approval: %+v", res)
		}
		if _, err := os.Stat(res.PostponeFlagPath); !os.IsNotExist(err) {
			t.Fatalf("expected postpone flag removed after approved cutover, stat err=%v", err)
		}
	})

	t.Run("lease loss preserves postpone flag and returns unknown with orphan guidance", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		lease := newLeaseCoordinator(time.Now().UTC().Add(2*time.Minute), 0, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		doneCh := make(chan GhostRunResult, 1)
		go func() {
			doneCh <- RunGhostJob(ctx, baseGhostClaimedJob("exec_leaseloss"), GhostRunOptions{
				GhOstBinary:        normalGhostBin,
				WorkDir:            workDir,
				SocketPollInterval: 40 * time.Millisecond,
				KillGrace:          150 * time.Millisecond,
				Precheck:           noopPrecheck,
				LeaseState:         lease,
			})
		}()

		waitDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(waitDeadline) {
			if lease.BuildLeaseRequest("tok", 1).Status == model.SQLExecStatusAwaitingCutover {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if got := lease.BuildLeaseRequest("tok", 1).Status; got != model.SQLExecStatusAwaitingCutover {
			cancel()
			<-doneCh
			t.Fatalf("status = %q, want awaiting_cutover", got)
		}

		// Simulate lease loss + split-brain context cancellation.
		lease.MarkLeaseLost()
		cancel()

		res := <-doneCh
		if res.Outcome != model.SQLExecStatusUnknown {
			t.Fatalf("outcome = %q, want unknown", res.Outcome)
		}
		if res.OrphanGuidance == nil || res.OrphanGuidance.GhostTable != "_orders_gho" || res.OrphanGuidance.ChangelogTable != "_orders_ghc" {
			t.Fatalf("missing sanitized orphan guidance: %+v", res.OrphanGuidance)
		}
		// CRITICAL INVARIANT: postpone flag file MUST remain intact on disk!
		if _, err := os.Stat(res.PostponeFlagPath); err != nil {
			t.Fatalf("CRITICAL VIOLATION: postpone flag file was deleted on lease loss: %v", err)
		}
		// Credentials (.my.cnf) MUST be deleted!
		cnfPath := filepath.Join(filepath.Dir(res.PostponeFlagPath), ".my.cnf")
		if _, err := os.Stat(cnfPath); !os.IsNotExist(err) {
			t.Fatalf("expected .my.cnf credentials deleted, stat err=%v", err)
		}
	})

	t.Run("cancel preserves postpone flag and returns cancelled", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		lease := newLeaseCoordinator(time.Now().UTC().Add(2*time.Minute), 0, "")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		doneCh := make(chan GhostRunResult, 1)
		go func() {
			doneCh <- RunGhostJob(ctx, baseGhostClaimedJob("exec_cancel"), GhostRunOptions{
				GhOstBinary:        normalGhostBin,
				WorkDir:            workDir,
				SocketPollInterval: 40 * time.Millisecond,
				KillGrace:          150 * time.Millisecond,
				Precheck:           noopPrecheck,
				LeaseState:         lease,
			})
		}()

		waitDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(waitDeadline) {
			if lease.BuildLeaseRequest("tok", 1).Status == model.SQLExecStatusAwaitingCutover {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if got := lease.BuildLeaseRequest("tok", 1).Status; got != model.SQLExecStatusAwaitingCutover {
			cancel()
			<-doneCh
			t.Fatalf("status = %q, want awaiting_cutover", got)
		}

		lease.ApplyLeaseResponse(model.DDLRunnerLeaseResponse{
			Renewed:        true,
			LeaseExpiresAt: time.Now().UTC().Add(2 * time.Minute),
			SignalSeq:      2,
			ControlSignal:  model.SQLExecSignalCancel,
		})

		res := <-doneCh
		if res.Outcome != model.SQLExecStatusCancelled {
			t.Fatalf("outcome = %q, want cancelled", res.Outcome)
		}
		if _, err := os.Stat(res.PostponeFlagPath); err != nil {
			t.Fatalf("CRITICAL VIOLATION: postpone flag file was deleted on cancel: %v", err)
		}
	})

	t.Run("crash before cutover preserves postpone flag and returns failed with orphan guidance", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		lease := newLeaseCoordinator(time.Now().UTC().Add(2*time.Minute), 0, "")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		res := RunGhostJob(ctx, baseGhostClaimedJob("exec_crash"), GhostRunOptions{
			GhOstBinary:        makeFakeGhostWrapperScript(t, "crash_before_cutover"),
			WorkDir:            workDir,
			SocketPollInterval: 40 * time.Millisecond,
			KillGrace:          150 * time.Millisecond,
			Precheck:           noopPrecheck,
			LeaseState:         lease,
		})
		if res.Outcome != model.SQLExecStatusFailed {
			t.Fatalf("outcome = %q, want failed", res.Outcome)
		}
		// P1 #11: Raw subprocess stderr PII MUST NEVER appear in ErrorSummary!
		if strings.Contains(res.ErrorSummary, "PII_ROW_SENTINEL_999") {
			t.Fatalf("SECURITY VIOLATION: raw stderr PII leaked into ErrorSummary: %q", res.ErrorSummary)
		}
		if res.OrphanGuidance == nil || res.OrphanGuidance.GhostTable != "_orders_gho" {
			t.Fatalf("expected orphan guidance on failure, got %+v", res.OrphanGuidance)
		}
		if _, err := os.Stat(res.PostponeFlagPath); err != nil {
			t.Fatalf("CRITICAL VIOLATION: postpone flag file was deleted on error: %v", err)
		}
	})
}

type hangingRenewClient struct {
	job       model.DDLRunnerClaimedJob
	claimed   bool
	blockCh   chan struct{}
	completed bool
}

func (c *hangingRenewClient) Heartbeat(context.Context, model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error) {
	return model.DDLRunnerHeartbeatResponse{}, nil
}

func (c *hangingRenewClient) Claim(context.Context) (model.DDLRunnerClaimedJob, error) {
	if c.claimed {
		return model.DDLRunnerClaimedJob{Claimed: false}, nil
	}
	c.claimed = true
	return c.job, nil
}

func (c *hangingRenewClient) RenewLease(ctx context.Context, _ uint64, _ model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error) {
	select {
	case <-ctx.Done():
		return model.DDLRunnerLeaseResponse{}, ctx.Err()
	case <-c.blockCh:
		return model.DDLRunnerLeaseResponse{}, nil
	}
}

func (c *hangingRenewClient) Complete(_ context.Context, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	c.completed = true
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: req.Outcome}, nil
}

func TestRunnerLeaseWatchdogCancelsEvenWhenRenewHangs(t *testing.T) {
	workDir := t.TempDir()
	job := baseGhostClaimedJob("exec_hang")
	job.LeaseToken = "tok-hang"
	job.AttemptEpoch = 1

	client := &hangingRenewClient{job: job, blockCh: make(chan struct{})}
	defer close(client.blockCh)

	r := NewRunner(client, RunnerConfig{
		GhOstBinary:        makeFakeGhostWrapperScript(t, "normal"),
		WorkDir:            workDir,
		LeaseRenewInterval: 50 * time.Millisecond,
		LeaseSafetyMargin:  200 * time.Millisecond,
		SocketPollInterval: 30 * time.Millisecond,
		GhostPrecheck:      func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
	})

	// Set lease expiry after NewRunner's binary version probes complete so
	// subprocess probe latency never consumes the watchdog window before RunOnce.
	exp := time.Now().UTC().Add(500 * time.Millisecond)
	client.job.LeaseExpiresAt = &exp

	start := time.Now()
	claimed, err := r.RunOnce(context.Background())
	elapsed := time.Since(start)
	if err != nil || !claimed {
		t.Fatalf("RunOnce claimed=%v err=%v", claimed, err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("watchdog did not cancel promptly on hung RenewLease (elapsed=%v)", elapsed)
	}
	// CRITICAL INVARIANT: postpone flag preserved on watchdog lease expiry!
	matches, _ := filepath.Glob(filepath.Join(workDir, "chdr-*", "postpone-cutover.flag"))
	if len(matches) != 1 {
		t.Fatalf("expected postpone-cutover.flag preserved after watchdog lease loss, got %v", matches)
	}
}

func TestBuildGhostArgs_SSLCAFile(t *testing.T) {
	t.Parallel()
	base := func(tlsCfg, sslCA string) GhostArgvInput {
		return GhostArgvInput{
			Host:            "10.0.0.5",
			Port:            3306,
			Database:        "appdb",
			Table:           "orders",
			AlterClause:     "ADD COLUMN note VARCHAR(64)",
			MyCNFPath:       "/tmp/run/.my.cnf",
			SocketPath:      "/tmp/run/gh-ost.sock",
			PanicFlagPath:   "/tmp/run/panic.flag",
			CutoverRequired: false,
			TLSConfig:       tlsCfg,
			SSLCAFile:       sslCA,
		}
	}

	const caPath = "/etc/ssl/custom-ca.pem"
	for _, mode := range []string{"true", "verify-ca", "verify_ca", "verify-identity", "verify_identity", "preferred"} {
		args, err := BuildGhostArgs(base(mode, caPath))
		if err != nil {
			t.Fatalf("BuildGhostArgs(tls=%q, sslCA) failed: %v", mode, err)
		}
		if !slices.Contains(args, "--ssl") || !slices.Contains(args, "--ssl-ca="+caPath) {
			t.Fatalf("tls=%q: expected --ssl and --ssl-ca=%s in %v", mode, caPath, args)
		}
	}

	// Verified TLS with empty SSLCAFile must emit --ssl without --ssl-ca.
	argsNoCA, err := BuildGhostArgs(base("true", ""))
	if err != nil {
		t.Fatalf("BuildGhostArgs(tls=true, empty ca) failed: %v", err)
	}
	if !slices.Contains(argsNoCA, "--ssl") {
		t.Fatalf("expected --ssl in %v", argsNoCA)
	}
	for _, a := range argsNoCA {
		if strings.HasPrefix(a, "--ssl-ca=") {
			t.Fatalf("unexpected --ssl-ca flag when SSLCAFile is empty: %q", a)
		}
	}

	// Disabled or skip-verify TLS modes must NOT append --ssl-ca.
	for _, mode := range []string{"", "false", "skip-verify"} {
		args, err := BuildGhostArgs(base(mode, caPath))
		if err != nil {
			t.Fatalf("BuildGhostArgs(tls=%q, sslCA) failed: %v", mode, err)
		}
		for _, a := range args {
			if strings.HasPrefix(a, "--ssl-ca=") {
				t.Fatalf("tls=%q: must not emit --ssl-ca, got %v", mode, args)
			}
		}
		if mode == "skip-verify" && (!slices.Contains(args, "--ssl") || !slices.Contains(args, "--ssl-allow-insecure")) {
			t.Fatalf("tls=skip-verify: expected --ssl and --ssl-allow-insecure, got %v", args)
		}
	}

	// Control characters in SSLCAFile must fail closed.
	for _, badCA := range []string{
		"/etc/ssl/custom-ca.pem\n--evil",
		"/etc/ssl/custom-ca.pem\r--evil",
		"/etc/ssl/custom-ca.pem\x00",
	} {
		if _, err := BuildGhostArgs(base("true", badCA)); err == nil {
			t.Fatalf("expected control char SSLCAFile %q to be rejected", badCA)
		}
	}
}

func TestRunGhostJob_SubprocessEnvStripsRunnerToken(t *testing.T) {
	syntheticToken := "chdr_" + strings.Repeat("9", 64)
	t.Setenv("CONTROLHUB_DDL_RUNNER_TOKEN", syntheticToken)
	t.Setenv("MYSQL_PWD", "synthetic-mysql-pwd")
	t.Setenv("PGPASSWORD", "synthetic-pg-pwd")

	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, "ghost.env")
	argsFile := filepath.Join(tmpDir, "ghost.args")
	fakeBin := filepath.Join(tmpDir, "fake-gh-ost-env")
	script := fmt.Sprintf("#!/bin/sh\nenv > %q\nprintf '%%s\\n' \"$@\" > %q\nexit 0\n", envFile, argsFile)
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake gh-ost script: %v", err)
	}

	job := baseGhostClaimedJob("exec_env_strip")
	job.TargetEnvironmentTier = "staging"
	job.TargetDSN = "ddluser:secretpass@tcp(127.0.0.1:3306)/appdb?tls=true"
	job.Bounds.CutoverRequired = false

	const caPath = "/etc/ssl/custom-ca.pem"
	res := RunGhostJob(context.Background(), job, GhostRunOptions{
		GhOstBinary:           fakeBin,
		WorkDir:               tmpDir,
		SSLCAFile:             caPath,
		AllowInsecureLocalDev: true,
		Precheck:              func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
	})
	if res.Outcome != model.SQLExecStatusSucceeded {
		t.Fatalf("RunGhostJob outcome = %q (err=%s: %s), want succeeded", res.Outcome, res.ErrorCode, res.ErrorSummary)
	}

	envBytes, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read captured child env: %v", err)
	}
	envText := string(envBytes)
	for _, forbidden := range []string{
		"CONTROLHUB_DDL_RUNNER_TOKEN",
		syntheticToken,
		"MYSQL_PWD",
		"synthetic-mysql-pwd",
		"PGPASSWORD",
		"synthetic-pg-pwd",
	} {
		if strings.Contains(envText, forbidden) {
			t.Fatalf("SECURITY VIOLATION: gh-ost child env leaked %q:\n%s", forbidden, envText)
		}
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured child args: %v", err)
	}
	if !strings.Contains(string(argsBytes), "--ssl-ca="+caPath) {
		t.Fatalf("expected --ssl-ca=%s in gh-ost argv, got:\n%s", caPath, string(argsBytes))
	}

	// Also verify Runner.RunOnce threads RunnerConfig.SSLCAFile into RunGhostJob.
	runnerArgsFile := filepath.Join(tmpDir, "runner-ghost.args")
	runnerFakeBin := filepath.Join(tmpDir, "fake-gh-ost-runner")
	runnerScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '1.1.11'; exit 0; fi\nprintf '%%s\\n' \"$@\" > %q\nexit 0\n", runnerArgsFile)
	if err := os.WriteFile(runnerFakeBin, []byte(runnerScript), 0o700); err != nil {
		t.Fatalf("write runner fake gh-ost script: %v", err)
	}
	runnerJob := baseGhostClaimedJob("exec_runner_sslca")
	runnerJob.TargetEnvironmentTier = "staging"
	runnerJob.TargetDSN = "ddluser:secretpass@tcp(127.0.0.1:3306)/appdb?tls=true"
	runnerJob.Bounds.CutoverRequired = false
	runnerJob.LeaseToken = "tok-sslca"
	runnerJob.AttemptEpoch = 1
	exp := time.Now().UTC().Add(2 * time.Minute)
	runnerJob.LeaseExpiresAt = &exp

	client := &hangingRenewClient{job: runnerJob, blockCh: make(chan struct{})}
	defer close(client.blockCh)
	r := NewRunner(client, RunnerConfig{
		GhOstBinary:           runnerFakeBin,
		BinlogvizBinary:       filepath.Join(tmpDir, "no-bv"),
		MySQLBinary:           filepath.Join(tmpDir, "no-mysql"),
		PGRepackBinary:        filepath.Join(tmpDir, "no-pgrepack"),
		WorkDir:               tmpDir,
		SSLCAFile:             caPath,
		LeaseRenewInterval:    30 * time.Second,
		AllowInsecureLocalDev: true,
		GhostPrecheck:         func(context.Context, model.DDLRunnerClaimedJob) error { return nil },
	})
	claimed, err := r.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("Runner.RunOnce claimed=%v err=%v", claimed, err)
	}
	if !client.completed {
		t.Fatal("expected Runner.RunOnce to report job completion")
	}
	runnerArgsBytes, err := os.ReadFile(runnerArgsFile)
	if err != nil {
		t.Fatalf("read runner gh-ost args: %v", err)
	}
	if !strings.Contains(string(runnerArgsBytes), "--ssl-ca="+caPath) {
		t.Fatalf("Runner did not thread SSLCAFile into gh-ost argv:\n%s", string(runnerArgsBytes))
	}
}
