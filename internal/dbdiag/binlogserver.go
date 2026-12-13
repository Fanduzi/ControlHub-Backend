package dbdiag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// BinlogServerConfig represents the non-secret binlog_server_config_json stored
// on a MySQL/Percona/MariaDB diagnostic target. Credentials are NEVER stored
// here; authentication comes strictly from server-side environment config.
type BinlogServerConfig struct {
	BaseURL    string `json:"baseUrl"`
	LookupHost string `json:"lookupHost,omitempty"`
	LookupPort int    `json:"lookupPort,omitempty"`
	TaskID     string `json:"taskId,omitempty"`
}

// ValidateAndCanonicalizeBinlogServerConfig strictly decodes
// binlog_server_config_json (rejecting unknown fields, embedded secrets,
// invalid URL components, and SSRF/TLS violations) and returns canonical JSON.
func ValidateAndCanonicalizeBinlogServerConfig(raw []byte, policy DSNPolicy) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) > model.MaxDBDiagConfigJSONBytes {
		return nil, fmt.Errorf("binlogServerConfig exceeds maximum size of %d bytes", model.MaxDBDiagConfigJSONBytes)
	}
	var cfg BinlogServerConfig
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.New("binlogServerConfig must be a valid JSON object with only baseUrl, lookupHost, lookupPort, taskId")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("binlogServerConfig must contain a single JSON object")
	}
	baseURL, err := validateHardenedExtBaseURL(cfg.BaseURL, policy)
	if err != nil {
		return nil, fmt.Errorf("binlogServerConfig.baseUrl: %w", err)
	}
	cfg.BaseURL = baseURL
	cfg.LookupHost = strings.TrimSpace(cfg.LookupHost)
	if len(cfg.LookupHost) > 255 || hasControlChars(cfg.LookupHost) {
		return nil, errors.New("binlogServerConfig.lookupHost is invalid")
	}
	if cfg.LookupPort < 0 || cfg.LookupPort > 65535 {
		return nil, errors.New("binlogServerConfig.lookupPort must be between 1 and 65535")
	}
	cfg.TaskID = strings.TrimSpace(cfg.TaskID)
	if len(cfg.TaskID) > 64 || hasControlChars(cfg.TaskID) || strings.ContainsAny(cfg.TaskID, "/\\?#") {
		return nil, errors.New("binlogServerConfig.taskId is invalid")
	}
	canonical, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(canonical), nil
}

// CollectBinlogServerBackup queries an optional read-only BinlogServer instance
// for MySQL/Percona/MariaDB backup status using BinlogServer's documented HTTP
// API shapes:
//   - GET /api/sources/lookup?host=<host>&port=<port> -> { exists, count, task_ids }
//   - GET /api/tasks/{id}/replication -> { task_id, state, status, delay_seconds, last_event_at }
//   - GET /api/tasks/{id}/window -> { continuous, earliest, latest, breaks }
//   - GET /api/tasks/{id}/findings -> [ { kind, severity, resolved_at } ]
//
// Strictly enforces SSRF guards, Proxy: nil, zero redirects, <= 5s timeout,
// TLS 1.2+ in production, <= 256 KiB response caps, server-side-only auth, and
// sanitized field projection (zero raw errors, file paths, or tokens).
func CollectBinlogServerBackup(
	ctx context.Context,
	rawConfig []byte,
	pin TargetPin,
	policy DSNPolicy,
	authToken, authHeader string,
) *model.DBDiagBinlogBackup {
	out := &model.DBDiagBinlogBackup{
		Status: model.DBDiagExtStatusUnconfigured,
	}
	trimmed := bytes.TrimSpace(rawConfig)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return out
	}

	var cfg BinlogServerConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}
	baseURL, err := validateHardenedExtBaseURL(cfg.BaseURL, policy)
	if err != nil {
		out.Status = model.DBDiagExtStatusDenied
		return out
	}
	base := strings.TrimRight(baseURL, "/")
	client := newHardenedExtHTTPClient(policy)

	taskID := strings.TrimSpace(cfg.TaskID)
	if taskID == "" {
		host := strings.TrimSpace(cfg.LookupHost)
		if host == "" {
			host = strings.TrimSpace(pin.Host)
		}
		port := cfg.LookupPort
		if port <= 0 {
			port = pin.Port
		}
		lookupURL := fmt.Sprintf("%s/api/sources/lookup?host=%s&port=%d", base, url.QueryEscape(host), port)
		body, status := doBinlogServerGET(ctx, client, lookupURL, policy, authToken, authHeader)
		if status != model.DBDiagExtStatusAvailable {
			out.Status = status
			return out
		}
		resolvedID, matchCount, lookupErr := parseBinlogSourceLookup(body)
		if lookupErr != nil {
			out.Status = model.DBDiagExtStatusUnreachable
			return out
		}
		if matchCount > 1 {
			out.Status = model.DBDiagExtStatusAmbiguous
			out.MatchedTaskCount = matchCount
			return out
		}
		if matchCount == 0 || resolvedID == "" {
			out.Status = model.DBDiagExtStatusNotFound
			return out
		}
		out.MatchedTaskCount = 1
		taskID = resolvedID
	} else {
		out.MatchedTaskCount = 1
	}
	taskID = sanitizeBoundedText(taskID, 64)
	out.TaskID = taskID

	escapedID := url.PathEscape(taskID)

	// 1. /api/tasks/{id}/replication
	repBody, repStatus := doBinlogServerGET(ctx, client, base+"/api/tasks/"+escapedID+"/replication", policy, authToken, authHeader)
	if repStatus != model.DBDiagExtStatusAvailable {
		out.Status = repStatus
		return out
	}
	if err := parseBinlogReplication(repBody, out); err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}

	// 2. /api/tasks/{id}/window (optional 404 tolerated; malformed 200 fails closed)
	winBody, winStatus := doBinlogServerGET(ctx, client, base+"/api/tasks/"+escapedID+"/window", policy, authToken, authHeader)
	switch winStatus {
	case model.DBDiagExtStatusAvailable:
		if err := parseBinlogWindow(winBody, out); err != nil {
			out.Status = model.DBDiagExtStatusUnreachable
			return out
		}
	case model.DBDiagExtStatusDenied:
		out.Status = model.DBDiagExtStatusDenied
		return out
	case model.DBDiagExtStatusUnreachable:
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}

	// 3. /api/tasks/{id}/findings (count open/critical/upload findings ONLY; never copy raw detail!)
	findBody, findStatus := doBinlogServerGET(ctx, client, base+"/api/tasks/"+escapedID+"/findings", policy, authToken, authHeader)
	switch findStatus {
	case model.DBDiagExtStatusAvailable:
		if err := parseBinlogFindings(findBody, out); err != nil {
			out.Status = model.DBDiagExtStatusUnreachable
			return out
		}
	case model.DBDiagExtStatusDenied:
		out.Status = model.DBDiagExtStatusDenied
		return out
	case model.DBDiagExtStatusUnreachable:
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}

	out.Status = model.DBDiagExtStatusAvailable
	return out
}

