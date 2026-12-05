//go:build !unix

package agentbridge

import (
	"context"
	"os/exec"
	"time"
)

// configureChildProcessGroup is a no-op where process groups are unavailable.
func configureChildProcessGroup(_ *exec.Cmd) {}

// terminateAndReapChild kills only the direct child leader and reaps it.
// Non-Unix platforms have no POSIX process-group signalling, so grandchildren
// that detach from the leader are NOT reaped here; those runtimes must clean
// up their own helpers.
func terminateAndReapChild(_ context.Context, cmd *exec.Cmd, _ time.Duration) error {
	if cmd == nil {
		return nil
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return cmd.Wait()
}
