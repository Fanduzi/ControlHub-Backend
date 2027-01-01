package ddlrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

// FetchBinlogServerSegments downloads archived binlog segments from BinlogServer
// (/api/sources/lookup, /api/tasks/{id}/files, /api/tasks/{id}/files/{name})
// into a private 0700 directory with netprobe SSRF validation, exact single-task
// matching, Bearer auth formatting, path-traversal protection, and fail-closed
// segment count/size caps (aligned with internal/dbdiag/binlogserver.go, P1 #10).
func FetchBinlogServerSegments(ctx context.Context, cfg model.DDLRunnerBinlogServerBundle, minFileName, destDir string, allowInsecure bool) ([]string, error) {
	baseURL, err := validateControlHubBaseURL(cfg.BaseURL, allowInsecure)
	if err != nil {
		return nil, fmt.Errorf("invalid binlog server url: %w", err)
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse binlog server url: %w", err)
	}
	ssrfPolicy := netprobe.SSRFPolicy{
		AllowPrivate:          true,
		AllowLoopbackForTests: allowInsecure,
	}
	if err := ssrfPolicy.ValidateHostname(parsedBase.Hostname()); err != nil {
		return nil, fmt.Errorf("binlog server host denied by SSRF policy: %w", err)
	}

	httpClient := &http.Client{
		Timeout: binlogServerHTTPTimeout,
		Transport: &http.Transport{
			Proxy:           nil,
			DialContext:     ssrfPolicy.NewDialer(15 * time.Second).DialContext,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doReq := func(rawURL string) (*http.Response, error) {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if rErr != nil {
			return nil, rErr
		}
		if tok := strings.TrimSpace(cfg.AuthToken); tok != "" {
			hdr := strings.TrimSpace(cfg.AuthHeader)
			if hdr == "" || strings.EqualFold(hdr, "Authorization") {
				req.Header.Set("Authorization", "Bearer "+tok)
			} else {
				req.Header.Set(hdr, tok)
			}
		}
		return httpClient.Do(req)
	}

	taskID := strings.TrimSpace(cfg.TaskID)
	if taskID == "" && strings.TrimSpace(cfg.LookupHost) != "" {
		port := cfg.LookupPort
		if port <= 0 {
			port = 3306
		}
		lookupURL := fmt.Sprintf("%s/api/sources/lookup?host=%s&port=%d", baseURL, url.QueryEscape(strings.TrimSpace(cfg.LookupHost)), port)
		resp, lErr := doReq(lookupURL)
		if lErr != nil {
			return nil, fmt.Errorf("binlog server lookup failed")
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("binlog server lookup status %d", resp.StatusCode)
		}
		var lookup struct {
			Exists  *bool    `json:"exists"`
			Count   *int     `json:"count"`
			TaskIDs []string `json:"task_ids"`
		}
		if err := json.Unmarshal(body, &lookup); err != nil {
			return nil, fmt.Errorf("malformed binlog server lookup response")
		}
		cleanIDs := make([]string, 0, len(lookup.TaskIDs))
		for _, id := range lookup.TaskIDs {
			if t := strings.TrimSpace(id); t != "" {
				cleanIDs = append(cleanIDs, t)
			}
		}
		matchCount := len(cleanIDs)
		if lookup.Count != nil && *lookup.Count > matchCount {
			matchCount = *lookup.Count
		}
		if (lookup.Exists != nil && !*lookup.Exists) || matchCount == 0 {
			return nil, fmt.Errorf("no binlog server task found for target source")
		}
		// P1 #10: Fail closed on ambiguous multi-task matches (len(task_ids) != 1).
		if matchCount != 1 || len(cleanIDs) != 1 {
			return nil, fmt.Errorf("ambiguous binlog server source lookup matched %d tasks", matchCount)
		}
		taskID = cleanIDs[0]
	}
	if taskID == "" {
		return nil, fmt.Errorf("binlog server taskId is unavailable")
	}

	filesURL := fmt.Sprintf("%s/api/tasks/%s/files", baseURL, url.PathEscape(taskID))
	resp, err := doReq(filesURL)
	if err != nil {
		return nil, fmt.Errorf("binlog server list files failed")
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("binlog server list files status %d", resp.StatusCode)
	}

	var rawFiles []struct {
		FileName string `json:"file_name"`
		Name     string `json:"name"`
	}
	if err := json.Unmarshal(body, &rawFiles); err != nil {
		return nil, fmt.Errorf("decode binlog server files list failed")
	}

	names := make([]string, 0, len(rawFiles))
	minName := strings.TrimSpace(minFileName)
	for _, f := range rawFiles {
		name := strings.TrimSpace(f.FileName)
		if name == "" {
			name = strings.TrimSpace(f.Name)
		}
		if name == "" || strings.Contains(name, "/") || strings.Contains(name, `\`) || strings.Contains(name, "..") {
			continue
		}
		if minName != "" && name < minName {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("no matching archived binlog segments found")
	}
	// P1 #10: Fail closed if required archived segments exceed the safety cap (never silently truncate).
	if len(names) > maxBinlogServerDownloadFiles {
		return nil, fmt.Errorf("archived binlog segment count (%d) exceeds safety cap (%d)", len(names), maxBinlogServerDownloadFiles)
	}

	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return nil, fmt.Errorf("create binlog download dir failed")
	}
	_ = os.Chmod(destDir, 0o700)

	var totalBytes int64
	paths := make([]string, 0, len(names))
	for _, name := range names {
		dlURL := fmt.Sprintf("%s/api/tasks/%s/files/%s", baseURL, url.PathEscape(taskID), url.PathEscape(name))
		dlResp, dlErr := doReq(dlURL)
		if dlErr != nil {
			return nil, fmt.Errorf("download binlog segment failed")
		}
		if dlResp.StatusCode != http.StatusOK {
			_ = dlResp.Body.Close()
			return nil, fmt.Errorf("download binlog segment status %d", dlResp.StatusCode)
		}
		outPath := filepath.Join(destDir, name)
		outFile, fErr := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if fErr != nil {
			_ = dlResp.Body.Close()
			return nil, fmt.Errorf("create segment file failed")
		}
		remaining := maxBinlogServerDownloadBytes - totalBytes
		n, copyErr := io.Copy(outFile, io.LimitReader(dlResp.Body, remaining+1))
		_ = dlResp.Body.Close()
		_ = outFile.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("write segment file failed")
		}
		totalBytes += n
		if totalBytes > maxBinlogServerDownloadBytes {
			return nil, fmt.Errorf("archived binlog segments exceeded %d byte limit", maxBinlogServerDownloadBytes)
		}
		paths = append(paths, outPath)
	}
	return paths, nil
}

// runCommandCaptureStdout executes binary with isolated process group and returns
// stdout while discarding stderr (P1 #11: raw stderr never leaks to error_summary).
func runCommandCaptureStdout(ctx context.Context, binary string, args []string) ([]byte, error) {
	cmd := exec.Command(binary, args...)
	cmd.Env = buildSanitizedSubprocessEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return stdout.Bytes(), err
	case <-ctx.Done():
		terminateProcessGroup(cmd, defaultProcessKillGrace)
		<-done
		return stdout.Bytes(), ctx.Err()
	}
}

// hashBinlogvizOutput streams binlogviz stdout directly into sha256.New() without
// ever persisting raw undo SQL to disk or ControlHub (P1 #3).
func hashBinlogvizOutput(ctx context.Context, binary string, args []string) (string, error) {
	cmd := exec.Command(binary, args...)
	cmd.Env = buildSanitizedSubprocessEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	hasher := sha256.New()
	cmd.Stdout = hasher
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			return "", err
		}
		return hex.EncodeToString(hasher.Sum(nil)), nil
	case <-ctx.Done():
		terminateProcessGroup(cmd, defaultProcessKillGrace)
		<-done
		return "", ctx.Err()
	}
}

func runBinlogvizToFile(ctx context.Context, binary string, args []string, outPath string) error {
	_, err := runBinlogvizToFileAndHash(ctx, binary, args, outPath)
	return err
}

// runBinlogvizToFileAndHash writes binlogviz stdout to a private 0600 file while
// computing its exact SHA-256 digest in one single pass (P1 #3).
func runBinlogvizToFileAndHash(ctx context.Context, binary string, args []string, outPath string) (string, error) {
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	hasher := sha256.New()
	cmd := exec.Command(binary, args...)
	cmd.Env = buildSanitizedSubprocessEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = io.MultiWriter(f, hasher)
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			return "", err
		}
		return hex.EncodeToString(hasher.Sum(nil)), nil
	case <-ctx.Done():
		terminateProcessGroup(cmd, defaultProcessKillGrace)
		<-done
		return "", ctx.Err()
	}
}

func verifyFlashbackScriptJSON(ctx context.Context, binary, undoPath string) error {
	stdout, err := runCommandCaptureStdout(ctx, binary, []string{"flashback", "verify", undoPath, "--format", "json"})
	if err != nil {
		return err
	}
	var parsed rawBinlogvizVerifyJSON
	if jErr := json.Unmarshal(bytes.TrimSpace(stdout), &parsed); jErr != nil {
		return fmt.Errorf("decode binlogviz verify output failed")
	}
	if !parsed.OK {
		return fmt.Errorf("binlogviz flashback verify reported ok=false")
	}
	return nil
}

// BuildMySQLApplyArgs builds a closed argv slice for the stock `mysql` client
// applying a verified flashback script, placing --defaults-file FIRST and
// preserving verified TLS settings (P1 #9).
func BuildMySQLApplyArgs(myCNFPath string, target MySQLTargetConfig, mysqlSSLMode, sslCAFile string) []string {
	args := []string{
		"--defaults-file=" + myCNFPath,
		"--protocol=TCP",
		"--host=" + target.Host,
		"--port=" + strconv.Itoa(target.Port),
		"--default-character-set=utf8mb4",
		"--batch",
		"--raw",
		"--skip-column-names",
	}
	if mode := strings.TrimSpace(mysqlSSLMode); mode != "" {
		args = append(args, "--ssl-mode="+mode)
		if ca := strings.TrimSpace(sslCAFile); ca != "" && !strings.EqualFold(mode, "DISABLED") {
			args = append(args, "--ssl-ca="+ca)
		}
	}
	return args
}

// applyVerifiedFileWithMySQL feeds an already-verified 0600 SQL file directly
// as mysqlCmd.Stdin (closing the parent handle right after Start() to eliminate
// any producer/consumer pipe deadlock — P1 #8) and discards raw stderr (P1 #11).
func applyVerifiedFileWithMySQL(
	ctx context.Context,
	mysqlBinary, verifiedPath, myCNFPath string,
	target MySQLTargetConfig,
	mysqlSSLMode, sslCAFile string,
) (stdout string, started bool, err error) {
	inFile, err := os.Open(verifiedPath)
	if err != nil {
		return "", false, err
	}

	mysqlArgs := BuildMySQLApplyArgs(myCNFPath, target, mysqlSSLMode, sslCAFile)
	mysqlCmd := exec.Command(mysqlBinary, mysqlArgs...)
	mysqlCmd.Env = buildSanitizedSubprocessEnv()
	mysqlCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mysqlCmd.Stdin = inFile
	var mysqlStdout bytes.Buffer
	mysqlCmd.Stdout = &mysqlStdout
	mysqlCmd.Stderr = io.Discard

	if err := mysqlCmd.Start(); err != nil {
		_ = inFile.Close()
		return "", false, err
	}
	// Close parent file descriptor immediately after child inherits it.
	_ = inFile.Close()

	done := make(chan error, 1)
	go func() {
		done <- mysqlCmd.Wait()
	}()

	select {
	case waitErr := <-done:
		return mysqlStdout.String(), true, waitErr
	case <-ctx.Done():
		terminateProcessGroup(mysqlCmd, defaultProcessKillGrace)
		<-done
		return mysqlStdout.String(), true, ctx.Err()
	}
}
