//go:build darwin || dragonfly || freebsd || openbsd || netbsd

package agentbridge

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

const leaderExitWatcherAvailable = true

// startLeaderExitWatcher monitors child pid for exit (without reaping it)
// using kqueue EVFILT_PROC/NOTE_EXIT and an O_CLOEXEC wakeup pipe.
// Calling stop() wakes and joins the watcher goroutine deterministically.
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
		exited := watchChildLeaderExitKqueue(pid, stopCh)
		ch <- exited
	}()

	stopFn := func() {
		stopOnce.Do(func() { close(stopCh) })
		<-done
	}
	return ch, stopFn, true
}

func watchChildLeaderExitKqueue(pid int, stopCh <-chan struct{}) bool {
	syscall.ForkLock.RLock()
	kq, err := syscall.Kqueue()
	if err == nil {
		syscall.CloseOnExec(kq)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return false
	}
	defer func() { _ = syscall.Close(kq) }()

	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return false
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

	// Use syscall.SetKevent so Kevent_t.Ident uses the platform's exact integer
	// width across both 32-bit (freebsd/386, freebsd/arm, openbsd/386, netbsd/386)
	// and 64-bit Darwin/BSD targets.
	var changes [2]syscall.Kevent_t
	syscall.SetKevent(&changes[0], int(wakeR.Fd()), syscall.EVFILT_READ, syscall.EV_ADD|syscall.EV_ONESHOT)
	syscall.SetKevent(&changes[1], pid, syscall.EVFILT_PROC, syscall.EV_ADD|syscall.EV_ONESHOT)
	changes[1].Fflags = syscall.NOTE_EXIT

	activeChanges := changes[:]
	var events [2]syscall.Kevent_t
	for {
		n, kerr := syscall.Kevent(kq, activeChanges, events[:], nil)
		if kerr != nil {
			if errors.Is(kerr, syscall.EINTR) {
				continue
			}
			// ESRCH indicates the child already exited (zombie awaiting cmd.Wait).
			return errors.Is(kerr, syscall.ESRCH)
		}
		activeChanges = nil
		for i := 0; i < n; i++ {
			ev := events[i]
			if ev.Filter == syscall.EVFILT_PROC {
				if ev.Flags&syscall.EV_ERROR != 0 {
					return syscall.Errno(ev.Data) == syscall.ESRCH
				}
				return true
			}
			if ev.Filter == syscall.EVFILT_READ {
				return false
			}
		}
	}
}
