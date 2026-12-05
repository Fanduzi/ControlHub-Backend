//go:build unix

package agentbridge

import (
	"context"
	"errors"
	"io"
	"os"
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
// SIGTERM, waits up to grace for members to exit, escalates to SIGKILL on
// -pid if any member remains alive, polls briefly (up to 1s) for descendants
// to exit, and then reaps the direct child via cmd.Wait().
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
		data, rErr := io.ReadAll(io.LimitReader(stdoutRead, int64(maxBytes)))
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
