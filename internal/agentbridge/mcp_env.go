package agentbridge

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	mcpEnvFilename = "mcp.env"
	maxMCPEnvBytes = 8 << 10 // 8 KiB
)

// MCPEnvValues holds ControlHub MCP configuration loaded from a 0600 mcp.env file.
type MCPEnvValues struct {
	URL                      string
	PersonalToken            string
	AllowInsecureLoopback    bool
	HasAllowInsecureLoopback bool
}

// ResolveMCPEnvFilePath resolves the path to the persistent MCP env file.
// When explicitPath is omitted and persistentPairing is enabled, it defaults to
// <state-dir>/mcp.env.
func ResolveMCPEnvFilePath(explicitPath string, persistentPairing bool, stateDir string) (string, error) {
	if trimmed := strings.TrimSpace(explicitPath); trimmed != "" {
		clean := filepath.Clean(trimmed)
		if !utf8.ValidString(clean) || hasControlRune(clean) {
			return "", errors.New("mcp env file path is invalid")
		}
		return clean, nil
	}
	if !persistentPairing {
		return "", nil
	}
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		var err error
		dir, err = DefaultStateDir()
		if err != nil {
			return "", err
		}
	}
	cleanDir := filepath.Clean(dir)
	if !utf8.ValidString(cleanDir) || hasControlRune(cleanDir) {
		return "", errors.New("state directory path is invalid")
	}
	return filepath.Join(cleanDir, mcpEnvFilename), nil
}

// LoadMCPEnvFile reads CONTROLHUB_MCP_URL, CONTROLHUB_PERSONAL_TOKEN, and
// CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK from path. A missing file returns empty values and nil.
// The target must be a regular file, and on Unix must not grant group or other permissions (0600).
func LoadMCPEnvFile(path string) (MCPEnvValues, error) {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return MCPEnvValues{}, nil
	}
	cleanPath := filepath.Clean(trimmedPath)
	if !utf8.ValidString(cleanPath) || hasControlRune(cleanPath) {
		return MCPEnvValues{}, errors.New("mcp env file path is invalid")
	}

	preInfo, statErr := os.Stat(cleanPath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return MCPEnvValues{}, nil
		}
		return MCPEnvValues{}, fmt.Errorf("stat mcp env file: %w", statErr)
	}
	if !preInfo.Mode().IsRegular() {
		return MCPEnvValues{}, errors.New("mcp env file must be a regular file")
	}

	f, err := os.Open(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MCPEnvValues{}, nil
		}
		return MCPEnvValues{}, fmt.Errorf("open mcp env file: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return MCPEnvValues{}, fmt.Errorf("stat mcp env file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return MCPEnvValues{}, errors.New("mcp env file must be a regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return MCPEnvValues{}, fmt.Errorf("mcp env file permissions %04o are too permissive; expected owner-only access (0600)", info.Mode().Perm())
	}

	raw, readErr := io.ReadAll(io.LimitReader(f, maxMCPEnvBytes+1))
	if readErr != nil {
		return MCPEnvValues{}, fmt.Errorf("read mcp env file: %w", readErr)
	}
	if len(raw) > maxMCPEnvBytes {
		return MCPEnvValues{}, errors.New("mcp env file exceeds maximum allowed size")
	}

	var vals MCPEnvValues
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = unquoteEnvValue(strings.TrimSpace(val))
		switch key {
		case "CONTROLHUB_MCP_URL":
			vals.URL = val
		case "CONTROLHUB_PERSONAL_TOKEN":
			vals.PersonalToken = val
		case "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK":
			vals.HasAllowInsecureLoopback = true
			vals.AllowInsecureLoopback = val == "1" || strings.EqualFold(val, "true")
		}
	}
	if err := sc.Err(); err != nil {
		return MCPEnvValues{}, fmt.Errorf("parse mcp env file: %w", err)
	}
	return vals, nil
}

func unquoteEnvValue(v string) string {
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// SaveMCPEnvFile atomically writes validated MCP configuration to path with mode 0600.
func SaveMCPEnvFile(path string, cfg MCPConfig) error {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return nil
	}
	cleanPath := filepath.Clean(trimmedPath)
	if !utf8.ValidString(cleanPath) || hasControlRune(cleanPath) {
		return errors.New("mcp env file path is invalid")
	}
	if !cfg.Configured() {
		return errors.New("cannot persist unconfigured mcp config")
	}
	if hasControlRune(cfg.URL) || hasControlRune(cfg.PersonalToken) {
		return errors.New("mcp config contains invalid control characters")
	}

	dir := filepath.Dir(cleanPath)
	_, statErr := os.Stat(dir)
	dirWasMissing := errors.Is(statErr, os.ErrNotExist)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create mcp env directory: %w", err)
	}
	if dirWasMissing {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod mcp env directory: %w", err)
		}
	}

	allowLoopback := "0"
	if cfg.AllowInsecureLoopback {
		allowLoopback = "1"
	}
	var buf bytes.Buffer
	buf.WriteString("# ControlHub Agent Bridge MCP configuration (managed, mode 0600)\n")
	fmt.Fprintf(&buf, "CONTROLHUB_MCP_URL=%s\n", cfg.URL)
	fmt.Fprintf(&buf, "CONTROLHUB_PERSONAL_TOKEN=%s\n", cfg.PersonalToken)
	fmt.Fprintf(&buf, "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=%s\n", allowLoopback)

	tmp, err := os.CreateTemp(dir, ".mcp.env-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp mcp env file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp mcp env file: %w", err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp mcp env file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp mcp env file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp mcp env file: %w", err)
	}
	if err := os.Rename(tmpPath, cleanPath); err != nil {
		return fmt.Errorf("rename mcp env file: %w", err)
	}
	cleanupTmp = false
	_ = os.Chmod(cleanPath, 0o600)
	return nil
}

// RemoveMCPEnvFile deletes the persisted mcp.env file, ignoring os.ErrNotExist.
func RemoveMCPEnvFile(path string) error {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return nil
	}
	cleanPath := filepath.Clean(trimmedPath)
	if !utf8.ValidString(cleanPath) || hasControlRune(cleanPath) {
		return errors.New("mcp env file path is invalid")
	}
	if err := os.Remove(cleanPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove mcp env file: %w", err)
	}
	return nil
}
