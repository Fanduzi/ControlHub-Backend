//go:build !unix

package agentbridge

import "os/exec"

// configureChildProcessGroup is a no-op where process groups are unavailable.
func configureChildProcessGroup(_ *exec.Cmd) {}

// signalChildProcessGroup kills only the direct child leader. Non-Unix platforms
// have no POSIX process-group signalling, so grandchildren that detach from the
// leader are NOT reaped here; those runtimes must clean up their own helpers.
func signalChildProcessGroup(cmd *exec.Cmd, _ bool) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
