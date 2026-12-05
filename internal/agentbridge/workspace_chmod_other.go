//go:build !unix

package agentbridge

import "os"

func ensureDirWritableNoFollow(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(path, 0o700)
	}
}