func doBinlogServerGET(
	ctx context.Context,
	client *http.Client,
	targetURL string,
	policy DSNPolicy,
	authToken, authHeader string,
) ([]byte, string) {
	reqCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.MaxTimeout, extHTTPTimeout))
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, model.DBDiagExtStatusUnreachable
	}
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(authToken); tok != "" {
		hdr := strings.TrimSpace(authHeader)
		if hdr == "" || strings.EqualFold(hdr, "Authorization") {
			req.Header.Set("Authorization", "Bearer "+tok)
		} else {
			req.Header.Set(hdr, tok)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, model.DBDiagExtStatusUnreachable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, model.DBDiagExtStatusDenied
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, model.DBDiagExtStatusNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, model.DBDiagExtStatusUnreachable
	}
	body, err := readBoundedHTTPBody(resp.Body, maxExtHTTPBodyBytes)
	if err != nil {
		return nil, model.DBDiagExtStatusUnreachable
	}
	return body, model.DBDiagExtStatusAvailable
}

type binlogSourceLookupPayload struct {
	Exists  *bool    `json:"exists"`
	Count   *int     `json:"count"`
	TaskIDs []string `json:"task_ids"`
}

func parseBinlogSourceLookup(body []byte) (taskID string, matchCount int, err error) {
	var p binlogSourceLookupPayload
	if err := decodeSingleJSON(body, &p); err != nil {
		return "", 0, err
	}
	if p.Exists == nil && p.Count == nil && p.TaskIDs == nil {
		return "", 0, errors.New("malformed binlog source lookup payload")
	}
	cleanIDs := make([]string, 0, len(p.TaskIDs))
	for _, raw := range p.TaskIDs {
		if id := strings.TrimSpace(raw); id != "" {
			cleanIDs = append(cleanIDs, id)
		}
	}
	count := len(cleanIDs)
	if p.Count != nil && *p.Count > count {
		count = *p.Count
	}
	if count == 0 || (p.Exists != nil && !*p.Exists) {
		return "", 0, nil
	}
	if count > 1 {
		return "", count, nil
	}
	if len(cleanIDs) == 0 {
		return "", 0, errors.New("binlog source lookup reported exists without task_ids")
	}
	return cleanIDs[0], 1, nil
}

type binlogReplicationPayload struct {
	TaskID        string  `json:"task_id"`
	State         string  `json:"state"`
	Status        string  `json:"status"`
	HasProgress   *bool   `json:"has_progress"`
	DelaySeconds  *int64  `json:"delay_seconds"`
	LastEventAt   *string `json:"last_event_at"`
	OwnerWorkerID string  `json:"owner_worker_id"`
}

