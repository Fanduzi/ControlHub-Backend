//go:build !unix

package agentbridge

import "time"

const defaultMCPLifecycleGrace = 2 * time.Second

type mcpLifecycleCoordinator struct{}

func startMCPLifecycleCoordinator() (*mcpLifecycleCoordinator, error) {
	return nil, nil
}

func (c *mcpLifecycleCoordinator) SocketPath() string     { return "" }
func (c *mcpLifecycleCoordinator) Shutdown(time.Duration) {}
