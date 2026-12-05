package agentbridge

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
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
