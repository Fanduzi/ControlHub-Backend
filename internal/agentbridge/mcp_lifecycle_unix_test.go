//go:build unix

package agentbridge

import (
	"context"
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
		helperDone := make(chan error, 1)
		go func() {
			helperDone <- helperCmd.Wait()
		}()
		t.Cleanup(func() {
			if helperCmd.Process != nil {
				_ = syscall.Kill(-helperCmd.Process.Pid, syscall.SIGKILL)
			}
			select {
			case <-helperDone:
			case <-time.After(2 * time.Second):
			}
		})

		// Wait until detached helper has dialed the lifecycle socket.
		deadline := time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(connectedFile); err == nil {
				break
			}
			if time.Now().After(deadline) {
				coord.Shutdown(time.Second)
				t.Fatal("timed out waiting for detached helper to connect to lifecycle socket")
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
		select {
		case waitErr := <-helperDone:
			if waitErr != nil {
				t.Fatalf("detached helper exited with error: %v", waitErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("detached helper did not exit after lifecycle socket shutdown")
		}
		if _, err := os.Stat(filepath.Dir(sockPath)); !os.IsNotExist(err) {
			t.Fatalf("private lifecycle socket dir %q was not removed: %v", filepath.Dir(sockPath), err)
		}
	})
}
