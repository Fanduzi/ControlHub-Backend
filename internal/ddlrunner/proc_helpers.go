package ddlrunner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// MySQLTargetConfig holds parsed MySQL connection parameters extracted from an
// ephemeral sealed DSN in memory. Passwords are NEVER serialized to argv or logs.
type MySQLTargetConfig struct {
	Host      string
	Port      int
	User      string
	Password  string
	Database  string
	TLSConfig string
}

// ParseMySQLTargetDSN extracts host, port, user, password, database, and TLS
// settings from a go-sql-driver/mysql DSN.
func ParseMySQLTargetDSN(dsn, fallbackHost string, fallbackPort int, fallbackDB string) (MySQLTargetConfig, error) {
	cfg, err := gomysql.ParseDSN(strings.TrimSpace(dsn))
	if err != nil {
		return MySQLTargetConfig{}, fmt.Errorf("parse mysql target dsn: %w", err)
	}
	host := strings.TrimSpace(fallbackHost)
	port := fallbackPort
	if cfg.Addr != "" {
		if h, pStr, splitErr := net.SplitHostPort(cfg.Addr); splitErr == nil {
			if strings.TrimSpace(h) != "" {
				host = strings.TrimSpace(h)
			}
			if parsedPort, pErr := strconv.Atoi(pStr); pErr == nil && parsedPort > 0 && parsedPort <= 65535 {
				port = parsedPort
			}
		} else if host == "" {
			host = strings.TrimSpace(cfg.Addr)
		}
	}
	if port <= 0 || port > 65535 {
		port = 3306
	}
	if host == "" {
		return MySQLTargetConfig{}, fmt.Errorf("mysql target host is empty")
	}
	if strings.ContainsAny(host, "\r\n\x00 ") {
		return MySQLTargetConfig{}, fmt.Errorf("mysql target host contains invalid characters")
	}
	user := strings.TrimSpace(cfg.User)
	if user == "" {
		return MySQLTargetConfig{}, fmt.Errorf("mysql target user is empty")
	}
	dbName := strings.TrimSpace(fallbackDB)
	if dbName == "" {
		dbName = strings.TrimSpace(cfg.DBName)
	}
	return MySQLTargetConfig{
		Host:      host,
		Port:      port,
		User:      user,
		Password:  cfg.Passwd,
		Database:  dbName,
		TLSConfig: strings.TrimSpace(cfg.TLSConfig),
	}, nil
}

// WriteMyCNF writes a private 0600 MySQL option file inside runDir (0700) so
// passwords are NEVER passed on command-line argv.
func WriteMyCNF(runDir, user, password string) (string, error) {
	if strings.TrimSpace(runDir) == "" {
		return "", fmt.Errorf("runDir is required")
	}
	if strings.ContainsAny(user, "\r\n\x00") || strings.ContainsAny(password, "\r\n\x00") {
		return "", fmt.Errorf("mysql credentials must not contain control characters or newlines")
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return "", fmt.Errorf("create private run dir: %w", err)
	}
	_ = os.Chmod(runDir, 0o700)

	cnfPath := filepath.Join(runDir, ".my.cnf")
	var b strings.Builder
	b.WriteString("[client]\n")
	b.WriteString("user=")
	b.WriteString(formatMyCNFValue(user))
	b.WriteString("\npassword=")
	b.WriteString(formatMyCNFValue(password))
	b.WriteString("\n")

	f, err := os.OpenFile(cnfPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("create .my.cnf: %w", err)
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(cnfPath)
		return "", fmt.Errorf("write .my.cnf: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(cnfPath)
		return "", fmt.Errorf("chmod .my.cnf: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(cnfPath)
		return "", fmt.Errorf("close .my.cnf: %w", err)
	}
	return cnfPath, nil
}

func formatMyCNFValue(v string) string {
	if !strings.ContainsAny(v, " \t#;'\"\\") {
		return v
	}
	escaped := strings.ReplaceAll(v, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func createJobRunDir(workDir, execKey string) (string, error) {
	base := strings.TrimSpace(workDir)
	if base == "" {
		base = os.TempDir()
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create work dir: %w", err)
	}
	safeKey := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, execKey)
	if safeKey == "" {
		safeKey = "job"
	}
	if len(safeKey) > 48 {
		safeKey = safeKey[:48]
	}
	dir, err := os.MkdirTemp(base, "chdr-"+safeKey+"-")
	if err != nil {
		return "", fmt.Errorf("create job temp dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

func terminateProcessGroup(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid <= 0 {
		pgid = pid
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if grace <= 0 {
		grace = defaultProcessKillGrace
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

type cappedTailBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *cappedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	if len(p) >= b.limit {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.limit:])
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.limit {
		excess := b.buf.Len() + len(p) - b.limit
		b.buf.Next(excess)
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

func sanitizeRunnerError(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	if len(clean) > 512 {
		clean = clean[:512]
	}
	return clean
}

// formatControlledExitError produces a strictly row-free, stderr-free error
// summary for a failed subprocess so raw child stderr/stdout (which may contain
// row values or SQL literals) NEVER enters persisted error_summary (P1 #11).
func formatControlledExitError(tool, phase string, err error) string {
	if err == nil {
		return fmt.Sprintf("%s failed during %s", tool, phase)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("%s timed out during %s", tool, phase)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Sprintf("%s interrupted during %s", tool, phase)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Sprintf("%s exited with code %d during %s", tool, exitErr.ExitCode(), phase)
	}
	return fmt.Sprintf("%s failed to execute during %s", tool, phase)
}
