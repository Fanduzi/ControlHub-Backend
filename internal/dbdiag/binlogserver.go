package dbdiag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// BinlogServerConfig represents the non-secret binlog_server_config_json stored
// on a MySQL/Percona/MariaDB diagnostic target. Credentials are NEVER stored
// here; authentication comes strictly from server-side environment config.
type BinlogServerConfig struct {
	BaseURL    string `json:"baseUrl"`
	LookupHost string `json:"lookupHost"`
	LookupPort int    `json:"lookupPort"`
	TaskID     string `json:"taskId"`
}

// CollectBinlogServerBackup queries an optional read-only BinlogServer instance
// for MySQL/Percona/MariaDB backup status, strictly enforcing SSRF guards,
// Proxy: nil, zero redirects, <= 5s timeout, TLS 1.2+ in production, <= 256 KiB
// response caps, and server-side-only authentication.
//
// Only sanitized summary fields are projected; raw errors, paths, and tokens
// are never returned.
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
		resolvedID := extractBinlogTaskID(body)
		if resolvedID == "" {
			out.Status = model.DBDiagExtStatusNotFound
			return out
		}
		taskID = resolvedID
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
	parseBinlogReplication(repBody, out)

	// 2. /api/tasks/{id}/window (optional; tolerate 404 without discarding replication)
	winBody, winStatus := doBinlogServerGET(ctx, client, base+"/api/tasks/"+escapedID+"/window", policy, authToken, authHeader)
	if winStatus == model.DBDiagExtStatusAvailable {
		parseBinlogWindow(winBody, out)
	} else if winStatus == model.DBDiagExtStatusDenied {
		out.Status = model.DBDiagExtStatusDenied
		return out
	}

	// 3. /api/tasks/{id}/findings (count open/critical findings ONLY; never copy raw messages!)
	findBody, findStatus := doBinlogServerGET(ctx, client, base+"/api/tasks/"+escapedID+"/findings", policy, authToken, authHeader)
	if findStatus == model.DBDiagExtStatusAvailable {
		parseBinlogFindings(findBody, out)
	} else if findStatus == model.DBDiagExtStatusDenied {
		out.Status = model.DBDiagExtStatusDenied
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

func extractBinlogTaskID(body []byte) string {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return ""
	}
	if id := stringFromMap(m, "taskId", "task_id", "id"); id != "" {
		return id
	}
	if taskObj, ok := m["task"].(map[string]any); ok {
		return stringFromMap(taskObj, "taskId", "task_id", "id")
	}
	return ""
}

func parseBinlogReplication(body []byte, out *model.DBDiagBinlogBackup) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return
	}
	out.TaskState = normalizeBinlogTaskState(stringFromMap(m, "taskState", "task_state", "state", "status"))
	out.WorkerID = sanitizeBoundedText(stringFromMap(m, "workerId", "worker_id", "ownerWorkerId", "owner_worker_id"), 64)
	if lag, ok := int64FromMap(m, "lagSeconds", "lag_seconds"); ok && lag >= 0 {
		out.LagSeconds = &lag
	}
	if ts, ok := timeFromMap(m, "lastEventAt", "last_event_at"); ok {
		out.LastEventAt = &ts
	}
	if fails, ok := int64FromMap(m, "uploadFailureCount", "upload_failure_count", "uploadFailures", "upload_failures"); ok && fails >= 0 {
		out.UploadFailureCount = int(fails)
	}
}

func parseBinlogWindow(body []byte, out *model.DBDiagBinlogBackup) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return
	}
	if ts, ok := timeFromMap(m, "windowStartAt", "window_start_at", "startAt", "start_at", "earliestAt", "earliest_at"); ok {
		out.WindowStartAt = &ts
	}
	if ts, ok := timeFromMap(m, "windowEndAt", "window_end_at", "endAt", "end_at", "latestAt", "latest_at"); ok {
		out.WindowEndAt = &ts
	}
	if fails, ok := int64FromMap(m, "uploadFailureCount", "upload_failure_count", "uploadFailures", "upload_failures"); ok && fails >= 0 && out.UploadFailureCount == 0 {
		out.UploadFailureCount = int(fails)
	}
}

func parseBinlogFindings(body []byte, out *model.DBDiagBinlogBackup) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return
	}
	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case map[string]any:
		if arr, ok := v["items"].([]any); ok {
			items = arr
		} else if arr, ok := v["findings"].([]any); ok {
			items = arr
		}
	}
	openCnt := 0
	critCnt := 0
	for _, elem := range items {
		fm, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(stringFromMap(fm, "status", "state")))
		if st == "resolved" || st == "closed" {
			continue
		}
		openCnt++
		sev := strings.ToLower(strings.TrimSpace(stringFromMap(fm, "severity", "level")))
		if sev == "critical" || sev == "error" || sev == "high" {
			critCnt++
		}
	}
	out.OpenFindingsCount = openCnt
	out.CriticalFindingsCount = critCnt
}

func normalizeBinlogTaskState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "running", "active", "streaming":
		return "running"
	case "starting", "reconnecting", "leased":
		return "starting"
	case "stopped", "paused", "idle":
		return "stopped"
	case "failed", "error":
		return "failed"
	default:
		return "unknown"
	}
}

func int64FromMap(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i, true
			}
			if f, err := n.Float64(); err == nil {
				return int64(f), true
			}
		case string:
			if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
				return i, true
			}
		}
	}
	return 0, false
}

func timeFromMap(m map[string]any, keys ...string) (time.Time, bool) {
	for _, k := range keys {
		raw := strings.TrimSpace(stringFromMap(m, k))
		if raw == "" {
			continue
		}
		if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return ts.UTC(), true
		}
		if ts, err := time.Parse(time.RFC3339, raw); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}
