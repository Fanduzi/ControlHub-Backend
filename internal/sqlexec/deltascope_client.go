package sqlexec

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

const (
	maxDeltaScopeRespBytes = 512 * 1024 // 512 KiB strict cap
	maxDeltaScopeTimeout   = 5 * time.Second
)

var semverExtractRE = regexp.MustCompile(`(\d+\.\d+\.\d+)`)

// DeltaScopeClientConfig configures the optional SSRF-guarded HTTP adapter
// calling DeltaScope Server POST /v1/audit.
type DeltaScopeClientConfig struct {
	BaseURL      string
	Preset       string
	Timeout      time.Duration
	APIToken     string
	IsProduction bool
	SSRF         netprobe.SSRFPolicy
}

// DeltaScopeClient performs optional HTTP SQL audits against a running
// deltascope-server instance without importing DeltaScope as a Go module.
type DeltaScopeClient struct {
	cfg DeltaScopeClientConfig
}

// NewDeltaScopeClient constructs an optional DeltaScope Server HTTP client.
func NewDeltaScopeClient(cfg DeltaScopeClientConfig) *DeltaScopeClient {
	if strings.TrimSpace(cfg.Preset) == "" {
		cfg.Preset = "safety"
	}
	if cfg.Timeout <= 0 || cfg.Timeout > maxDeltaScopeTimeout {
		cfg.Timeout = 3 * time.Second
	}
	return &DeltaScopeClient{cfg: cfg}
}

type deltaScopeAuditRequest struct {
	SQL           string `json:"sql"`
	Dialect       string `json:"dialect,omitempty"`
	Schema        string `json:"schema,omitempty"`
	Preset        string `json:"preset,omitempty"`
	TargetVersion string `json:"target_version,omitempty"`
}

type deltaScopeAuditResponse struct {
	Verdict  string `json:"verdict"`
	Coverage struct {
		Status string `json:"status"`
	} `json:"coverage"`
	Summary struct {
		Statements int `json:"statements"`
		Blockers   int `json:"blockers"`
		Warnings   int `json:"warnings"`
		Notices    int `json:"notices"`
		Suppressed int `json:"suppressed"`
	} `json:"summary"`
	Statements []struct {
		Index    int                    `json:"index"`
		Findings []deltaScopeRawFinding `json:"findings"`
	} `json:"statements"`
	GlobalFindings []deltaScopeRawFinding `json:"global_findings"`
}

type deltaScopeRawFinding struct {
	RuleID         string `json:"rule_id"`
	Level          string `json:"level"`
	Message        string `json:"message"`
	StatementIndex int    `json:"statement_index"`
	Suggestion     string `json:"suggestion"`
}

