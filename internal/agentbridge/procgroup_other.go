//go:build !unix

package agentbridge

import (
	"context"
	"os/exec"
	"time"
)

func configureChildProcessGroup(_ *exec.Cmd) {}

func terminateChildProcessGroup(ctx context.Context, cmd *exec.Cmd, waitDone <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()

	if grace <= 0 {
		grace = defaultShutdownGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-waitDone:
	case <-timer.C:
	case <-ctx.Done():
	}
}
