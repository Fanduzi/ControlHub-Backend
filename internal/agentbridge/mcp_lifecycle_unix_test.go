//go:build unix

package agentbridge

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCodexRound36MCPLifecycleSocketDetachedProcessGroup(t *testing.T) {
	// Round-36 Item 4: Even when Codex launches controlhub-mcp in its own
	// detached Unix process group (Setpgid: true, matching Codex 0.174.0's
	// process_group(0)), signaling the Codex process group does NOT reach the
	// helper — codexSessionHandle teardown MUST signal EOF over the private
	// --lifecycle-sock, wait for the detached helper to actually finish and
	// exit strictly BEFORE returning ahead of workspace cleanup, and clean up
	// the private socket directory.
	t.Run("probe_captures_optional_supportsLifecycleSock", func(t *testing.T) {
		tmp := t.TempDir()
		withSockBin := createPortableTestMCPBinary(t, tmp, "lifecyclesock-controlhub-mcp")
		legacyBin := createPortableTestMCPBinary(t, tmp, "controlhub-mcp")

		cfgSock, okSock, reasonSock := ResolveMCPConfigWithEnv(withSockBin, "https://controlhub.example", "chmp_test_token_r36", false)
		if !okSock || reasonSock != "" || !cfgSock.SupportsLifecycleSock {
			t.Fatalf("ResolveMCPConfigWithEnv(lifecyclesock) = (ok=%v, reason=%q, supportsLifecycleSock=%v), want ok=true supportsLifecycleSock=true",
				okSock, reasonSock, cfgSock.SupportsLifecycleSock)
		}

		cfgLegacy, okLegacy, reasonLegacy := ResolveMCPConfigWithEnv(legacyBin, "https://controlhub.example", "chmp_test_token_r36", false)
		if !okLegacy || reasonLegacy != "" || cfgLegacy.SupportsLifecycleSock {
			t.Fatalf("ResolveMCPConfigWithEnv(legacy) = (ok=%v, reason=%q, supportsLifecycleSock=%v), want ok=true supportsLifecycleSock=false",
				okLegacy, reasonLegacy, cfgLegacy.SupportsLifecycleSock)
		}

		adapter := NewCodexRuntime(CodexRuntimeConfig{Binary: "codex"})
		argsWithSock := adapter.buildSpawnArgs(cfgSock, codexMCPIsolation{
			ServerName:    "controlhub_bridge_abc",
			TokenEnv:      "CONTROLHUB_BRIDGE_TOKEN_abc",
			URLEnv:        "CONTROLHUB_BRIDGE_SECRET_URL_abc",
			LifecycleSock: "/tmp/chb-test/s",
		})
		joined := strings.Join(argsWithSock, " ")
		if !strings.Contains(joined, `"--lifecycle-sock=/tmp/chb-test/s"`) {
			t.Fatalf("buildSpawnArgs missing --lifecycle-sock in MCP args: %s", joined)
		}
	})

	t.Run("close_signals_detached_pgid_helper_and_waits_for_exit", func(t *testing.T) {
		coord, err := startMCPLifecycleCoordinator()
		if err != nil {
			t.Fatalf("startMCPLifecycleCoordinator: %v", err)
		}
		sockPath := coord.SocketPath()
		if sockPath == "" || len(sockPath) > maxUnixSocketPathBytes {
			coord.Shutdown(time.Second)
			t.Fatalf("invalid lifecycle socket path %q (len=%d)", sockPath, len(sockPath))
		}
		if fi, statErr := os.Stat(sockPath); statErr != nil || fi.Mode().Perm() != 0o600 {
			coord.Shutdown(time.Second)
			t.Fatalf("socket perms = %v (err=%v), want 0600", fi, statErr)
		}

		tmp := t.TempDir()
		connectedFile := filepath.Join(tmp, "connected")
		exitedFile := filepath.Join(tmp, "exited")

		exePath, err := os.Executable()
		if err != nil {
			coord.Shutdown(time.Second)
			t.Fatalf("os.Executable: %v", err)
		}
		helperCmd := exec.Command(exePath)
		helperCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		helperCmd.Env = append(os.Environ(),
			"GO_WANT_DETACHED_MCP_HELPER=1",
			"DETACHED_MCP_LIFECYCLE_SOCK="+sockPath,
			"DETACHED_MCP_CONNECTED_FILE="+connectedFile,
			"DETACHED_MCP_EXITED_FILE="+exitedFile,
		)
		if err := helperCmd.Start(); err != nil {
			coord.Shutdown(time.Second)
			t.Fatalf("start detached helper: %v", err)
		}
		// Single owner for signaling & reaping: observe process exit WITHOUT
		// reaping via startLeaderExitWatcher so cmd.Wait() is NEVER called
		// concurrently with syscall.Kill(-pid, SIGKILL).
		watchCh, stopWatch, watchSupported := startLeaderExitWatcher(helperCmd.Process.Pid)
		reaped := false
		reapHelper := func(forceKill bool) error {
			if reaped {
				return nil
			}
			reaped = true
			stopWatch()
			if forceKill && helperCmd.Process != nil {
				_ = syscall.Kill(-helperCmd.Process.Pid, syscall.SIGKILL)
			}
			return helperCmd.Wait()
		}
		t.Cleanup(func() {
			_ = reapHelper(true)
		})

		// Wait until detached helper has dialed AND acceptLoop has accepted and
		// registered the peer (connect() on a Unix socket returns once queued in
		// the kernel backlog, before AcceptUnix pops it).
		deadline := time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(connectedFile); err == nil && coord.peerCount() == 1 {
				break
			}
			if time.Now().After(deadline) {
				coord.Shutdown(time.Second)
				t.Fatal("timed out waiting for detached helper to connect and be accepted on lifecycle socket")
			}
			time.Sleep(10 * time.Millisecond)
		}

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		h := &codexSessionHandle{
			sessionID:            "sess_r36_lifecycle",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			mcpLifecycle:         coord,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
		}

		// Close MUST signal EOF to the detached process group AND wait for it
		// to write its exited marker before returning!
		if err := h.Close(context.Background()); err != nil {
			t.Fatalf("handle.Close: %v", err)
		}

		if _, err := os.Stat(exitedFile); err != nil {
			t.Fatalf("handle.Close returned BEFORE detached MCP helper completed exit cleanup: %v", err)
		}
		if watchSupported && watchCh != nil {
			select {
			case exited, ok := <-watchCh:
				if !ok || !exited {
					t.Fatalf("leader exit watcher failed before confirming helper exit (ok=%v exited=%v)", ok, exited)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("detached helper did not exit after lifecycle socket shutdown")
			}
		} else {
			exitDeadline := time.Now().Add(2 * time.Second)
			for isProcessGroupAlive(helperCmd.Process.Pid) {
				if time.Now().After(exitDeadline) {
					t.Fatal("detached helper did not exit after lifecycle socket shutdown")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if waitErr := reapHelper(false); waitErr != nil {
			t.Fatalf("detached helper exited with error: %v", waitErr)
		}
		if _, err := os.Stat(filepath.Dir(sockPath)); !os.IsNotExist(err) {
			t.Fatalf("private lifecycle socket dir %q was not removed: %v", filepath.Dir(sockPath), err)
		}
	})

	// Round-37 Item 2 & Round-38 Item 4: A peer accepted concurrently with
	// Shutdown() MUST still be registered, receive CloseWrite() EOF, and be
	// awaited until it closes its side of the socket before Shutdown() returns,
	// synchronized deterministically on listener closure (zero sleep).
	t.Run("late_accept_concurrent_with_shutdown_is_still_signaled_and_awaited", func(t *testing.T) {
		coord, err := startMCPLifecycleCoordinator()
		if err != nil {
			t.Fatalf("startMCPLifecycleCoordinator: %v", err)
		}
		acceptedGate := make(chan struct{})
		releaseAccept := make(chan struct{})
		listenerClosed := make(chan struct{})
		coord.setOnAccepted(func() {
			close(acceptedGate)
			<-releaseAccept
		})
		coord.setAfterListenerClose(func() {
			close(listenerClosed)
		})

		peerConn, err := net.DialTimeout("unix", coord.SocketPath(), 2*time.Second)
		if err != nil {
			coord.Shutdown(time.Second)
			t.Fatalf("dial lifecycle socket: %v", err)
		}
		defer peerConn.Close()

		// Pause acceptLoop right after AcceptUnix() and BEFORE c.peers registration!
		select {
		case <-acceptedGate:
		case <-time.After(2 * time.Second):
			close(releaseAccept)
			coord.Shutdown(time.Second)
			t.Fatal("timed out waiting for AcceptUnix hook")
		}

		// Start Shutdown() concurrently while the late peer is not yet in c.peers.
		shutdownDone := make(chan struct{})
		go func() {
			defer close(shutdownDone)
			coord.Shutdown(2 * time.Second)
		}()

		// Deterministically wait until Shutdown() has actually called ln.Close()
		// and is about to wait on <-c.doneCh before releasing acceptLoop!
		select {
		case <-listenerClosed:
		case <-time.After(2 * time.Second):
			close(releaseAccept)
			t.Fatal("timed out waiting for Shutdown() to close listener")
		}

		// Now release acceptLoop so it registers the late peer and exits.
		close(releaseAccept)

		// The late peer MUST receive EOF (from CloseWrite) from Shutdown()!
		peerEOF := make(chan struct{})
		go func() {
			defer close(peerEOF)
			var buf [1]byte
			_, _ = peerConn.Read(buf[:])
		}()
		select {
		case <-peerEOF:
		case <-time.After(2 * time.Second):
			t.Fatal("late-accepted peer did not receive CloseWrite EOF from Shutdown()")
		}

		// Shutdown() MUST still be waiting until the late peer closes its side!
		select {
		case <-shutdownDone:
			t.Fatal("Shutdown() returned BEFORE late-accepted peer closed its socket")
		case <-time.After(80 * time.Millisecond):
		}

		// Closing the late peer's socket MUST let Shutdown() finish promptly!
		_ = peerConn.Close()
		select {
		case <-shutdownDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Shutdown() did not return after late-accepted peer closed its socket")
		}
	})
}
