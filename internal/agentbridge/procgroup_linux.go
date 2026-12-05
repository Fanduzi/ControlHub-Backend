//go:build linux

package agentbridge

import (
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	linuxPPIDType              = 1 // P_PID
	leaderExitWatcherAvailable = true
)

// startLeaderExitWatcher monitors child pid on Linux via non-reaping
// waitid(P_PID, pid, WEXITED|WNOWAIT|WNOHANG) until either the leader exits
// or stop() is called. It never reaps the child.
func startLeaderExitWatcher(pid int) (exitedCh <-chan bool, stop func(), supported bool) {
	if pid <= 0 {
		return nil, func() {}, false
	}

	ch := make(chan bool, 1)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		defer close(done)
		defer close(ch)
		ch <- watchChildLeaderExitLinux(pid, stopCh)
	}()

	stopFn := func() {
		stopOnce.Do(func() { close(stopCh) })
		<-done
	}
	return ch, stopFn, true
}

func watchChildLeaderExitLinux(pid int, stopCh <-chan struct{}) bool {
	checkExited := func() (exited bool, supported bool) {
		var siginfo [16]uint64 // 128-byte Linux siginfo_t; si_signo is non-zero iff exited
		for {
			_, _, errno := syscall.Syscall6(
				syscall.SYS_WAITID,
				linuxPPIDType,
				uintptr(pid),
				uintptr(unsafe.Pointer(&siginfo[0])),
				syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG,
				0,
				0,
			)
			if errno == syscall.EINTR {
				continue
			}
			if errno == syscall.ECHILD {
				return true, true
			}
			if errno != 0 {
				return false, false
			}
			return siginfo[0] != 0, true
		}
	}

	if exited, ok := checkExited(); !ok {
		return false
	} else if exited {
		return true
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return false
		case <-ticker.C:
			if exited, ok := checkExited(); !ok {
				return false
			} else if exited {
				return true
			}
		}
	}
}
