//go:build windows

package agentbridge

import (
	"context"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const leaderExitWatcherAvailable = true

// configureChildProcessGroup is a no-op on Windows where POSIX Setpgid is unavailable.
func configureChildProcessGroup(_ *exec.Cmd) {}

// startLeaderExitWatcher monitors child pid for exit (without reaping it) using
// a SYNCHRONIZE process handle and bounded WaitForSingleObject polling.
// cmd.Wait() continues to own reaping the child process.
func startLeaderExitWatcher(pid int) (exitedCh <-chan bool, stop func(), supported bool) {
	if pid <= 0 {
		return nil, func() {}, false
	}

	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return nil, func() {}, false
	}

	ch := make(chan bool, 1)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		defer close(done)
		defer close(ch)
		defer func() { _ = syscall.CloseHandle(handle) }()

		for {
			select {
			case <-stopCh:
				ch <- false
				return
			default:
			}
			event, wErr := syscall.WaitForSingleObject(handle, 50)
			if wErr != nil {
				ch <- false
				return
			}
			if event == syscall.WAIT_OBJECT_0 {
				select {
				case <-stopCh:
					ch <- false
				default:
					ch <- true
				}
				return
			}
			if event != syscall.WAIT_TIMEOUT {
				ch <- false
				return
			}
		}
	}()

	stopFn := func() {
		stopOnce.Do(func() { close(stopCh) })
		<-done
	}
	return ch, stopFn, true
}

// terminateAndReapChild kills the direct child leader and reaps it.
// Windows has no POSIX process-group signalling, so detached grandchildren are
// NOT reaped here; those runtimes must clean up their own helpers.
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
