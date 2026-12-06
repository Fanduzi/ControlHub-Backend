//go:build !unix && !windows

package agentbridge

import (
	"context"
	"io"
	"os"
	"os/exec"
	"time"
)

const leaderExitWatcherAvailable = false

// configureChildProcessGroup is a no-op where process groups are unavailable.
func configureChildProcessGroup(_ *exec.Cmd) {}

func attachChildProcessGroup(_ *exec.Cmd) error { return nil }
func releaseChildProcessGroup(_ *exec.Cmd)      {}
func isFallbackDescendantAlive(_ int) bool      { return false }
func terminateFallbackChildGroup(_ *exec.Cmd, _ time.Duration, _ bool) {
}

func removeConfinedRegularFile(curRoot *os.Root, name string) error {
	return curRoot.Remove(name)
}

func removeConfinedNonDirEntry(curRoot *os.Root, name string) error {
	return curRoot.Remove(name)
}

func removeConfinedDirEntry(wsRoot *os.Root, relPath string) error {
	return wsRoot.Remove(relPath)
}

// startLeaderExitWatcher reports unsupported on non-Unix platforms.
func startLeaderExitWatcher(_ int) (exitedCh <-chan bool, stop func(), supported bool) {
	return nil, func() {}, false
}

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

// runCapabilityProbe executes `<binPath> --print-capabilities` with an explicit
// stdout os.Pipe and kills the child on ctx cancellation/timeout.
func runCapabilityProbe(ctx context.Context, binPath string, env []string, maxBytes int) ([]byte, error) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(binPath, "--print-capabilities")
	cmd.Env = env
	cmd.Stdout = stdoutWrite

	if err := cmd.Start(); err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, err
	}
	_ = stdoutWrite.Close()

	type readRes struct {
		data []byte
		err  error
	}
	readCh := make(chan readRes, 1)
	go func() {
		data, rErr := io.ReadAll(io.LimitReader(stdoutRead, int64(maxBytes)+1))
		if rErr == nil && len(data) > maxBytes {
			rErr = errCapabilityProbeOverflow
			data = nil
		}
		_ = stdoutRead.Close()
		readCh <- readRes{data: data, err: rErr}
	}()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var out readRes
	var waitErr error
	gotRead := false
	gotWait := false
	for !gotRead || !gotWait {
		select {
		case res := <-readCh:
			out = res
			gotRead = true
			readCh = nil
		case wErr := <-waitCh:
			waitErr = wErr
			gotWait = true
			waitCh = nil
		case <-ctx.Done():
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = stdoutRead.Close()
			if waitCh != nil {
				<-waitCh
			}
			if readCh != nil {
				<-readCh
			}
			return nil, ctx.Err()
		}
	}

	if waitErr != nil {
		return nil, waitErr
	}
	if out.err != nil {
		return nil, out.err
	}
	return out.data, nil
}
