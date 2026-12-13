package dbdiag

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxExtHTTPBodyBytes = 256 * 1024
	extHTTPTimeout      = 5 * time.Second
	maxTiCDCDisplayRows = 50
)

// TiCDCConfig represents the non-secret ticdc_config_json stored on a TiDB target.
type TiCDCConfig struct {
	BaseURL      string `json:"baseUrl"`
	ChangefeedID string `json:"changefeedId,omitempty"`
	Namespace    string `json:"namespace,omitempty"`
}

// ValidateAndCanonicalizeTiCDCConfig strictly decodes ticdc_config_json
// (rejecting unknown fields, embedded secrets, invalid URL components, and
// SSRF/TLS violations) and returns canonical JSON.
func ValidateAndCanonicalizeTiCDCConfig(raw []byte, policy DSNPolicy) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) > model.MaxDBDiagConfigJSONBytes {
		return nil, fmt.Errorf("ticdcConfig exceeds maximum size of %d bytes", model.MaxDBDiagConfigJSONBytes)
	}
	var cfg TiCDCConfig
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.New("ticdcConfig must be a valid JSON object with only baseUrl, changefeedId, namespace")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("ticdcConfig must contain a single JSON object")
	}
	baseURL, err := validateHardenedExtBaseURL(cfg.BaseURL, policy)
	if err != nil {
		return nil, fmt.Errorf("ticdcConfig.baseUrl: %w", err)
	}
	cfg.BaseURL = baseURL
	cfg.ChangefeedID = strings.TrimSpace(cfg.ChangefeedID)
	if len(cfg.ChangefeedID) > 128 || hasControlChars(cfg.ChangefeedID) || strings.ContainsAny(cfg.ChangefeedID, "/\\?#") {
		return nil, errors.New("ticdcConfig.changefeedId is invalid")
	}
	cfg.Namespace = strings.TrimSpace(cfg.Namespace)
	if len(cfg.Namespace) > 64 || hasControlChars(cfg.Namespace) || strings.ContainsAny(cfg.Namespace, "/\\?#") {
		return nil, errors.New("ticdcConfig.namespace is invalid")
	}
	canonical, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(canonical), nil
}

// CollectTiCDCLag fetches sanitized TiCDC HTTP API v2 changefeed lag with
// strict SSRF guards, zero redirects, Proxy: nil, TLS 1.2+ in production,
// lossless uint64 decoding for both list (checkpoint_tso) and single-feed
// (checkpoint_ts) responses, zero/absent/skew exclusion from measured lag,
// full-fleet max aggregation before capping display to 50 rows, and zero raw
// error messages or sink URIs.
func CollectTiCDCLag(
	ctx context.Context,
	rawConfig []byte,
	policy DSNPolicy,
	bearerToken string,
	now time.Time,
) *model.DBDiagTiCDCSummary {
	out := &model.DBDiagTiCDCSummary{
		Status:      model.DBDiagExtStatusUnconfigured,
		Changefeeds: []model.DBDiagTiCDCChangefeed{},
	}
	trimmed := bytes.TrimSpace(rawConfig)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return out
	}

	var cfg TiCDCConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}
	baseURL, err := validateHardenedExtBaseURL(cfg.BaseURL, policy)
	if err != nil {
		out.Status = model.DBDiagExtStatusDenied
		return out
	}

	ns := strings.TrimSpace(cfg.Namespace)
	if ns == "" {
		ns = "default"
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/api/v2/changefeeds"
	cfID := strings.TrimSpace(cfg.ChangefeedID)
	singleFeed := cfID != ""
	if singleFeed {
		endpoint += "/" + url.PathEscape(cfID)
	}
	endpoint += "?namespace=" + url.QueryEscape(ns)

	client := newHardenedExtHTTPClient(policy)
	reqCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.MaxTimeout, extHTTPTimeout))
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(bearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := client.Do(req)
	if err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		out.Status = model.DBDiagExtStatusDenied
		return out
	}
	if resp.StatusCode == http.StatusNotFound {
		out.Status = model.DBDiagExtStatusNotFound
		return out
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}

	body, err := readBoundedHTTPBody(resp.Body, maxExtHTTPBodyBytes)
	if err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}

	parsed, err := parseTiCDCResponse(body, ns, singleFeed, now.UTC())
	if err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}
	parsed.Status = model.DBDiagExtStatusAvailable
	return parsed
}

// DecodeTiCDCTSOLag decodes a lossless uint64 TSO (from JSON number or string)
// into physical timestamp (int64(tso >> 18)) and measured lag ms against nowUTC.
// Zero, missing, or invalid checkpoints return ok=false so absent checkpoints
// are never converted into 1970-era critical lag. Clock-skewed checkpoints
// (physicalMs > nowMs) return skew=true and lagMs=nil rather than fabricating 0.
func DecodeTiCDCTSOLag(raw any, nowUTC time.Time) (tso uint64, physicalAt *time.Time, lagMs *int64, skew bool, ok bool) {
	switch v := raw.(type) {
	case json.Number:
		parsed, err := strconv.ParseUint(strings.TrimSpace(v.String()), 10, 64)
		if err != nil {
			return 0, nil, nil, false, false
		}
		tso = parsed
	case string:
		parsed, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, nil, nil, false, false
		}
		tso = parsed
	default:
		return 0, nil, nil, false, false
	}

	// In TiFlow API v2 list responses, missing checkpoints serialize as 0.
	if tso == 0 {
		return 0, nil, nil, false, false
	}
	physicalMs := int64(tso >> 18)
	if physicalMs <= 0 {
		return 0, nil, nil, false, false
	}
	ts := time.UnixMilli(physicalMs).UTC()
	nowMs := nowUTC.UTC().UnixMilli()
	if physicalMs > nowMs {
		return tso, &ts, nil, true, true
	}
	diff := nowMs - physicalMs
	return tso, &ts, &diff, false, true
}