func parseBinlogReplication(body []byte, out *model.DBDiagBinlogBackup) error {
	var p binlogReplicationPayload
	if err := decodeSingleJSON(body, &p); err != nil {
		return err
	}
	if strings.TrimSpace(p.TaskID) == "" && strings.TrimSpace(p.State) == "" && strings.TrimSpace(p.Status) == "" {
		return errors.New("malformed binlog replication payload")
	}
	// Keep task lifecycle state strictly separate from replication stream status.
	// BinlogServer emits status=IDLE for non-critical transitional states
	// (CREATED, STARTING, LEASE_DEGRADED, REBUILDING_FILE) as well as STOPPED;
	// NEVER fall back from missing/unknown state into status=IDLE -> stopped!
	out.TaskState = normalizeBinlogTaskState(p.State)
	if strings.TrimSpace(p.Status) != "" {
		out.ReplicationStatus = normalizeBinlogReplicationStatus(p.Status)
	}
	if p.OwnerWorkerID != "" {
		out.WorkerID = sanitizeBoundedText(p.OwnerWorkerID, 64)
	}
	if p.DelaySeconds != nil && *p.DelaySeconds >= 0 {
		v := *p.DelaySeconds
		out.LagSeconds = &v
	}
	if p.LastEventAt != nil {
		if ts, ok := parseRFC3339Time(*p.LastEventAt); ok {
			out.LastEventAt = &ts
		}
	}
	return nil
}

type binlogWindowPayload struct {
	Continuous *bool             `json:"continuous"`
	Earliest   *string           `json:"earliest"`
	Latest     *string           `json:"latest"`
	Breaks     []json.RawMessage `json:"breaks"`
}

func parseBinlogWindow(body []byte, out *model.DBDiagBinlogBackup) error {
	var p binlogWindowPayload
	if err := decodeSingleJSON(body, &p); err != nil {
		return err
	}
	if p.Continuous == nil && p.Earliest == nil && p.Latest == nil && p.Breaks == nil {
		return errors.New("malformed binlog window payload")
	}
	if p.Earliest != nil {
		if ts, ok := parseRFC3339Time(*p.Earliest); ok {
			out.WindowStartAt = &ts
		}
	}
	if p.Latest != nil {
		if ts, ok := parseRFC3339Time(*p.Latest); ok {
			out.WindowEndAt = &ts
		}
	}
	out.WindowBreakCount = len(p.Breaks)
	if p.Continuous != nil {
		v := *p.Continuous && len(p.Breaks) == 0
		out.WindowContinuous = &v
	} else if len(p.Breaks) > 0 {
		f := false
		out.WindowContinuous = &f
	}
	return nil
}

type binlogFindingPayload struct {
	Kind       string  `json:"kind"`
	Severity   string  `json:"severity"`
	ResolvedAt *string `json:"resolved_at"`
}

func parseBinlogFindings(body []byte, out *model.DBDiagBinlogBackup) error {
	var items []binlogFindingPayload
	if err := decodeSingleJSON(body, &items); err != nil {
		return err
	}
	openCnt := 0
	critCnt := 0
	uploadFailCnt := 0
	for _, f := range items {
		if f.ResolvedAt != nil && strings.TrimSpace(*f.ResolvedAt) != "" {
			continue
		}
		openCnt++
		if strings.EqualFold(strings.TrimSpace(f.Severity), "CRITICAL") {
			critCnt++
		}
		if isBinlogUploadFailureFindingKind(f.Kind) {
			uploadFailCnt++
		}
	}
	out.OpenFindingsCount = openCnt
	out.CriticalFindingsCount = critCnt
	out.UploadFailureCount = uploadFailCnt
	return nil
}

// isBinlogUploadFailureFindingKind matches the documented upload-related
// FindingKind constants in BinlogServer/internal/tasks/finding.go.
func isBinlogUploadFailureFindingKind(kind string) bool {
	switch strings.ToUpper(strings.TrimSpace(kind)) {
	case "UPLOAD_UNVERIFIED", "UPLOAD_RECORD_FAILED", "RETRY_LOOP_FAILED":
		return true
	default:
		return false
	}
}

// normalizeBinlogTaskState maps BinlogServer tasks.State lifecycle values
// (BinlogServer/internal/tasks/model.go) without collapsing transitional states
// into stopped or unknown into failure.
func normalizeBinlogTaskState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "running", "active", "streaming":
		return "running"
	case "created":
		return "created"
	case "starting", "leased":
		return "starting"
	case "lease_degraded":
		return "lease_degraded"
	case "rebuilding_file":
		return "rebuilding_file"
	case "retry_backoff", "reconnecting":
		return "retry_backoff"
	case "stopping":
		return "stopping"
	case "stopped", "paused":
		return "stopped"
	case "failed", "error":
		return "failed"
	default:
		return "unknown"
	}
}

// normalizeBinlogReplicationStatus maps BinlogServer replication stream status
// (NORMAL, DELAYED, ABNORMAL, IDLE) strictly separate from task lifecycle state.
func normalizeBinlogReplicationStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "normal":
		return "normal"
	case "delayed":
		return "delayed"
	case "abnormal":
		return "abnormal"
	case "idle":
		return "idle"
	default:
		return "unknown"
	}
}

func decodeSingleJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data after JSON payload")
	}
	return nil
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}
