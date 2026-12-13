package ddlrunner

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
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxControlHubResponseBytes = 2 << 20 // 2 MiB
	defaultHTTPTimeout         = 30 * time.Second
)

// ControlHubClient defines the authenticated pull-mode control-plane contract
// used by the DDL runner daemon.
type ControlHubClient interface {
	Heartbeat(ctx context.Context, req model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error)
	Claim(ctx context.Context) (model.DDLRunnerClaimedJob, error)
	RenewLease(ctx context.Context, execID uint64, req model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error)
	Complete(ctx context.Context, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error)
}

// ClientConfig configures the HTTPS pull-mode ControlHub client.
type ClientConfig struct {
	BaseURL               string
	Token                 string
	ImageDigest           string
	AllowInsecureLocalDev bool
	HTTPTimeout           time.Duration
	TLSConfig             *tls.Config
}

// APIError captures a structured non-2xx error returned by ControlHub.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("controlhub api error (status=%d, code=%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("controlhub api error (status=%d): %s", e.StatusCode, e.Message)
}

// IsLeaseLost reports whether err indicates the runner's execution lease was
// superseded, expired, or revoked by ControlHub.
func IsLeaseLost(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Code == "sql_exec_invalid_state" || apiErr.Code == "sql_exec_lease_lost" || apiErr.Code == "ddl_runner_digest_mismatch" {
		return true
	}
	return apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusConflict
}

// Client talks to ControlHub's /ddl-runner/... endpoints using chdr_* bearer auth.
type Client struct {
	baseURL     string
	token       string
	imageDigest string
	httpClient  *http.Client
}

// NewClient validates cfg and returns an HTTPS-pinned, redirect-disabled pull client.
func NewClient(cfg ClientConfig) (*Client, error) {
	baseURL, err := validateControlHubBaseURL(cfg.BaseURL, cfg.AllowInsecureLocalDev)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(cfg.Token)
	if !model.IsValidDDLRunnerToken(token) {
		return nil, fmt.Errorf("runner token must match chdr_<64-lower-hex>")
	}
	digest, err := model.ValidateDDLRunnerImageDigest(cfg.ImageDigest)
	if err != nil {
		return nil, err
	}

	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.TLSConfig != nil {
		tlsCfg = cfg.TLSConfig.Clone()
		if tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	}

	transport := &http.Transport{
		Proxy:                 nil,
		TLSClientConfig:       tlsCfg,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &Client{
		baseURL:     baseURL,
		token:       token,
		imageDigest: digest,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func validateControlHubBaseURL(raw string, allowInsecure bool) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", fmt.Errorf("controlhub url is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid controlhub url: %w", err)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("controlhub url must include a host")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("controlhub url must not contain embedded credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("controlhub url must not contain query or fragment")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !allowInsecure {
			return "", fmt.Errorf("controlhub url must use https unless --allow-insecure-local-dev is explicitly enabled")
		}
	default:
		return "", fmt.Errorf("controlhub url scheme %q is not supported", parsed.Scheme)
	}
	return trimmed, nil
}

// Heartbeat posts runner liveness and tool versions to POST /ddl-runner/heartbeat.
func (c *Client) Heartbeat(ctx context.Context, req model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error) {
	var resp model.DDLRunnerHeartbeatResponse
	if err := c.doJSON(ctx, http.MethodPost, "/ddl-runner/heartbeat", req, &resp); err != nil {
		return model.DDLRunnerHeartbeatResponse{}, err
	}
	return resp, nil
}

// Claim polls POST /ddl-runner/claim for one eligible queued execution or flashback job.
func (c *Client) Claim(ctx context.Context) (model.DDLRunnerClaimedJob, error) {
	var resp model.DDLRunnerClaimedJob
	if err := c.doJSON(ctx, http.MethodPost, "/ddl-runner/claim", struct{}{}, &resp); err != nil {
		return model.DDLRunnerClaimedJob{}, err
	}
	return resp, nil
}

// RenewLease renews the execution lease and polls pending control/freeze state.
func (c *Client) RenewLease(ctx context.Context, execID uint64, req model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error) {
	var resp model.DDLRunnerLeaseResponse
	path := fmt.Sprintf("/ddl-runner/executions/%d/lease", execID)
	if err := c.doJSON(ctx, http.MethodPost, path, req, &resp); err != nil {
		return model.DDLRunnerLeaseResponse{}, err
	}
	return resp, nil
}

// Complete reports the terminal outcome for a claimed execution or flashback job.
func (c *Client) Complete(ctx context.Context, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	var resp model.DDLRunnerCompleteResponse
	path := fmt.Sprintf("/ddl-runner/executions/%d/complete", execID)
	if err := c.doJSON(ctx, http.MethodPost, path, req, &resp); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, payload any, out any) error {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.imageDigest != "" {
		req.Header.Set(model.DDLRunnerImageDigestHeader, c.imageDigest)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("controlhub request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	limited := io.LimitReader(resp.Body, maxControlHubResponseBytes+1)
	rawResp, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("read controlhub response: %w", err)
	}
	if len(rawResp) > maxControlHubResponseBytes {
		return fmt.Errorf("controlhub response exceeded %d bytes", maxControlHubResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		var errPayload struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(rawResp, &errPayload) == nil && (errPayload.Error != "" || errPayload.Message != "") {
			apiErr.Code = errPayload.Error
			apiErr.Message = errPayload.Message
		} else {
			apiErr.Message = strings.TrimSpace(string(rawResp))
		}
		return apiErr
	}

	if out != nil && len(rawResp) > 0 {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return fmt.Errorf("decode controlhub response: %w", err)
		}
	}
	return nil
}