func parseTiCDCResponse(body []byte, defaultNS string, singleFeed bool, nowUTC time.Time) (*model.DBDiagTiCDCSummary, error) {
	var root map[string]any
	if err := decodeSingleJSON(body, &root); err != nil || root == nil {
		return nil, errors.New("malformed TiCDC response payload")
	}

	var rawItems []map[string]any
	if singleFeed {
		if strings.TrimSpace(stringFromMap(root, "id", "changefeed_id", "changefeedId")) == "" {
			return nil, errors.New("malformed TiCDC single-feed payload: missing id")
		}
		rawItems = []map[string]any{root}
	} else {
		itemsRaw, hasItems := root["items"]
		if !hasItems {
			return nil, errors.New("malformed TiCDC list payload: missing items")
		}
		if itemsRaw != nil {
			arr, ok := itemsRaw.([]any)
			if !ok {
				return nil, errors.New("malformed TiCDC list payload: items must be an array")
			}
			for _, it := range arr {
				m, mOK := it.(map[string]any)
				if !mOK {
					return nil, errors.New("malformed TiCDC list item")
				}
				rawItems = append(rawItems, m)
			}
		}
	}

	summary := &model.DBDiagTiCDCSummary{
		Changefeeds: make([]model.DBDiagTiCDCChangefeed, 0, min(len(rawItems), maxTiCDCDisplayRows)),
	}

	for _, m := range rawItems {
		id := sanitizeBoundedText(stringFromMap(m, "id", "changefeed_id", "changefeedId"), maxSanitizedFieldLength)
		if id == "" {
			continue
		}
		ns := sanitizeBoundedText(stringFromMap(m, "namespace"), 64)
		if ns == "" {
			ns = defaultNS
		}
		state := normalizeTiCDCState(stringFromMap(m, "state"))

		// TiFlow v7.5 & v8.5: single-feed uses checkpoint_ts; list uses checkpoint_tso.
		tsoVal := m["checkpoint_ts"]
		if tsoVal == nil {
			tsoVal = m["checkpoint_tso"]
		}
		if tsoVal == nil {
			tsoVal = m["checkpointTso"]
		}
		tso, physAt, lagMs, skew, hasCheckpoint := DecodeTiCDCTSOLag(tsoVal, nowUTC)

		summary.TotalChangefeeds++
		if state == "failed" || state == "stopped" {
			summary.FailedOrStoppedCount++
		} else if state == "warning" {
			summary.WarningCount++
		}
		if skew {
			summary.ClockSkewCount++
		}
		if lagMs != nil {
			if summary.MaxLagMs == nil || *lagMs > *summary.MaxLagMs {
				v := *lagMs
				summary.MaxLagMs = &v
			}
		}

		if len(summary.Changefeeds) < maxTiCDCDisplayRows {
			cf := model.DBDiagTiCDCChangefeed{
				ChangefeedID:         id,
				Namespace:            ns,
				State:                state,
				CheckpointPhysicalAt: physAt,
				LagMs:                lagMs,
				ClockSkewDetected:    skew,
			}
			if hasCheckpoint {
				cf.CheckpointTSO = strconv.FormatUint(tso, 10)
			}
			summary.Changefeeds = append(summary.Changefeeds, cf)
		} else {
			summary.Truncated = true
		}
	}
	return summary, nil
}

func normalizeTiCDCState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "normal":
		return "normal"
	case "stopped":
		return "stopped"
	case "failed", "error":
		return "failed"
	case "warning", "pending", "removing":
		return "warning"
	default:
		return "unknown"
	}
}

func validateHardenedExtBaseURL(raw string, policy DSNPolicy) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 2048 || hasControlChars(trimmed) {
		return "", errors.New("empty or invalid baseUrl")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", errors.New("unsupported scheme")
	}
	if policy.IsProduction && scheme != "https" {
		return "", ErrDSNTLSRequired
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("userinfo, query, and fragment forbidden in baseUrl")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", errors.New("empty host")
	}
	if p := u.Port(); p != "" {
		portNum, pErr := strconv.Atoi(p)
		if pErr != nil || portNum < 1 || portNum > 65535 {
			return "", errors.New("invalid port")
		}
	}
	if err := policy.SSRF.ValidateHostname(host); err != nil {
		return "", ErrDSNTargetBlocked
	}
	return u.String(), nil
}

func newHardenedExtHTTPClient(policy DSNPolicy) *http.Client {
	timeout := clampDuration(policy.MaxTimeout, extHTTPTimeout)
	dialer := policy.SSRF.NewDialer(timeout)
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: timeout,
		DisableKeepAlives:   true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func readBoundedHTTPBody(r io.Reader, maxBytes int64) ([]byte, error) {
	limited := io.LimitReader(r, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, errors.New("response body exceeds limit")
	}
	return raw, nil
}

func stringFromMap(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch s := v.(type) {
			case string:
				if strings.TrimSpace(s) != "" {
					return s
				}
			case json.Number:
				return s.String()
			}
		}
	}
	return ""
}
