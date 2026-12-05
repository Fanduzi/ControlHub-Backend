//go:build darwin || freebsd || openbsd || netbsd

package agentbridge

import (
	"errors"
	"os"
	"syscall"
)

// watchChildLeaderExit blocks until child pid exits (without reaping it) or
// stopCh is closed, using kqueue EVFILT_PROC/NOTE_EXIT plus an O_CLOEXEC
// wakeup pipe. Returns (true, true) when the leader exits, or (false, true)
// when stopCh is closed first.
func watchChildLeaderExit(pid int, stopCh <-chan struct{}) (bool, bool) {
	if pid <= 0 {
		return false, true
	}

	syscall.ForkLock.RLock()
	kq, err := syscall.Kqueue()
	if err == nil {
		syscall.CloseOnExec(kq)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return false, false
	}
	defer func() { _ = syscall.Close(kq) }()

	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return false, false
	}
	defer func() { _ = wakeR.Close() }()

	localStop := make(chan struct{})
	wakeDone := make(chan struct{})
	go func() {
		defer close(wakeDone)
		select {
		case <-stopCh:
		case <-localStop:
		}
		_ = wakeW.Close()
	}()
	defer func() {
		close(localStop)
		<-wakeDone
	}()

	changes := []syscall.Kevent_t{
		{
			Ident:  uint64(wakeR.Fd()),
			Filter: syscall.EVFILT_READ,
			Flags:  syscall.EV_ADD | syscall.EV_ONESHOT,
		},
		{
			Ident:  uint64(pid),
			Filter: syscall.EVFILT_PROC,
			Flags:  syscall.EV_ADD | syscall.EV_ONESHOT,
			Fflags: syscall.NOTE_EXIT,
		},
	}

	var events [2]syscall.Kevent_t
	for {
		n, kerr := syscall.Kevent(kq, changes, events[:], nil)
		if kerr != nil {
			if errors.Is(kerr, syscall.EINTR) {
				continue
			}
			// ESRCH indicates the child already exited (zombie awaiting cmd.Wait).
			if errors.Is(kerr, syscall.ESRCH) {
				return true, true
			}
			return false, false
		}
		changes = nil
		for i := 0; i < n; i++ {
			ev := events[i]
			if ev.Filter == syscall.EVFILT_PROC {
				if ev.Flags&syscall.EV_ERROR != 0 {
					if syscall.Errno(ev.Data) == syscall.ESRCH {
						return true, true
					}
					return false, false
				}
				return true, true
			}
			if ev.Filter == syscall.EVFILT_READ {
				return false, true
			}
		}
	}
}
