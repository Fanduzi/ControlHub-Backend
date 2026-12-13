package ddlrunner

import (
	"bytes"
	"context"
	"crypto/tls"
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

	"github.com/fan/controlhub/internal/model"
)

// FetchBinlogServerSegments downloads archived binlog segments from BinlogServer
// (/api/sources/lookup, /api/tasks/{id}/files, /api/tasks/{id}/files/{name})
// into a private 0700 directory with strict path-traversal and size caps.
func FetchBinlogServerSegments(ctx context.Context, cfg model.DDLRunnerBinlogServerBundle, minFileName, destDir string, allowInsecure bool) ([]string, error) {
	baseURL, err := validateControlHubBaseURL(cfg.BaseURL, allowInsecure)
	if err != nil {
		return nil, fmt.Errorf("invalid binlog server url: %w", err)
	}
	httpClient := &http.Client{
		Timeout: binlogServerHTTPTimeout,
		Transport: &http.Transport{
			Proxy:           nil,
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
		if hdr := strings.TrimSpace(cfg.AuthHeader); hdr != "" && strings.TrimSpace(cfg.AuthToken) != "" {
			req.Header.Set(hdr, strings.TrimSpace(cfg.AuthToken))
		}
		return httpClient.Do(req)
	}

	taskID := strings.TrimSpace(cfg.TaskID)
	if taskID == "" && strings.TrimSpace(cfg.LookupHost) != "" && cfg.LookupPort > 0 {
		lookupURL := fmt.Sprintf("%s/api/sources/lookup?host=%s&port=%d", baseURL, url.QueryEscape(cfg.LookupHost), cfg.LookupPort)
		resp, lErr := doReq(lookupURL)
		if lErr != nil {
			return nil, fmt.Errorf("binlog server lookup: %w", lErr)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("binlog server lookup status %d", resp.StatusCode)
		}
		var lookup struct {
			Exists  bool     `json:"exists"`
			TaskIDs []string `json:"task_ids"`
		}
		if err := json.Unmarshal(body, &lookup); err != nil || !lookup.Exists || len(lookup.TaskIDs) == 0 {
			return nil, fmt.Errorf("no binlog server task found for target source")
		}
		taskID = strings.TrimSpace(lookup.TaskIDs[0])
	}
	if taskID == "" {
		return nil, fmt.Errorf("binlog server taskId is unavailable")
	}

	filesURL := fmt.Sprintf("%s/api/tasks/%s/files", baseURL, url.PathEscape(taskID))
	resp, err := doReq(filesURL)
	if err != nil {
		return nil, fmt.Errorf("binlog server list files: %w", err)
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
		return nil, fmt.Errorf("decode binlog server files list: %w", err)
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
	if len(names) > maxBinlogServerDownloadFiles {
		names = names[:maxBinlogServerDownloadFiles]
	}

	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return nil, fmt.Errorf("create binlog download dir: %w", err)
	}
	_ = os.Chmod(destDir, 0o700)

	var totalBytes int64
	paths := make([]string, 0, len(names))
	for _, name := range names {
		dlURL := fmt.Sprintf("%s/api/tasks/%s/files/%s", baseURL, url.PathEscape(taskID), url.PathEscape(name))
		dlResp, dlErr := doReq(dlURL)
		if dlErr != nil {
			return nil, fmt.Errorf("download binlog segment %s: %w", name, dlErr)
		}
		if dlResp.StatusCode != http.StatusOK {
			_ = dlResp.Body.Close()
			return nil, fmt.Errorf("download binlog segment %s status %d", name, dlResp.StatusCode)
		}
		outPath := filepath.Join(destDir, name)
		outFile, fErr := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if fErr != nil {
			_ = dlResp.Body.Close()
			return nil, fmt.Errorf("create segment file %s: %w", name, fErr)
		}
		remaining := maxBinlogServerDownloadBytes - totalBytes
		n, copyErr := io.Copy(outFile, io.LimitReader(dlResp.Body, remaining+1))
		_ = dlResp.Body.Close()
		_ = outFile.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("write segment file %s: %w", name, copyErr)
		}
		totalBytes += n
		if totalBytes > maxBinlogServerDownloadBytes {
			return nil, fmt.Errorf("archived binlog segments exceeded %d byte limit", maxBinlogServerDownloadBytes)
		}
		paths = append(paths, outPath)
	}
	return paths, nil
}

