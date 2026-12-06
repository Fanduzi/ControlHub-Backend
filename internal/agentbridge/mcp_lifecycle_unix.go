//go:build unix

package agentbridge

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	defaultMCPLifecycleGrace = 2 * time.Second
	maxUnixSocketPathBytes   = 96
)

// mcpLifecycleCoordinator owns a short, private (0700 dir / 0600 socket) Unix
// domain socket passed to controlhub-mcp via --lifecycle-sock. When Codex
// launches controlhub-mcp in a separate process group on Unix, Shutdown signals
// EOF via CloseWrite on every connected peer and waits boundedly for peer EOF
// (confirming controlhub-mcp actually stopped) before returning ahead of
// workspace cleanup.
type mcpLifecycleCoordinator struct {
	dir      string
	sockPath string
	ln       *net.UnixListener
	doneCh   chan struct{}

	mu        sync.Mutex
	stopping  bool
	peers     map[*net.UnixConn]chan struct{}
	closeOnce sync.Once

	onAccepted         func() // Optional test hook invoked after AcceptUnix before registering peer.
	afterListenerClose func() // Optional test hook invoked in Shutdown after ln.Close before <-doneCh.
}

func startMCPLifecycleCoordinator() (*mcpLifecycleCoordinator, error) {
	baseTmp := os.TempDir()
	// macOS sockaddr_un.sun_path is 104 bytes including NUL; keep <= 96 bytes.
	if len(baseTmp)+24 > maxUnixSocketPathBytes {
		baseTmp = "/tmp"
	}
	dir, err := os.MkdirTemp(baseTmp, "chb-*")
	if err != nil {
		return nil, fmt.Errorf("create mcp lifecycle socket dir: %w", err)
	}
	sockPath := filepath.Join(dir, "s")
	if len(sockPath) > maxUnixSocketPathBytes {
		_ = os.Remove(dir)
		return nil, errors.New("mcp lifecycle socket path exceeds unix sun_path budget")
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		_ = os.Remove(dir)
		return nil, fmt.Errorf("listen mcp lifecycle socket: %w", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(dir)
		return nil, fmt.Errorf("harden mcp lifecycle socket permissions: %w", err)
	}
	c := &mcpLifecycleCoordinator{
		dir:      dir,
		sockPath: sockPath,
		ln:       ln,
		doneCh:   make(chan struct{}),
		peers:    make(map[*net.UnixConn]chan struct{}),
	}
	go c.acceptLoop()
	return c, nil
}

func (c *mcpLifecycleCoordinator) SocketPath() string {
	if c == nil {
		return ""
	}
	return c.sockPath
}

func (c *mcpLifecycleCoordinator) peerCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.peers)
	c.mu.Unlock()
	return n
}

func (c *mcpLifecycleCoordinator) setOnAccepted(fn func()) {
	c.mu.Lock()
	c.onAccepted = fn
	c.mu.Unlock()
}

func (c *mcpLifecycleCoordinator) setAfterListenerClose(fn func()) {
	c.mu.Lock()
	c.afterListenerClose = fn
	c.mu.Unlock()
}

func (c *mcpLifecycleCoordinator) acceptLoop() {
	defer close(c.doneCh)
	for {
		conn, err := c.ln.AcceptUnix()
		if err != nil {
			return
		}
		c.mu.Lock()
		hook := c.onAccepted
		c.mu.Unlock()
		if hook != nil {
			hook()
		}
		// Always register every accepted peer into c.peers so Shutdown()
		// (which closes c.ln and waits for <-c.doneCh BEFORE snapshotting
		// c.peers) can never drop a late-accepted helper without signaling
		// CloseWrite and awaiting its read EOF.
		eofCh := make(chan struct{})
		c.mu.Lock()
		c.peers[conn] = eofCh
		c.mu.Unlock()

		go func(uc *net.UnixConn, done chan struct{}) {
			defer close(done)
			var buf [1]byte
			for {
				n, rErr := uc.Read(buf[:])
				if rErr != nil || n == 0 {
					break
				}
			}
			c.mu.Lock()
			delete(c.peers, uc)
			c.mu.Unlock()
			_ = uc.Close()
		}(conn, eofCh)
	}
}

// Shutdown closes the listener first (rejecting new dials), waits for
// acceptLoop to finish registering any already-accepted peer, half-closes
// (CloseWrite) every connected controlhub-mcp peer so it cancels active
// upstream calls and stdio serving immediately, waits up to grace for every
// peer to close its socket (EOF), force-closes any remaining peers, and removes
// the private socket directory.
func (c *mcpLifecycleCoordinator) Shutdown(grace time.Duration) {
	if c == nil {
		return
	}
	if grace <= 0 {
		grace = defaultMCPLifecycleGrace
	}
	c.closeOnce.Do(func() {
		// 1. Close the listener FIRST so the kernel rejects all new dials.
		_ = c.ln.Close()
		c.mu.Lock()
		afterClose := c.afterListenerClose
		c.mu.Unlock()
		if afterClose != nil {
			afterClose()
		}
		// 2. Wait strictly for acceptLoop to finish registering any peer
		//    already popped from the accept queue before snapshotting peers.
		<-c.doneCh

		c.mu.Lock()
		c.stopping = true
		type peerRef struct {
			conn  *net.UnixConn
			eofCh chan struct{}
		}
		peers := make([]peerRef, 0, len(c.peers))
		for conn, eofCh := range c.peers {
			peers = append(peers, peerRef{conn: conn, eofCh: eofCh})
		}
		c.mu.Unlock()

		for _, p := range peers {
			_ = p.conn.CloseWrite()
		}

		if len(peers) > 0 {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			for _, p := range peers {
				select {
				case <-p.eofCh:
				case <-timer.C:
					for _, rem := range peers {
						_ = rem.conn.Close()
					}
					for _, rem := range peers {
						<-rem.eofCh
					}
					goto cleanup
				}
			}
		}

	cleanup:
		for _, p := range peers {
			_ = p.conn.Close()
		}
		_ = os.Remove(c.sockPath)
		_ = os.Remove(c.dir)
	})
}
