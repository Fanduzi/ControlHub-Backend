//go:build unix

package agentbridge

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestLoadMCPEnvFileRejectsFIFO(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "mcp.env.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := LoadMCPEnvFile(fifoPath); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("LoadMCPEnvFile(fifo) = %v, want regular file error", err)
	}
}
