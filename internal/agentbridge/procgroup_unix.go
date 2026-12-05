//go:build unix

package agentbridge

import (
	"os/exec"
	"syscall"
)

// configureChildProcessGroup puts the child in its own process group so every
// descendant (including controlhub-mcp) can be terminated together.
func configureChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

// signalChildProcessGroup signals the whole child process group: SIGTERM first,
// then SIGKILL when force is true. The caller must never call this after the
// leader has been reaped, since -pgid could then name an unrelated process group.
func signalChildProcessGroup(cmd *exec.Cmd, force bool) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return nil
	}
	if force {
		return syscall.Kill(-pid, syscall.SIGKILL)
	}
	return syscall.Kill(-pid, syscall.SIGTERM)
}
