//go:build unix

package agentbridge

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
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

// attachChildProcessGroup and releaseChildProcessGroup are no-ops on Unix where
// Setpgid establishes process-group isolation prior to exec.
func attachChildProcessGroup(_ *exec.Cmd) error { return nil }
func releaseChildProcessGroup(_ *exec.Cmd)      {}

// terminateFallbackChildGroup terminates surviving descendants in the child's
// Unix process group (-pid) on the fallback exit-monitor path ONLY when an
// inherited child pipe (stdout/stderr) is still open, proving a descendant in
// PGID pid is still alive so POSIX forbids PGID recycling.
func terminateFallbackChildGroup(cmd *exec.Cmd, grace time.Duration, pipesStillOpen bool) {
	if !pipesStillOpen || cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	pid := cmd.Process.Pid
	if !isProcessGroupAlive(pid) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if grace <= 0 {
		grace = 150 * time.Millisecond
	}
	deadline := time.NewTimer(grace)
	ticker := time.NewTicker(10 * time.Millisecond)
	for isProcessGroupAlive(pid) {
		select {
		case <-deadline.C:
			goto forceKill
		case <-ticker.C:
		}
	}
	deadline.Stop()
	ticker.Stop()
	return

forceKill:
	deadline.Stop()
	ticker.Stop()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	killDeadline := time.NewTimer(1 * time.Second)
	killTicker := time.NewTicker(10 * time.Millisecond)
	for isProcessGroupAlive(pid) {
		select {
		case <-killDeadline.C:
			killDeadline.Stop()
			killTicker.Stop()
			return
		case <-killTicker.C:
		}
	}
	killDeadline.Stop()
	killTicker.Stop()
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

func isFallbackDescendantAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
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
// SIGTERM, waits up to grace for the leader to exit (via non-reaping watcher
// where available so Linux zombie leaders never cause 3s kill(-pgid,0) stalls)
// or for the process group to disappear, escalates to SIGKILL on -pid BEFORE
// calling cmd.Wait() so surviving descendants are terminated cleanly, and then
// reaps the direct child via cmd.Wait().
func terminateAndReapChild(ctx context.Context, cmd *exec.Cmd, grace time.Duration) error {
	if cmd == nil {
		return nil
	}
	if cmd.Process != nil && cmd.Process.Pid > 0 {
		pid := cmd.Process.Pid
		watchCh, stopWatch, watchSupported := startLeaderExitWatcher(pid)
		leaderExited := false
		if watchSupported && watchCh != nil {
			defer stopWatch()
		}

		_ = syscall.Kill(-pid, syscall.SIGTERM)

		if watchSupported && watchCh != nil {
			if isProcessGroupAlive(pid) {
				deadline := time.NewTimer(grace)
				ticker := time.NewTicker(10 * time.Millisecond)
			waitGraceWatch:
				for {
					select {
					case exited, ok := <-watchCh:
						watchCh = nil
						if ok && exited {
							leaderExited = true
							break waitGraceWatch
						}
						// Watcher failed (exited == false) rather than confirming
						// leader exit: keep waiting for the remaining SIGTERM grace
						// period while polling kill(-pgid, 0).
					case <-deadline.C:
						break waitGraceWatch
					case <-ctx.Done():
						break waitGraceWatch
					case <-ticker.C:
						if !isProcessGroupAlive(pid) {
							break waitGraceWatch
						}
					}
				}
				deadline.Stop()
				ticker.Stop()
			}

			// Always send SIGKILL to -pgid BEFORE cmd.Wait() so any surviving
			// descendants in the process group are cleaned up cleanly.
			_ = syscall.Kill(-pid, syscall.SIGKILL)

			if runtime.GOOS != "linux" {
				// On Darwin/BSD, kill(-pgid, 0) returns EPERM/ESRCH once only a
				// zombie leader remains, so polling isProcessGroupAlive returns
				// immediately when no descendants exist while waiting cleanly for
				// any SIGKILL'd descendants to finish exiting before cmd.Wait().
				killDeadline := time.NewTimer(1 * time.Second)
				killTicker := time.NewTicker(10 * time.Millisecond)
			waitKillBSD:
				for isProcessGroupAlive(pid) {
					select {
					case <-killDeadline.C:
						break waitKillBSD
					case <-killTicker.C:
					}
				}
				killDeadline.Stop()
				killTicker.Stop()
			} else if !leaderExited && watchCh != nil {
				// On Linux, kill(-pgid, 0) returns 0 for an unreaped zombie
				// leader; wait only for non-reaping waitid leader exit so we
				// never stall 1s polling an already-exited zombie leader.
				killDeadline := time.NewTimer(1 * time.Second)
				select {
				case exited, ok := <-watchCh:
					if ok && exited {
						leaderExited = true
					}
				case <-killDeadline.C:
				}
				killDeadline.Stop()
			}
			stopWatch()
		} else {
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
	}
	return cmd.Wait()
}

// runCapabilityProbe executes `<binPath> --print-capabilities` inside its own
// Unix process group with an explicit stdout os.Pipe so an inherited descendant
// holding stdout open can never block past ctx's deadline.
func runCapabilityProbe(ctx context.Context, binPath string, env []string, maxBytes int) ([]byte, error) {
	return runCapabilityProbeWithWatcher(ctx, binPath, env, maxBytes, startLeaderExitWatcher)
}

func runCapabilityProbeWithWatcher(
	ctx context.Context,
	binPath string,
	env []string,
	maxBytes int,
	watcherFn func(pid int) (exitedCh <-chan bool, stop func(), supported bool),
) ([]byte, error) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	// ExtraFiles sentinel pipe stays open in the child until the leader (and any
	// non-closing descendants) exit, allowing fallback Unix platforms without
	// kqueue/waitid to wait across the full ctx deadline without a premature
	// fixed-sleep SIGTERM cliff.
	sentinelRead, sentinelWrite, err := os.Pipe()
	if err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, err
	}

	cmd := exec.Command(binPath, "--print-capabilities")
	cmd.Env = env
	cmd.Stdout = stdoutWrite
	cmd.ExtraFiles = []*os.File{sentinelWrite}
	configureChildProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		_ = sentinelRead.Close()
		_ = sentinelWrite.Close()
		return nil, err
	}
	_ = stdoutWrite.Close()
	_ = sentinelWrite.Close()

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

	// Keep reading the inherited ExtraFiles sentinel pipe for the full lifetime
	// of the probe on BOTH supported and fallback platforms so an asynchronous
	// watcher failure can seamlessly fall back to sentinel EOF within remaining
	// ctx budget without prematurely SIGTERMing a healthy child.
	sentinelDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, sentinelRead)
		_ = sentinelRead.Close()
		close(sentinelDone)
	}()

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	watchCh, stopWatch, supported := watcherFn(pid)
	if !supported {
		// Fallback Unix without non-reaping leader exit watcher: wait for BOTH
		// stdout EOF and ExtraFiles sentinel EOF within ctx's full budget so
		// healthy post-stdout cleanup never hits a premature SIGTERM cliff,
		// then ALWAYS run terminateAndReapChild so -pgid cleanup occurs strictly
		// before cmd.Wait() reaps the leader.
		var out readRes
		gotRead := false
		gotSentinel := false
		for !gotRead || !gotSentinel {
			select {
			case res := <-readCh:
				out = res
				gotRead = true
				readCh = nil
			case <-sentinelDone:
				gotSentinel = true
				sentinelDone = nil
			case <-ctx.Done():
				_ = terminateAndReapChild(context.Background(), cmd, 100*time.Millisecond)
				_ = stdoutRead.Close()
				_ = sentinelRead.Close()
				if readCh != nil {
					<-readCh
				}
				if sentinelDone != nil {
					<-sentinelDone
				}
				return nil, ctx.Err()
			}
		}

		waitErr := terminateAndReapChild(context.Background(), cmd, 100*time.Millisecond)
		if waitErr != nil {
			return nil, waitErr
		}
		if out.err != nil {
			return nil, out.err
		}
		return out.data, nil
	}

	var out readRes
	gotRead := false
	gotExit := false
	waitSentinel := false
	for !gotRead || !gotExit {
		var sentCh <-chan struct{}
		if waitSentinel {
			sentCh = sentinelDone
		}
		select {
		case res := <-readCh:
			out = res
			gotRead = true
			readCh = nil
		case exited := <-watchCh:
			watchCh = nil
			if exited {
				gotExit = true
			} else {
				// Asynchronous watcher failure: fall back seamlessly to waiting
				// on ExtraFiles sentinel EOF within remaining ctx budget instead
				// of prematurely SIGTERMing a healthy post-stdout cleanup child!
				waitSentinel = true
			}
		case <-sentCh:
			gotExit = true
			sentinelDone = nil
		case <-ctx.Done():
			stopWatch()
			_ = terminateAndReapChild(context.Background(), cmd, 100*time.Millisecond)
			_ = stdoutRead.Close()
			_ = sentinelRead.Close()
			if readCh != nil {
				<-readCh
			}
			if sentinelDone != nil {
				<-sentinelDone
			}
			return nil, ctx.Err()
		}
	}

	stopWatch()
	waitErr := terminateAndReapChild(context.Background(), cmd, 100*time.Millisecond)
	_ = sentinelRead.Close()
	if sentinelDone != nil {
		<-sentinelDone
	}
	if waitErr != nil {
		return nil, waitErr
	}
	if out.err != nil {
		return nil, out.err
	}
	return out.data, nil
}
