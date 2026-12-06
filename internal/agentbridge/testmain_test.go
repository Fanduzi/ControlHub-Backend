package agentbridge

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_DETACHED_MCP_HELPER") == "1" {
		sockPath := os.Getenv("DETACHED_MCP_LIFECYCLE_SOCK")
		connectedPath := os.Getenv("DETACHED_MCP_CONNECTED_FILE")
		exitedPath := os.Getenv("DETACHED_MCP_EXITED_FILE")
		conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
		if err != nil {
			os.Exit(11)
		}
		if connectedPath != "" {
			_ = os.WriteFile(connectedPath, []byte("connected"), 0o600)
		}
		var buf [1]byte
		for {
			n, rErr := conn.Read(buf[:])
			if rErr != nil || n == 0 {
				break
			}
		}
		// Simulate bounded shutdown cleanup work before exiting and closing
		// the lifecycle socket so the test proves bridge teardown waits for
		// actual peer exit rather than racing ahead.
		time.Sleep(150 * time.Millisecond)
		if exitedPath != "" {
			_ = os.WriteFile(exitedPath, []byte("exited"), 0o600)
		}
		_ = conn.Close()
		os.Exit(0)
	}
	for _, arg := range os.Args[1:] {
		if arg == "--print-capabilities" {
			base := strings.ToLower(filepath.Base(os.Args[0]))
			switch {
			case strings.HasPrefix(base, "old-controlhub-mcp"):
				os.Exit(2)
			case strings.HasPrefix(base, "nocap-controlhub-mcp"):
				fmt.Println(`{"supportsAllowedTools":false,"supportsEnvVarFlags":true}`)
				os.Exit(0)
			case strings.HasPrefix(base, "noenvflag-controlhub-mcp"):
				fmt.Println(`{"supportsAllowedTools":true,"supportsEnvVarFlags":false}`)
				os.Exit(0)
			case strings.HasPrefix(base, "lifecyclesock-controlhub-mcp"):
				fmt.Println(`{"supportsAllowedTools":true,"supportsEnvVarFlags":true,"supportsLifecycleSock":true}`)
				os.Exit(0)
			case strings.HasPrefix(base, "envcheck-controlhub-mcp"):
				for _, forbidden := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "CONTROLHUB_PERSONAL_TOKEN", "DATABASE_URL", "AWS_SECRET_ACCESS_KEY"} {
					if os.Getenv(forbidden) != "" {
						fmt.Fprintf(os.Stderr, "leaked forbidden probe env: %s\n", forbidden)
						os.Exit(3)
					}
				}
				fmt.Println(`{"supportsAllowedTools":true,"supportsEnvVarFlags":true,"supportsLifecycleSock":true}`)
				os.Exit(0)
			default:
				fmt.Println(`{"supportsAllowedTools":true,"supportsEnvVarFlags":true}`)
				os.Exit(0)
			}
		}
	}
	os.Exit(m.Run())
}

// createPortableTestMCPBinary places a runnable copy/hardlink of the compiled
// test binary at dir/<baseName>[.exe] so --print-capabilities probe tests run
// natively on Linux, macOS, BSD, and Windows without relying on /bin/sh.
func createPortableTestMCPBinary(t *testing.T, dir, baseName string) string {
	t.Helper()
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	name := baseName
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	if err := os.Link(exePath, dst); err == nil {
		return dst
	}
	srcFile, err := os.Open(exePath)
	if err != nil {
		t.Fatalf("open test executable: %v", err)
	}
	defer srcFile.Close()
	dstFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create portable test binary %q: %v", dst, err)
	}
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = dstFile.Close()
		t.Fatalf("copy test executable to %q: %v", dst, err)
	}
	if err := dstFile.Close(); err != nil {
		t.Fatalf("close portable test binary %q: %v", dst, err)
	}
	return dst
}
