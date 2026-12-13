package dbdiag

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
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
)

// TiCDCConfig represents the non-secret ticdc_config_json stored on a TiDB target.
type TiCDCConfig struct {
	BaseURL      string `json:"baseUrl"`
	ChangefeedID string `json:"changefeedId"`
	Namespace    string `json:"namespace"`
}

// CollectTiCDCLag fetches sanitized TiCDC HTTP API v2 changefeed lag with
// strict SSRF guards, zero redirects, Proxy: nil, TLS 1.2+ in production,
// lossless uint64 checkpoint_tso decoding (physical ms = int64(tso >> 18)),
// clock-skew protection, and zero raw error messages or sink URIs.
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
	if cfID != "" {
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

	feeds, err := parseTiCDCResponse(body, ns, now.UTC())
	if err != nil {
		out.Status = model.DBDiagExtStatusUnreachable
		return out
	}
	out.Status = model.DBDiagExtStatusAvailable
	out.Changefeeds = feeds
	for _, f := range feeds {
		if out.MaxLagMs == nil || f.LagMs > *out.MaxLagMs {
			v := f.LagMs
			out.MaxLagMs = &v
		}
	}
	return out
}

// DecodeTiCDCTSOLag decodes a lossless uint64 TSO (from JSON number or string)
// into physical timestamp (int64(tso >> 18)) and lag ms against nowUTC,
// flagging clock skew instead of emitting negative lags.
func DecodeTiCDCTSOLag(raw any, nowUTC time.Time) (tso uint64, physicalAt time.Time, lagMs int64, skew bool, ok bool) {
	switch v := raw.(type) {
	case json.Number:
		parsed, err := strconv.ParseUint(strings.TrimSpace(v.String()), 10, 64)
		if err != nil {
			return 0, time.Time{}, 0, false, false
		}
		tso = parsed
	case string:
		parsed, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, time.Time{}, 0, false, false
		}
		tso = parsed
	default:
		return 0, time.Time{}, 0, false, false
	}

	physicalMs := int64(tso >> 18)
	physicalAt = time.UnixMilli(physicalMs).UTC()
	nowMs := nowUTC.UTC().UnixMilli()
	if physicalMs > nowMs+5000 {
		return tso, physicalAt, 0, true, true
	}
	diff := nowMs - physicalMs
	if diff < 0 {
		diff = 0
	}
	return tso, physicalAt, diff, false, true
}

func parseTiCDCResponse(body []byte, defaultNS string, nowUTC time.Time) ([]model.DBDiagTiCDCChangefeed, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}

	var rawItems []map[string]any
	if itemsAny, hasItems := root["items"].([]any); hasItems {
		for _, it := range itemsAny {
			if m, ok := it.(map[string]any); ok {
				rawItems = append(rawItems, m)
			}
		}
	} else if _, hasID := root["id"]; hasID {
		rawItems = append(rawItems, root)
	}

	out := make([]model.DBDiagTiCDCChangefeed, 0, len(rawItems))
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
		tsoVal := m["checkpoint_tso"]
		if tsoVal == nil {
			tsoVal = m["checkpointTso"]
		}
		tso, physAt, lagMs, skew, ok := DecodeTiCDCTSOLag(tsoVal, nowUTC)
		if !ok {
			continue
		}
		out = append(out, model.DBDiagTiCDCChangefeed{
			ChangefeedID:         id,
			Namespace:            ns,
			State:                state,
			CheckpointTSO:        strconv.FormatUint(tso, 10),
			CheckpointPhysicalAt: physAt,
			LagMs:                lagMs,
			ClockSkewDetected:    skew,
		})
		if len(out) >= 50 {
			break
		}
	}
	return out, nil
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
	if trimmed == "" {
		return "", errors.New("empty baseUrl")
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