func runCommandCapture(ctx context.Context, binary string, args []string) ([]byte, []byte, error) {
	cmd := exec.Command(binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return stdout.Bytes(), stderr.Bytes(), err
	case <-ctx.Done():
		terminateProcessGroup(cmd, defaultProcessKillGrace)
		<-done
		return stdout.Bytes(), stderr.Bytes(), ctx.Err()
	}
}

func runBinlogvizToFile(ctx context.Context, binary string, args []string, outPath string) error {
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	cmd := exec.Command(binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stderr cappedTailBuffer
	stderr.limit = maxProcessLogTailBytes
	cmd.Stdout = f
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%w (%s)", err, stderr.String())
		}
		return nil
	case <-ctx.Done():
		terminateProcessGroup(cmd, defaultProcessKillGrace)
		<-done
		return ctx.Err()
	}
}

func verifyFlashbackScriptJSON(ctx context.Context, binary, undoPath string) error {
	stdout, stderr, err := runCommandCapture(ctx, binary, []string{"flashback", "verify", undoPath, "--format", "json"})
	if err != nil {
		return fmt.Errorf("binlogviz flashback verify failed: %v (%s)", err, sanitizeRunnerError(string(stderr)))
	}
	var parsed rawBinlogvizVerifyJSON
	if jErr := json.Unmarshal(bytes.TrimSpace(stdout), &parsed); jErr != nil {
		return fmt.Errorf("decode binlogviz verify output: %w", jErr)
	}
	if !parsed.OK {
		return fmt.Errorf("binlogviz flashback verify reported ok=false")
	}
	return nil
}

func applyVerifiedFlashbackScript(ctx context.Context, binlogvizBinary, mysqlBinary, undoPath, myCNFPath string, target MySQLTargetConfig) (string, error) {
	verifyCmd := exec.Command(binlogvizBinary, "flashback", "verify", undoPath)
	verifyCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var verifyStderr cappedTailBuffer
	verifyStderr.limit = maxProcessLogTailBytes
	verifyCmd.Stderr = &verifyStderr

	pipe, err := verifyCmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("create verify stdout pipe: %w", err)
	}

	// Stock mysql client requires --defaults-file as the VERY FIRST argument.
	mysqlArgs := []string{
		"--defaults-file=" + myCNFPath,
		"--protocol=TCP",
		"--host=" + target.Host,
		"--port=" + strconv.Itoa(target.Port),
		"--default-character-set=utf8mb4",
		"--batch",
		"--raw",
		"--skip-column-names",
	}
	mysqlCmd := exec.Command(mysqlBinary, mysqlArgs...)
	mysqlCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mysqlCmd.Stdin = pipe
	var mysqlStdout bytes.Buffer
	var mysqlStderr cappedTailBuffer
	mysqlStderr.limit = maxProcessLogTailBytes
	mysqlCmd.Stdout = &mysqlStdout
	mysqlCmd.Stderr = &mysqlStderr

	if err := verifyCmd.Start(); err != nil {
		return "", fmt.Errorf("start binlogviz verify: %w", err)
	}
	if err := mysqlCmd.Start(); err != nil {
		terminateProcessGroup(verifyCmd, defaultProcessKillGrace)
		_ = verifyCmd.Wait()
		return "", fmt.Errorf("start mysql client: %w", err)
	}

	type donePair struct {
		verifyErr error
		mysqlErr  error
	}
	done := make(chan donePair, 1)
	go func() {
		vErr := verifyCmd.Wait()
		mErr := mysqlCmd.Wait()
		done <- donePair{verifyErr: vErr, mysqlErr: mErr}
	}()

	select {
	case res := <-done:
		if res.verifyErr != nil {
			return mysqlStdout.String(), fmt.Errorf("binlogviz verify stream failed: %w (%s)", res.verifyErr, verifyStderr.String())
		}
		if res.mysqlErr != nil {
			return mysqlStdout.String(), fmt.Errorf("mysql apply failed: %w (%s)", res.mysqlErr, mysqlStderr.String())
		}
		return mysqlStdout.String(), nil
	case <-ctx.Done():
		terminateProcessGroup(mysqlCmd, defaultProcessKillGrace)
		terminateProcessGroup(verifyCmd, defaultProcessKillGrace)
		<-done
		return mysqlStdout.String(), ctx.Err()
	}
}
