//go:build unix

package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStdioRPCProcessGroupCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "grandchild.pid")

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestProcGroupHelperProcess$", "--", pidFile},
		Dir:           tmpDir,
		Env:           append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1"),
		ShutdownGrace: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}

	// Wait for helper to spawn grandchild and report its PID via RPC.
	var resp struct {
		GrandchildPID int `json:"grandchildPid"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, "spawn_grandchild", map[string]any{}, &resp); err != nil {
		_ = rpc.Close(context.Background())
		t.Fatalf("spawn_grandchild RPC: %v", err)
	}
	if resp.GrandchildPID <= 0 {
		_ = rpc.Close(context.Background())
		t.Fatalf("invalid grandchild pid: %d", resp.GrandchildPID)
	}

	// Verify grandchild is alive before Close().
	if err := syscall.Kill(resp.GrandchildPID, 0); err != nil {
		_ = rpc.Close(context.Background())
		t.Fatalf("expected grandchild pid %d to be alive before Close: %v", resp.GrandchildPID, err)
	}

	if err := rpc.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Grandchild in the child's process group must also be gone (no orphan controlhub-mcp!).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(resp.GrandchildPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(resp.GrandchildPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process group termination", resp.GrandchildPID)
}

func TestStdioRPCBlockedStdinPipeDuringClose(t *testing.T) {
	tmpDir := t.TempDir()
	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestProcGroupHelperProcess$"},
		Dir:           tmpDir,
		Env:           append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1", "GO_WANT_STALLED_STDIN=1"),
		ShutdownGrace: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}

	// Saturate the OS stdin pipe buffer AND outbound frame queue while the child
	// deliberately never reads stdin.
	bigPayload := map[string]any{"blob": strings.Repeat("X", 64*1024)}
	enqueued := 0
	for i := 0; i < 128; i++ {
		callCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		err := rpc.writeJSON(callCtx, map[string]any{"jsonrpc": "2.0", "method": "stall", "params": bigPayload})
		cancel()
		if err != nil {
			break
		}
		enqueued++
	}
	if enqueued == 0 {
		_ = rpc.Close(context.Background())
		t.Fatal("expected at least one frame to enter outbound pipeline")
	}

	// Start a concurrent Call whose enqueue blocks on the full queue/pipe, then
	// verify Close() unblocks BOTH the blocked writer AND the blocked Call promptly.
	callErrCh := make(chan error, 1)
	go func() {
		callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		callErrCh <- rpc.Call(callCtx, "blocked_call", bigPayload, nil)
	}()

	time.Sleep(30 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- rpc.Close(context.Background())
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close() deadlocked while stdin pipe was blocked")
	}

	select {
	case callErr := <-callErrCh:
		if callErr == nil {
			t.Fatal("expected blocked Call to fail on Close()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Call did not unblock after Close()")
	}
}

func TestStdioRPCKillsStubbornGrandchildEvenWhenLeaderExitsEarly(t *testing.T) {
	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "stubborn.pid")

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestProcGroupHelperProcess$", "--", pidFile},
		Dir:           tmpDir,
		Env:           append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1", "GO_WANT_STUBBORN_GRANDCHILD=1"),
		ShutdownGrace: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}

	var resp struct {
		GrandchildPID int `json:"grandchildPid"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, "spawn_grandchild", map[string]any{}, &resp); err != nil {
		_ = rpc.Close(context.Background())
		t.Fatalf("spawn_grandchild RPC: %v", err)
	}
	if resp.GrandchildPID <= 0 {
		_ = rpc.Close(context.Background())
		t.Fatalf("invalid grandchild pid: %d", resp.GrandchildPID)
	}

	// Leader exits on SIGTERM while grandchild ignores SIGTERM; teardown MUST
	// keep leader unreaped until SIGKILL wipes out -pgid so zero orphans survive!
	if err := rpc.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(resp.GrandchildPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(resp.GrandchildPID, syscall.SIGKILL)
	t.Fatalf("SIGTERM-ignoring grandchild pid %d survived process group teardown after leader exit", resp.GrandchildPID)
}

