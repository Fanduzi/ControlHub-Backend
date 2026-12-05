//go:build unix

package agentbridge

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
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

// runCapabilityProbe executes `<binPath> --print-capabilities` inside its own
// Unix process group with an explicit stdout os.Pipe so an inherited descendant
// holding stdout open can never block past ctx's deadline.
func runCapabilityProbe(ctx context.Context, binPath string, env []string, maxBytes int) ([]byte, error) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(binPath, "--print-capabilities")
	cmd.Env = env
	cmd.Stdout = stdoutWrite
	configureChildProcessGroup(cmd)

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
		data, rErr := io.ReadAll(io.LimitReader(stdoutRead, int64(maxBytes)))
		_ = stdoutRead.Close()
		readCh <- readRes{data: data, err: rErr}
	}()

	watchStop := make(chan struct{})
	var stopOnce sync.Once
	stopWatch := func() {
		stopOnce.Do(func() { close(watchStop) })
	}
	type watchRes struct {
		exited    bool
		supported bool
	}
	watchCh := make(chan watchRes, 1)
	go func() {
		pid := 0
		if cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		exited, supported := watchChildLeaderExit(pid, watchStop)
		watchCh <- watchRes{exited: exited, supported: supported}
	}()

	var out readRes
	gotRead := false
	gotExit := false
	for !gotRead || !gotExit {
		select {
		case res := <-readCh:
			out = res
			gotRead = true
			readCh = nil
		case wres := <-watchCh:
			watchCh = nil
			if !wres.supported || wres.exited {
				gotExit = true
			}
		case <-ctx.Done():
			stopWatch()
			if watchCh != nil {
				<-watchCh
			}
			_ = terminateAndReapChild(context.Background(), cmd, 100*time.Millisecond)
			_ = stdoutRead.Close()
			if readCh != nil {
				<-readCh
			}
			return nil, ctx.Err()
		}
	}

	stopWatch()
	if watchCh != nil {
		<-watchCh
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
