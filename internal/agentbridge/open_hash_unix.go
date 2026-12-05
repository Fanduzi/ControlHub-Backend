//go:build unix

package agentbridge

import (
	"os"
	"syscall"
)

// openFileForHashing opens path read-only with O_NONBLOCK on Unix so even a
// TOCTOU swap to a FIFO between os.Stat and open cannot block before f.Stat().
func openFileForHashing(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