func TestStdioRPCDetectsUnexpectedLeaderExitWhileGrandchildHoldsStdoutOpen(t *testing.T) {
	if !leaderExitWatcherAvailable {
		t.Skip("platform does not support non-reaping leader-exit watcher")
	}
	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "holder.pid")
	exitCh := make(chan error, 1)

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestProcGroupHelperProcess$", "--", pidFile},
		Dir:           tmpDir,
		Env:           append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1", "GO_WANT_STDOUT_HOLDER_GRANDCHILD=1"),
		ShutdownGrace: 150 * time.Millisecond,
		OnExit: func(err error) {
			exitCh <- err
		},
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}
	defer rpc.Close(context.Background())

	var resp struct {
		GrandchildPID int `json:"grandchildPid"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, "spawn_grandchild", map[string]any{}, &resp); err != nil {
		t.Fatalf("spawn_grandchild RPC: %v", err)
	}
	if resp.GrandchildPID <= 0 {
		t.Fatalf("invalid grandchild pid: %d", resp.GrandchildPID)
	}

	// Leader exits right after replying while its grandchild keeps stdout & stderr
	// open forever. Independent non-reaping leader exit watch MUST detect the
	// leader exit, kill the grandchild via -pgid, reap the leader, and fire OnExit!
	select {
	case exitErr := <-exitCh:
		if exitErr == nil {
			t.Fatal("expected non-nil OnExit error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for independent leader-exit detection while grandchild held stdout open")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(resp.GrandchildPID, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(resp.GrandchildPID, syscall.SIGKILL)
	t.Fatalf("stdout-holding grandchild pid %d survived leader-exit teardown", resp.GrandchildPID)
}

func TestHashFileSHA256AndResolveMCPRejectFIFOWithoutBlocking(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "controlhub-mcp-fifo")
	if err := exec.Command("mkfifo", "-m", "0755", fifoPath).Run(); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}

	// Opening a FIFO without a writer would block indefinitely; hashFileSHA256
	// and ResolveMCPConfigWithEnv MUST reject non-regular files via os.Stat BEFORE os.Open!
	done := make(chan error, 1)
	go func() {
		_, err := hashFileSHA256(fifoPath)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected hashFileSHA256 to reject FIFO")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("hashFileSHA256 blocked opening a FIFO instead of rejecting non-regular file before open")
	}

	// Direct nonblocking openFileForHashing(fifoPath) MUST also return
	// immediately without blocking (protecting against TOCTOU swap after Stat).
	nonblockDone := make(chan error, 1)
	go func() {
		f, oErr := openFileForHashing(fifoPath)
		if oErr != nil {
			nonblockDone <- oErr
			return
		}
		info, sErr := f.Stat()
		_ = f.Close()
		if sErr != nil {
			nonblockDone <- sErr
			return
		}
		if info.Mode().IsRegular() {
			nonblockDone <- errors.New("FIFO unexpectedly reported as regular file")
			return
		}
		nonblockDone <- nil
	}()
	select {
	case err := <-nonblockDone:
		if err != nil {
			t.Fatalf("openFileForHashing(fifo): %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("openFileForHashing blocked opening a FIFO without O_NONBLOCK")
	}

	resolveDone := make(chan bool, 1)
	go func() {
		_, ok, _ := ResolveMCPConfigWithEnv(fifoPath, "https://controlhub.internal", "chmp_fifo_test", false)
		resolveDone <- ok
	}()
	select {
	case ok := <-resolveDone:
		if ok {
			t.Fatal("expected ResolveMCPConfigWithEnv to reject FIFO")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("ResolveMCPConfigWithEnv blocked on FIFO")
	}
}

func TestRunCapabilityProbeFallbackCleansUpDescendantsBeforeReap(t *testing.T) {
	fallbackWatcher := func(int) (<-chan bool, func(), bool) {
		return nil, func() {}, false
	}

	// 1. Healthy probe that prints capabilities, closes stdout, performs 150ms
	//    of post-stdout cleanup, and exits 0 MUST succeed (no premature 25ms
	//    SIGTERM cliff!).
	t.Run("healthy_post_stdout_cleanup_succeeds", func(t *testing.T) {
		scriptPath := filepath.Join(t.TempDir(), "slow-cleanup-probe.sh")
		script := "#!/bin/sh\nprintf '{\"supportsAllowedTools\":true}\\n'\nexec 1>&-\nsleep 0.15\nexit 0\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := runCapabilityProbeWithWatcher(ctx, scriptPath, os.Environ(), 4<<10, fallbackWatcher)
		if err != nil {
			t.Fatalf("healthy post-stdout cleanup probe failed on fallback path: %v", err)
		}
		if !strings.Contains(string(out), `"supportsAllowedTools":true`) {
			t.Fatalf("unexpected probe output: %q", string(out))
		}
	})

	// 2. Rogue descendant that closes stdout AND ExtraFiles sentinel fd 3 (3>&-)
	//    MUST still be terminated via -pgid cleanup BEFORE returning!
	t.Run("fd_closing_descendant_killed_before_reap", func(t *testing.T) {
		tmpDir := t.TempDir()
		pidFile := filepath.Join(tmpDir, "probe_descendant_closed.pid")
		scriptPath := filepath.Join(tmpDir, "fake-mcp-probe-closed.sh")
		script := fmt.Sprintf("#!/bin/sh\nsleep 30 >/dev/null 2>&1 </dev/null 3>&- &\necho $! > %q\nprintf '{\"supportsAllowedTools\":true}\\n'\nexit 0\n", pidFile)
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := runCapabilityProbeWithWatcher(ctx, scriptPath, os.Environ(), 4<<10, fallbackWatcher)
		if err != nil {
			t.Fatalf("runCapabilityProbeWithWatcher fallback: %v", err)
		}
		if !strings.Contains(string(out), `"supportsAllowedTools":true`) {
			t.Fatalf("unexpected probe output: %q", string(out))
		}
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read descendant pid file: %v", err)
		}
		descPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || descPID <= 0 {
			t.Fatalf("invalid descendant pid %q: %v", string(rawPID), err)
		}
		// Allow brief time for init/launchd to reap the already-SIGKILL'd zombie
		// descendant (while a genuinely surviving `sleep 30` still fails cleanly).
		waitDead := time.Now().Add(1 * time.Second)
		for !errors.Is(syscall.Kill(descPID, 0), syscall.ESRCH) {
			if time.Now().After(waitDead) {
				_ = syscall.Kill(descPID, syscall.SIGKILL)
				t.Fatalf("fallback probe returned with live fd-closing descendant pid %d", descPID)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	// 3. Descendant that inherits ExtraFiles sentinel fd 3 stays alive -> fails
	//    closed at ctx cancel/deadline and kills descendant via -pgid before returning.
	t.Run("sentinel_holding_descendant_killed_on_timeout", func(t *testing.T) {
		tmpDir := t.TempDir()
		pidFile := filepath.Join(tmpDir, "probe_descendant_open.pid")
		scriptPath := filepath.Join(tmpDir, "fake-mcp-probe-open.sh")
		script := fmt.Sprintf("#!/bin/sh\nsleep 30 >/dev/null 2>&1 </dev/null &\necho $! > %q\nprintf '{\"supportsAllowedTools\":true}\\n'\nexit 0\n", pidFile)
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Wait until the script actually spawns sleep 30 and writes pidFile, then
		// pause briefly (proving the probe stays blocked on sentinel fd 3) and cancel.
		go func() {
			deadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(deadline) {
				if data, err := os.ReadFile(pidFile); err == nil && len(bytes.TrimSpace(data)) > 0 {
					time.Sleep(80 * time.Millisecond)
					cancel()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		if _, err := runCapabilityProbeWithWatcher(ctx, scriptPath, os.Environ(), 4<<10, fallbackWatcher); !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context cancel/deadline for sentinel-holding descendant, got %v", err)
		}
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read descendant pid file: %v", err)
		}
		descPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || descPID <= 0 {
			t.Fatalf("invalid descendant pid %q: %v", string(rawPID), err)
		}
		waitDead := time.Now().Add(1 * time.Second)
		for !errors.Is(syscall.Kill(descPID, 0), syscall.ESRCH) {
			if time.Now().After(waitDead) {
				_ = syscall.Kill(descPID, syscall.SIGKILL)
				t.Fatalf("fallback probe cancel left live descendant pid %d", descPID)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	// 4. Asynchronous watcher failure (supported=true watcher returns exited=false)
	//    MUST seamlessly fall back to waiting on ExtraFiles sentinel EOF within
	//    remaining ctx budget so a healthy 150ms post-stdout cleanup child succeeds!
	t.Run("async_watcher_error_falls_back_to_sentinel_and_succeeds", func(t *testing.T) {
		scriptPath := filepath.Join(t.TempDir(), "slow-cleanup-watcher-fail.sh")
		script := "#!/bin/sh\nprintf '{\"supportsAllowedTools\":true}\\n'\nexec 1>&-\nsleep 0.15\nexit 0\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		failingWatcher := func(int) (<-chan bool, func(), bool) {
			ch := make(chan bool, 1)
			ch <- false // simulate immediate asynchronous watcher failure
			return ch, func() {}, true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := runCapabilityProbeWithWatcher(ctx, scriptPath, os.Environ(), 4<<10, failingWatcher)
		if err != nil {
			t.Fatalf("async watcher failure did not fall back to sentinel cleanly: %v", err)
		}
		if !strings.Contains(string(out), `"supportsAllowedTools":true`) {
			t.Fatalf("unexpected probe output: %q", string(out))
		}
	})
}

func TestProcGroupHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PROCGROUP_HELPER") != "1" {
		return
	}
	if os.Getenv("GO_WANT_STALLED_STDIN") == "1" {
		// Deliberately never read stdin so parent writes saturate the pipe buffer.
		select {}
	}
	if os.Getenv("GO_WANT_PROCGROUP_GRANDCHILD") == "1" {
		if os.Getenv("GO_WANT_STUBBORN_GRANDCHILD") == "1" {
			signal.Ignore(syscall.SIGTERM)
		}
		// Sleep forever until signaled by process-group termination.
		select {}
	}

	// Ignore stdin EOF so cleanup must actually signal our process group.
	br := bufio.NewReader(os.Stdin)
	line, err := br.ReadBytes('\n')
	if err != nil {
		os.Exit(2)
	}
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
		os.Exit(3)
	}

	// Spawn a grandchild in the same process group.
	grandchild := exec.Command(os.Args[0], "-test.run=^TestProcGroupHelperProcess$")
	grandchild.Env = append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1", "GO_WANT_PROCGROUP_GRANDCHILD=1")
	if os.Getenv("GO_WANT_STUBBORN_GRANDCHILD") == "1" {
		grandchild.Env = append(grandchild.Env, "GO_WANT_STUBBORN_GRANDCHILD=1")
	}
	if os.Getenv("GO_WANT_STDOUT_HOLDER_GRANDCHILD") == "1" {
		// Explicitly inherit stdout and stderr so EOF never happens on leader exit!
		grandchild.Stdout = os.Stdout
		grandchild.Stderr = os.Stderr
	}
	if err := grandchild.Start(); err != nil {
		os.Exit(4)
	}

	// Write PID file for debugging if provided.
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			_ = os.WriteFile(os.Args[i+1], []byte(strconv.Itoa(grandchild.Process.Pid)), 0o600)
			break
		}
	}

	fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"grandchildPid":%d}}`+"\n", string(req.ID), grandchild.Process.Pid)
	// When testing stubborn or stdout-holding grandchild, exit leader right away
	// so only the descendant remains in the unreaped process group!
	if os.Getenv("GO_WANT_STUBBORN_GRANDCHILD") == "1" || os.Getenv("GO_WANT_STDOUT_HOLDER_GRANDCHILD") == "1" {
		time.Sleep(30 * time.Millisecond)
		os.Exit(0)
	}
	// Block until signaled so Close() exercises process-group termination.
	select {}
}
