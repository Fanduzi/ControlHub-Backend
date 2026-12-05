//go:build unix

package agentbridge

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// configureChildProcessGroup puts the child in its own process group so every
// descendant (including controlhub-mcp) can be terminated together.
func configureChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

// isProcessGroupAlive reports whether any live process remains in -pid.
// Because the parent has not yet called cmd.Wait(), POSIX prohibits PID/PGID
// reuse; ESRCH or EPERM (on Darwin when only a zombie leader remains in the
// process group) indicates no live processes remain to signal.
func isProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	if err == nil {
		return true
	}
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return false
	}
	return false
}

// terminateAndReapChild signals the entire Unix process group (-pid) with
// SIGTERM, waits up to grace for all members to exit, escalates to SIGKILL on
// -pid if any member remains alive, and ONLY THEN calls cmd.Wait() to reap the
// leader. Keeping cmd.Wait() last guarantees the PGID cannot be recycled while
// signals are still being sent and guarantees stubborn descendants are reaped
// even if the leader exits early.
func terminateAndReapChild(ctx context.Context, cmd *exec.Cmd, grace time.Duration) error {
	if cmd == nil {
		return nil
	}
	if cmd.Process != nil && cmd.Process.Pid > 0 {
		pid := cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)

		alive := isProcessGroupAlive(pid)
		if alive {
			deadline := time.NewTimer(grace)
			ticker := time.NewTicker(10 * time.Millisecond)
		waitGrace:
			for alive {
				select {
				case <-deadline.C:
					alive = isProcessGroupAlive(pid)
					break waitGrace
				case <-ctx.Done():
					alive = isProcessGroupAlive(pid)
					break waitGrace
				case <-ticker.C:
					alive = isProcessGroupAlive(pid)
				}
			}
			deadline.Stop()
			ticker.Stop()
		}

		if alive {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			killDeadline := time.NewTimer(1 * time.Second)
			killTicker := time.NewTicker(10 * time.Millisecond)
		waitKill:
			for isProcessGroupAlive(pid) {
				select {
				case <-killDeadline.C:
					break waitKill
				case <-killTicker.C:
				}
			}
			killDeadline.Stop()
			killTicker.Stop()
		}
	}
	return cmd.Wait()
}
