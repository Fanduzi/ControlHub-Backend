//go:build unix && !linux && !darwin && !freebsd && !openbsd && !netbsd

package agentbridge

// watchChildLeaderExit is a no-op on Unix variants without kqueue or waitid.
func watchChildLeaderExit(_ int, stopCh <-chan struct{}) (bool, bool) {
	<-stopCh
	return false, false
}
