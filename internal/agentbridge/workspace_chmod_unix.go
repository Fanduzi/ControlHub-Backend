//go:build unix

package agentbridge

import (
	"os"
	"syscall"
)

// ensureDirWritableNoFollow opens path strictly as a non-symlink directory
// (O_RDONLY|O_DIRECTORY|O_NOFOLLOW) and restores 0700 via fchmod directly on
// the opened directory FD so path re-resolution TOCTOU can never redirect
// chmod onto a symlink target or non-directory.
func ensureDirWritableNoFollow(path string) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.IsDir() {
		return
	}
	if fi.Mode().Perm()&0o700 != 0o700 {
		_ = f.Chmod(0o700)
	}
}
