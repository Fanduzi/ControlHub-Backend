//go:build unix && !linux && !darwin && !freebsd && !openbsd && !netbsd

package agentbridge

// startLeaderExitWatcher reports unsupported on Unix variants without kqueue
// or Linux waitid so callers never block waiting on an unavailable watcher.
func startLeaderExitWatcher(_ int) (exitedCh <-chan bool, stop func(), supported bool) {
	return nil, func() {}, false
}
