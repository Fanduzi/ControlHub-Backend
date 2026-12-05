//go:build unix

package agentbridge

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

func configureChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func terminateChildProcessGroup(ctx context.Context, cmd *exec.Cmd, waitDone <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}

	// Send SIGTERM to the entire child process group (-pid) so grandchildren
	// such as controlhub-mcp are also signaled cleanly.
	_ = syscall.Kill(-pid, syscall.SIGTERM)

	if grace <= 0 {
		grace = defaultShutdownGrace
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-waitDone:
		return
	case <-timer.C:
	case <-ctx.Done():
	}

	// Escalate to SIGKILL on the entire process group so no orphan processes survive.
	_ = syscall.Kill(-pid, syscall.SIGKILL)

	killWait := time.NewTimer(2 * time.Second)
	defer killWait.Stop()
	select {
	case <-waitDone:
	case <-killWait.C:
	}
}
