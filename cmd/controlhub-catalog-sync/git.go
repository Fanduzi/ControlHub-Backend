package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func readGitScan(ctx context.Context, checkout, ref, scanID string) model.GitServiceScan {
	scan := model.GitServiceScan{ScanID: scanID, Result: model.CollectorScanResultFailed}
	revision, err := readGit(ctx, checkout, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return scan
	}
	scan.Revision = strings.TrimSpace(string(revision))
	if scan.Validate() != nil {
		scan.Revision = ""
		return scan
	}
	entry, err := readGit(ctx, checkout, "ls-tree", "--full-tree", scan.Revision, "--", model.GitServiceCatalogPath)
	if err != nil {
		return scan
	}
	fields := strings.Fields(string(entry))
	if len(fields) != 4 || fields[0] != "100644" || fields[1] != "blob" || fields[3] != model.GitServiceCatalogPath {
		scan.Result = model.CollectorScanResultIncomplete
		return scan
	}
	data, err := readGit(ctx, checkout, "cat-file", "blob", fields[2])
	if errors.Is(err, errGitOutputLimit) {
		scan.Result = model.CollectorScanResultIncomplete
		return scan
	}
	if err != nil {
		return scan
	}
	service, ok := parseServiceDeclaration(data)
	if !ok {
		scan.Result = model.CollectorScanResultIncomplete
		return scan
	}
	scan.Result, scan.Service = model.CollectorScanResultComplete, service
	return scan
}

func parseServiceDeclaration(data []byte) (*model.GitServiceDeclaration, bool) {
	// Require exactly one service member. A duplicated member or an omitted
	// member must not turn a malformed declaration into a complete omission.
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	if token, err := dec.Token(); err != nil || token != "service" {
		return nil, false
	}
	dec.DisallowUnknownFields()
	var service *model.GitServiceDeclaration
	if err := dec.Decode(&service); err != nil {
		return nil, false
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF || (service != nil && service.Validate() != nil) {
		return nil, false
	}
	return service, true
}

// Limit Git output and read only immutable objects. A checkout's uncommitted
// declarations, replacement refs and lazy remote fetches are outside the scan.
func readGit(ctx context.Context, checkout string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-C", checkout}, args...)...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		// Git's ambient repository and configuration variables can override -C.
		if !strings.HasPrefix(key, "GIT_") && key != "CONTROLHUB_CATALOG_TOKEN" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = time.Second
	var out gitOutput
	cmd.Stdout = &out
	err := cmd.Run()
	if out.buf.Len() > model.MaxGitServiceCatalogBytes {
		return nil, errGitOutputLimit
	}
	return out.buf.Bytes(), err
}

var errGitOutputLimit = errors.New("Git output exceeds catalog size limit")

type gitOutput struct{ buf bytes.Buffer }

func (out *gitOutput) Write(data []byte) (int, error) {
	remaining := model.MaxGitServiceCatalogBytes + 1 - out.buf.Len()
	if len(data) > remaining {
		n, _ := out.buf.Write(data[:remaining])
		return n, errGitOutputLimit
	}
	return out.buf.Write(data)
}
