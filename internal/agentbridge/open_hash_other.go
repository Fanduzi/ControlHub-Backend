//go:build !unix

package agentbridge

import "os"

func openFileForHashing(path string) (*os.File, error) {
	return os.Open(path)
}
