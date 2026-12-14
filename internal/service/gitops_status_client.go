package service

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
	"github.com/fan/controlhub/internal/netprobe"
)

// GitOpsCommitStatusInput carries strictly sanitized counts-only status metadata
// for optional commit status writeback. Raw SQL and internal error traces are
// never included.
type GitOpsCommitStatusInput struct {
	Provider       string
	BaseURL        string
	StatusToken    string
	RepoFullName   string
	CommitSHA      string
	State          string // success | failure
	Description    string
	TargetURL      string
	ContextLabel   string
	SSRFPolicy     netprobe.SSRFPolicy
	AllowHTTPTests bool
}

// GitOpsCommitStatusClient sends SSRF-hardened commit status updates.
type GitOpsCommitStatusClient interface {
	PostCommitStatus(ctx context.Context, in GitOpsCommitStatusInput) error
}

// HardenedGitOpsStatusClient implements GitOpsCommitStatusClient using dial-time
// SSRF enforcement, no proxy, no redirects, and strict TLS.
type HardenedGitOpsStatusClient struct {
	timeout time.Duration
}

// NewHardenedGitOpsStatusClient constructs a bounded commit status client.
func NewHardenedGitOpsStatusClient(timeout time.Duration) *HardenedGitOpsStatusClient {
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 5 * time.Second
	}
	return &HardenedGitOpsStatusClient{timeout: timeout}
}

// PostCommitStatus posts a sanitized commit status to GitHub, GitLab, or a
// pinned generic HTTPS status endpoint.
func (c *HardenedGitOpsStatusClient) PostCommitStatus(ctx context.Context, in GitOpsCommitStatusInput) error {
	if strings.TrimSpace(in.StatusToken) == "" {
		return nil
	}
	baseURL := strings.TrimSpace(in.BaseURL)
	if baseURL == "" {
		switch in.Provider {
		case model.GitOpsSQLProviderGitHubActions:
			baseURL = "https://api.github.com"
		default:
			return errors.New("allowedStatusApiBaseUrl is required for non-GitHub commit status writeback")
		}
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("parse status api base url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") && !(in.AllowHTTPTests && strings.EqualFold(u.Scheme, "http")) {
		return errors.New("status api base url must use https")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("status api base url contains disallowed components")
	}
	if err := in.SSRFPolicy.ValidateHostname(u.Hostname()); err != nil {
		return fmt.Errorf("status api host rejected by SSRF policy: %w", err)
	}

	endpointURL, bodyBytes, authHeaderName, authHeaderValue, err := buildGitOpsStatusHTTPRequest(strings.TrimRight(baseURL, "/"), in)
	if err != nil {
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build status request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "ControlHub-GitOps-SQL/1.10")
	if authHeaderName != "" {
		httpReq.Header.Set(authHeaderName, authHeaderValue)
	}
	if in.Provider == model.GitOpsSQLProviderGitHubActions {
		httpReq.Header.Set("Accept", "application/vnd.github+json")
	}

	dialer := in.SSRFPolicy.NewDialer(c.timeout)
	transport := &http.Transport{
		Proxy:                 nil, // Never honor ambient HTTP_PROXY/HTTPS_PROXY.
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          1,
		IdleConnTimeout:       5 * time.Second,
		TLSHandshakeTimeout:   c.timeout,
		ResponseHeaderTimeout: c.timeout,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   c.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("commit status http call failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("commit status endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func buildGitOpsStatusHTTPRequest(baseURL string, in GitOpsCommitStatusInput) (string, []byte, string, string, error) {
	ctxLabel := strings.TrimSpace(in.ContextLabel)
	if ctxLabel == "" {
		ctxLabel = "controlhub/sql-lint"
	}
	desc := strings.TrimSpace(in.Description)
	if len(desc) > 140 {
		desc = desc[:140]
	}
	switch in.Provider {
	case model.GitOpsSQLProviderGitHubActions:
		repoSegs := strings.Split(in.RepoFullName, "/")
		escapedSegs := make([]string, len(repoSegs))
		for i, seg := range repoSegs {
			escapedSegs[i] = url.PathEscape(seg)
		}
		endpoint := fmt.Sprintf("%s/repos/%s/statuses/%s", baseURL, strings.Join(escapedSegs, "/"), url.PathEscape(in.CommitSHA))
		payload := map[string]any{
			"state":       in.State,
			"context":     ctxLabel,
			"description": desc,
		}
		if strings.TrimSpace(in.TargetURL) != "" {
			payload["target_url"] = in.TargetURL
		}
		b, err := json.Marshal(payload)
		return endpoint, b, "Authorization", "Bearer " + in.StatusToken, err

	case model.GitOpsSQLProviderGitLabCI:
		state := in.State
		if state == "failure" {
			state = "failed"
		}
		endpoint := fmt.Sprintf("%s/api/v4/projects/%s/statuses/%s", baseURL, url.PathEscape(in.RepoFullName), url.PathEscape(in.CommitSHA))
		payload := map[string]any{
			"state":       state,
			"name":        ctxLabel,
			"description": desc,
		}
		if strings.TrimSpace(in.TargetURL) != "" {
			payload["target_url"] = in.TargetURL
		}
		b, err := json.Marshal(payload)
		return endpoint, b, "PRIVATE-TOKEN", in.StatusToken, err

	default:
		endpoint := baseURL + "/statuses"
		payload := map[string]any{
			"repoFullName": in.RepoFullName,
			"commitSha":    in.CommitSHA,
			"state":        in.State,
			"context":      ctxLabel,
			"description":  desc,
			"targetUrl":    in.TargetURL,
		}
		b, err := json.Marshal(payload)
		return endpoint, b, "Authorization", "Bearer " + in.StatusToken, err
	}
}
