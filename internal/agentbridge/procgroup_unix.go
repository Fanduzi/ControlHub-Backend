//go:build unix

package agentbridge

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

// configureChildProcessGroup places the child in its own POSIX process group so
// teardown signals the leader and its descendants together.
func configureChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func attachChildProcessGroup(_ *exec.Cmd) error { return nil }
func releaseChildProcessGroup(_ *exec.Cmd)      {}

func killChildProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// terminateAndReapChild sends SIGTERM to the child's process group (-pid),
// waits up to grace on cmd.Wait(), escalates to SIGKILL on -pid if needed, and
// returns the reaped cmd.Wait() result.
func terminateAndReapChild(ctx context.Context, cmd *exec.Cmd, grace time.Duration) error {
	if cmd == nil {
		return nil
	}
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return cmd.Wait()
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	if grace <= 0 {
		grace = 2 * time.Second
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case err := <-waitCh:
		return err
	case <-timer.C:
	case <-ctx.Done():
	}

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return <-waitCh
}
