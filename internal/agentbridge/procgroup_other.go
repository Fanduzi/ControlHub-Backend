//go:build !unix && !windows

package agentbridge

import (
	"context"
	"os/exec"
	"time"
)

func configureChildProcessGroup(_ *exec.Cmd)    {}
func attachChildProcessGroup(_ *exec.Cmd) error { return nil }
func releaseChildProcessGroup(_ *exec.Cmd)      {}

func killChildProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// terminateAndReapChild terminates the direct child process and reaps it.
func terminateAndReapChild(_ context.Context, cmd *exec.Cmd, _ time.Duration) error {
	if cmd == nil {
		return nil
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return cmd.Wait()
}
