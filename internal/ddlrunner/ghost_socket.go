package ddlrunner

import (
	"context"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGhostSocketTimeout = 3 * time.Second
	maxGhostSocketReplyBytes  = 64 << 10
)

var (
	ghostCopyPctRE   = regexp.MustCompile(`(?i)\bCopy:\s*\d+/\d+\s+([0-9]+(?:\.[0-9]+)?)%`)
	ghostLagSecsRE   = regexp.MustCompile(`(?i)\bLag:\s*([0-9]+(?:\.[0-9]+)?)s`)
	ghostStateLineRE = regexp.MustCompile(`(?i)\bState:\s*([^;\r\n]+)`)
	ghostChunkSizeRE = regexp.MustCompile(`(?i)\bChunk\s*size[:=]\s*(\d+)`)
	ghostMaxLagRE    = regexp.MustCompile(`(?i)\bMax\s*lag[:=]\s*(\d+)\s*ms`)
)

// GhostStatus holds parsed telemetry from a gh-ost Unix socket `status` command.
type GhostStatus struct {
	PercentDone       float64
	HasPercent        bool
	LagMillis         int64
	State             string
	Throttled         bool
	PostponingCutOver bool
	ChunkSize         int
	MaxLagMillis      int
}

// GhostSocketClient communicates with a running gh-ost subprocess over its
// private Unix domain socket (--serve-socket-file).
type GhostSocketClient struct {
	socketPath string
	timeout    time.Duration
}

// NewGhostSocketClient creates a Unix socket client for socketPath.
func NewGhostSocketClient(socketPath string) *GhostSocketClient {
	return &GhostSocketClient{
		socketPath: strings.TrimSpace(socketPath),
		timeout:    defaultGhostSocketTimeout,
	}
}

// SendCommand opens a short-lived Unix socket connection, writes one command
// line, and returns the trimmed reply.
func (c *GhostSocketClient) SendCommand(ctx context.Context, command string) (string, error) {
	if c == nil || c.socketPath == "" {
		return "", fmt.Errorf("gh-ost socket path is empty")
	}
	cmd := strings.TrimSpace(command)
	if cmd == "" || strings.ContainsAny(cmd, "\r\n\x00") {
		return "", fmt.Errorf("invalid gh-ost socket command")
	}

	timeout := c.timeout
	if timeout <= 0 {
		timeout = defaultGhostSocketTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(dialCtx, "unix", c.socketPath)
	if err != nil {
		return "", fmt.Errorf("dial gh-ost unix socket: %w", err)
	}
	defer func() { _ = conn.Close() }()

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := dialCtx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	if _, err := io.WriteString(conn, cmd+"\n"); err != nil {
		return "", fmt.Errorf("write gh-ost socket command: %w", err)
	}
	if uconn, ok := conn.(*net.UnixConn); ok {
		_ = uconn.CloseWrite()
	}

	raw, err := io.ReadAll(io.LimitReader(conn, maxGhostSocketReplyBytes))
	if err != nil {
		return "", fmt.Errorf("read gh-ost socket reply: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// Status queries `status` on the gh-ost Unix socket and parses key operational telemetry.
func (c *GhostSocketClient) Status(ctx context.Context) (GhostStatus, error) {
	reply, err := c.SendCommand(ctx, "status")
	if err != nil {
		return GhostStatus{}, err
	}
	return ParseGhostStatus(reply), nil
}

// Throttle sends `throttle` to pause gh-ost row copy/apply progress.
func (c *GhostSocketClient) Throttle(ctx context.Context) error {
	_, err := c.SendCommand(ctx, "throttle")
	return err
}

// NoThrottle sends `no-throttle` to resume gh-ost row copy/apply progress.
func (c *GhostSocketClient) NoThrottle(ctx context.Context) error {
	_, err := c.SendCommand(ctx, "no-throttle")
	return err
}

// SetChunkSize sends `chunk-size=<n>` to adjust gh-ost copy chunk size dynamically.
func (c *GhostSocketClient) SetChunkSize(ctx context.Context, chunkSize int) error {
	if chunkSize <= 0 {
		return fmt.Errorf("chunkSize must be positive")
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("chunk-size=%d", chunkSize))
	return err
}

// SetMaxLagMillis sends `max-lag-millis=<ms>` to adjust gh-ost replication lag threshold.
func (c *GhostSocketClient) SetMaxLagMillis(ctx context.Context, maxLagMillis int) error {
	if maxLagMillis <= 0 {
		return fmt.Errorf("maxLagMillis must be positive")
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("max-lag-millis=%d", maxLagMillis))
	return err
}

// Panic sends `panic` to trigger an immediate gh-ost abort without cut-over.
func (c *GhostSocketClient) Panic(ctx context.Context) error {
	_, err := c.SendCommand(ctx, "panic")
	return err
}

// ParseGhostStatus parses gh-ost's human-readable `status` socket reply.
func ParseGhostStatus(raw string) GhostStatus {
	st := GhostStatus{}
	if m := ghostCopyPctRE.FindStringSubmatch(raw); len(m) == 2 {
		if pct, err := strconv.ParseFloat(m[1], 64); err == nil {
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			st.PercentDone = pct
			st.HasPercent = true
		}
	}
	if m := ghostLagSecsRE.FindStringSubmatch(raw); len(m) == 2 {
		if secs, err := strconv.ParseFloat(m[1], 64); err == nil && secs >= 0 {
			st.LagMillis = int64(secs * 1000)
		}
	}
	if m := ghostStateLineRE.FindStringSubmatch(raw); len(m) == 2 {
		st.State = strings.TrimSpace(m[1])
	}
	if m := ghostChunkSizeRE.FindStringSubmatch(raw); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			st.ChunkSize = n
		}
	}
	if m := ghostMaxLagRE.FindStringSubmatch(raw); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			st.MaxLagMillis = n
		}
	}

	lower := strings.ToLower(raw)
	if strings.Contains(lower, "postponing cut-over") || strings.Contains(lower, "postponing cutover") {
		st.PostponingCutOver = true
	}
	stateLower := strings.ToLower(st.State)
	if strings.Contains(stateLower, "throttled") {
		st.Throttled = true
	}
	return st
}
