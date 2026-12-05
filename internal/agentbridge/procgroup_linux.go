//go:build linux

package agentbridge

import (
	"syscall"
	"time"
	"unsafe"
)

const linuxPPIDType = 1 // P_PID

// watchChildLeaderExit detects unexpected child leader exit on Linux via
// non-reaping waitid(P_PID, pid, WEXITED|WNOWAIT|WNOHANG) until either the
// leader exits or stopCh is closed. It never reaps the child.
func watchChildLeaderExit(pid int, stopCh <-chan struct{}) (bool, bool) {
	if pid <= 0 {
		return false, true
	}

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
		return false, false
	} else if exited {
		return true, true
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return false, true
		case <-ticker.C:
			if exited, ok := checkExited(); !ok {
				return false, false
			} else if exited {
				return true, true
			}
		}
	}
}