// Audit calls POST <baseURL>/v1/audit when configured, enforcing SSRF,
// Proxy: nil, zero redirects, TLS 1.2+ in production, <= 5s timeout, and a
// <= 512 KiB response cap. When unconfigured, returns status="not_configured".
func (c *DeltaScopeClient) Audit(
	ctx context.Context,
	sqlText, dialect, schemaName, engineVersion string,
) *model.SQLExecExternalAudit {
	if c == nil || strings.TrimSpace(c.cfg.BaseURL) == "" {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "not_configured",
		}
	}

	baseURL, err := validateDeltaScopeBaseURL(c.cfg.BaseURL, c.cfg.IsProduction, c.cfg.SSRF)
	if err != nil {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "denied",
			Preset:   c.cfg.Preset,
		}
	}

	reqBody := deltaScopeAuditRequest{
		SQL:           sqlText,
		Dialect:       normalizeDeltaScopeDialect(dialect),
		Schema:        strings.TrimSpace(schemaName),
		Preset:        c.cfg.Preset,
		TargetVersion: extractDeltaScopeSemver(engineVersion),
	}
	payloadBytes, err := json.Marshal(reqBody)
	if err != nil {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}

	timeout := c.cfg.Timeout
	if timeout <= 0 || timeout > maxDeltaScopeTimeout {
		timeout = 3 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/audit"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(c.cfg.APIToken); tok != "" {
		// DeltaScope HTTP adapter authenticates callers via X-API-Key.
		req.Header.Set("X-API-Key", tok)
	}

	client := newDeltaScopeHTTPClient(c.cfg.SSRF, timeout)
	resp, err := client.Do(req)
	if err != nil {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "denied",
			Preset:   c.cfg.Preset,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}

	body, err := readBoundedBody(resp.Body, maxDeltaScopeRespBytes)
	if err != nil {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}

	var raw deltaScopeAuditResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}

	verdict := normalizeDeltaScopeVerdict(raw.Verdict)
	if verdict == "" {
		return &model.SQLExecExternalAudit{
			Provider: "deltascope",
			Status:   "unreachable",
			Preset:   c.cfg.Preset,
		}
	}

	findings := make([]model.SQLExecExternalAuditFinding, 0)
	truncated := false
	appendFinding := func(idx int, f deltaScopeRawFinding) {
		if len(findings) >= model.MaxSQLExecExternalAuditFinding {
			truncated = true
			return
		}
		stmtIdx := f.StatementIndex
		if stmtIdx == 0 && idx > 0 {
			stmtIdx = idx
		}
		findings = append(findings, model.SQLExecExternalAuditFinding{
			RuleID:         sanitizeBoundedASCII(f.RuleID, 128),
			Level:          normalizeDeltaScopeLevel(f.Level),
			StatementIndex: stmtIdx,
			Message:        sanitizeBoundedText(f.Message, 300),
			Suggestion:     sanitizeBoundedText(f.Suggestion, 300),
		})
	}
	for _, f := range raw.GlobalFindings {
		appendFinding(0, f)
	}
	for _, st := range raw.Statements {
		for _, f := range st.Findings {
			appendFinding(st.Index, f)
		}
	}

	return &model.SQLExecExternalAudit{
		Provider:       "deltascope",
		Status:         "audited",
		Preset:         c.cfg.Preset,
		Verdict:        verdict,
		CoverageStatus: sanitizeBoundedASCII(raw.Coverage.Status, 32),
		Summary: &model.SQLExecExternalAuditSummary{
			Statements: raw.Summary.Statements,
			Blockers:   raw.Summary.Blockers,
			Warnings:   raw.Summary.Warnings,
			Notices:    raw.Summary.Notices,
			Suppressed: raw.Summary.Suppressed,
		},
		Findings:  findings,
		Truncated: truncated,
	}
}

func validateDeltaScopeBaseURL(raw string, isProduction bool, ssrf netprobe.SSRFPolicy) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") ||
		strings.TrimSpace(u.Hostname()) == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("invalid deltascope base url")
	}
	if isProduction && u.Scheme != "https" {
		return "", errors.New("https required in production")
	}
	if err := ssrf.ValidateHostname(u.Hostname()); err != nil {
		return "", err
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func newDeltaScopeHTTPClient(ssrf netprobe.SSRFPolicy, timeout time.Duration) *http.Client {
	dialer := ssrf.NewDialer(timeout)
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   false,
		DisableKeepAlives:   true,
		MaxIdleConns:        1,
		TLSHandshakeTimeout: timeout,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("response exceeds size cap")
	}
	return data, nil
}

func normalizeDeltaScopeDialect(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineTiDB:
		return "tidb"
	case model.DBExecEnginePostgreSQL:
		return "postgresql"
	default:
		return "mysql"
	}
}

func extractDeltaScopeSemver(version string) string {
	m := semverExtractRE.FindStringSubmatch(strings.TrimSpace(version))
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}

func normalizeDeltaScopeVerdict(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "pass":
		return "pass"
	case "review":
		return "review"
	case "reject":
		return "reject"
	default:
		return ""
	}
}

func normalizeDeltaScopeLevel(l string) string {
	switch strings.ToLower(strings.TrimSpace(l)) {
	case "blocker":
		return "blocker"
	case "warning":
		return "warning"
	case "notice":
		return "notice"
	default:
		return "notice"
	}
}

func sanitizeBoundedASCII(s string, maxLen int) string {
	trimmed := strings.TrimSpace(s)
	var b strings.Builder
	for i := 0; i < len(trimmed) && b.Len() < maxLen; i++ {
		ch := trimmed[i]
		if ch >= 0x20 && ch < 0x7f {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func sanitizeBoundedText(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	var b strings.Builder
	n := 0
	for _, r := range trimmed {
		if r < 0x20 && r != ' ' {
			continue
		}
		if r == 0x7f {
			continue
		}
		if n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
