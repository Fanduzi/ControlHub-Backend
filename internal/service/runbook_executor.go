package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

// RunbookDispatchOutcome captures the redacted, bounded result of executing one
// claimed runbook outside any database transaction ([W1-P0-9]).
type RunbookDispatchOutcome struct {
	FinalStatus   string
	HTTPStatus    *int
	OutputSummary string
	ErrorCode     string
}

// RunbookExecutor executes safe, typed runbook actions against webhook,
// k8s_api, or ci_pipeline targets with strict SSRF protection, TLS 1.2+ CA
// pinning, zero redirects, zero retries, bounded timeouts (<= 15s), and
// secret-scrubbed response summaries ([W1-P0-8], [W1-P0-9]).
// STRICT ZERO RAW SSH / ARBITRARY SHELL!
type RunbookExecutor struct {
	keyring              *credvault.Keyring
	allowPrivateWebhooks bool
	clock                Clock
}

// NewRunbookExecutor constructs a RunbookExecutor.
func NewRunbookExecutor(keyring *credvault.Keyring, allowPrivateWebhooks bool, clock Clock) *RunbookExecutor {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &RunbookExecutor{
		keyring:              keyring,
		allowPrivateWebhooks: allowPrivateWebhooks,
		clock:                clock,
	}
}

// Execute dispatches one already-claimed (status=running) execution outside any
// MySQL transaction. Never retries mutating calls.
func (e *RunbookExecutor) Execute(ctx context.Context, claimed *ClaimedRunbookExecution) RunbookDispatchOutcome {
	if claimed == nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "invalid_claimed_execution"}
	}
	actionKind := claimed.RunbookVersion.ActionKind
	if actionKind == model.RunbookActionSOPOnly {
		return RunbookDispatchOutcome{
			FinalStatus:   model.RunbookExecStatusSucceeded,
			OutputSummary: fmt.Sprintf("SOP %s v%d acknowledged and recorded as completed.", claimed.Execution.RunbookSlug, claimed.Execution.RunbookVersion),
		}
	}
	if claimed.Target == nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "runbook_target_missing"}
	}

	var plainSecret string
	if claimed.Target.SecretCiphertext != "" {
		if e.keyring == nil {
			return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "vault_keyring_unavailable"}
		}
		sec, err := e.keyring.Decrypt(runbookTargetSecretAADPrefix+claimed.Target.SecretRef, claimed.Target.SecretCiphertext)
		if err != nil {
			return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "target_secret_decrypt_failed"}
		}
		plainSecret = sec
	}

	switch actionKind {
	case model.RunbookActionWebhookCall:
		return e.executeWebhook(ctx, claimed, plainSecret)
	case model.RunbookActionK8sRolloutRestart,
		model.RunbookActionK8sScaleDeployment,
		model.RunbookActionK8sCordonNode,
		model.RunbookActionK8sUncordonNode:
		return e.executeK8s(ctx, claimed, plainSecret)
	case model.RunbookActionCIDispatch:
		return e.executeCIDispatch(ctx, claimed, plainSecret)
	default:
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "unsupported_action_kind"}
	}
}

func (e *RunbookExecutor) executeWebhook(ctx context.Context, claimed *ClaimedRunbookExecution, secret string) RunbookDispatchOutcome {
	cfg := claimed.Target.Config.Webhook
	if cfg == nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "invalid_target_config"}
	}
	if _, err := webhook.ValidateURL(cfg.URL, e.allowPrivateWebhooks); err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "webhook_url_forbidden"}
	}
	timeout := time.Duration(normalizeTargetTimeout(cfg.TimeoutSeconds)) * time.Second
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	envelope := map[string]any{
		"executionKey":   claimed.Execution.ExecutionKey,
		"runbookSlug":    claimed.Execution.RunbookSlug,
		"runbookVersion": claimed.Execution.RunbookVersion,
		"actionKind":     claimed.RunbookVersion.ActionKind,
		"params":         claimed.Execution.Params,
		"staticPayload":  claimed.RunbookVersion.ActionConfig.StaticPayload,
		"resourceId":     claimed.Execution.ResourceID,
		"dispatchedAt":   e.clock.Now().UTC().Format(time.RFC3339),
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "payload_encode_failed"}
	}

	req, err := http.NewRequestWithContext(reqCtx, cfg.Method, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "request_build_failed"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ControlHub-RunbookExecutor/1.3")
	req.Header.Set("X-ControlHub-Execution-Key", claimed.Execution.ExecutionKey)
	switch cfg.AuthMode {
	case model.RunbookWebhookAuthBearer:
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
	case model.RunbookWebhookAuthHMACSHA256:
		if secret != "" {
			ts := strconv.FormatInt(e.clock.Now().UTC().Unix(), 10)
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write([]byte(ts + "."))
			mac.Write(body)
			req.Header.Set("X-ControlHub-Timestamp", ts)
			req.Header.Set("X-ControlHub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
	}

	client := webhook.NewSafeHTTPClient(timeout, e.allowPrivateWebhooks)
	return performBoundedRunbookHTTP(client, req, secret)
}

func (e *RunbookExecutor) executeK8s(ctx context.Context, claimed *ClaimedRunbookExecution, secret string) RunbookDispatchOutcome {
	cfg := claimed.Target.Config.K8sAPI
	if cfg == nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "invalid_target_config"}
	}
	if err := validateHTTPSInternalSafeURL("serverUrl", cfg.ServerURL, e.allowPrivateWebhooks); err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "k8s_server_url_forbidden"}
	}

	endpoint, contentType, patchBody, err := buildK8sPatchRequest(claimed.RunbookVersion.ActionKind, claimed.RunbookVersion.ActionConfig, cfg, claimed.Execution.Params, e.clock.Now().UTC())
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "k8s_action_validation_failed", OutputSummary: err.Error()}
	}

	timeout := time.Duration(normalizeTargetTimeout(cfg.TimeoutSeconds)) * time.Second
	client, err := newPinnedInternalHTTPClient(cfg.CACertPEM, timeout, e.allowPrivateWebhooks)
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "k8s_tls_config_failed"}
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPatch, strings.TrimRight(cfg.ServerURL, "/")+endpoint, bytes.NewReader(patchBody))
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "request_build_failed"}
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ControlHub-RunbookExecutor/1.3")
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	return performBoundedRunbookHTTP(client, req, secret)
}

func (e *RunbookExecutor) executeCIDispatch(ctx context.Context, claimed *ClaimedRunbookExecution, secret string) RunbookDispatchOutcome {
	cfg := claimed.Target.Config.CIPipeline
	if cfg == nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "invalid_target_config"}
	}
	if secret == "" {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "ci_auth_secret_missing"}
	}

	targetURL, body, headers, err := buildCIDispatchRequest(cfg, claimed.RunbookVersion.ActionConfig, claimed.Execution.Params, secret)
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "ci_action_validation_failed", OutputSummary: err.Error()}
	}

	timeout := time.Duration(normalizeTargetTimeout(cfg.TimeoutSeconds)) * time.Second
	var client *http.Client
	if strings.TrimSpace(cfg.CACertPEM) != "" {
		if err := validateHTTPSInternalSafeURL("baseUrl", cfg.BaseURL, e.allowPrivateWebhooks); err != nil {
			return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "ci_url_forbidden"}
		}
		client, err = newPinnedInternalHTTPClient(cfg.CACertPEM, timeout, e.allowPrivateWebhooks)
		if err != nil {
			return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "ci_tls_config_failed"}
		}
	} else {
		if _, err := webhook.ValidateURL(cfg.BaseURL, e.allowPrivateWebhooks); err != nil {
			return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "ci_url_forbidden"}
		}
		client = webhook.NewSafeHTTPClient(timeout, e.allowPrivateWebhooks)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "request_build_failed"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ControlHub-RunbookExecutor/1.3")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return performBoundedRunbookHTTP(client, req, secret)
}

// buildK8sPatchRequest constructs one of the 4 strictly allowlisted Kubernetes
// API PATCH operations with DNS-1123 segment validation & url.PathEscape ([W1-P0-8]).
func buildK8sPatchRequest(actionKind string, actionCfg model.RunbookActionConfig, targetCfg *model.K8sAPITargetConfig, params map[string]any, now time.Time) (string, string, []byte, error) {
	switch actionKind {
	case model.RunbookActionK8sRolloutRestart:
		ns := paramStringOrDefault(params, "namespace", actionCfg.DefaultNamespace)
		dep := paramStringOrDefault(params, "deployment", actionCfg.DefaultDeployment)
		if err := validateK8sNamespaceAndName(ns, dep, targetCfg.AllowedNamespaces); err != nil {
			return "", "", nil, err
		}
		patch := map[string]any{
			"spec": map[string]any{
				"template": map[string]any{
					"metadata": map[string]any{
						"annotations": map[string]string{
							"controlhub.io/restartedAt": now.UTC().Format(time.RFC3339),
						},
					},
				},
			},
		}
		raw, _ := json.Marshal(patch)
		path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", url.PathEscape(ns), url.PathEscape(dep))
		return path, "application/strategic-merge-patch+json", raw, nil

	case model.RunbookActionK8sScaleDeployment:
		ns := paramStringOrDefault(params, "namespace", actionCfg.DefaultNamespace)
		dep := paramStringOrDefault(params, "deployment", actionCfg.DefaultDeployment)
		if err := validateK8sNamespaceAndName(ns, dep, targetCfg.AllowedNamespaces); err != nil {
			return "", "", nil, err
		}
		replicas, ok := asStrictInt(params["replicas"])
		if !ok || replicas < 0 || replicas > model.MaxRunbookK8sScaleReplicas {
			return "", "", nil, fmt.Errorf("replicas must be an integer between 0 and %d", model.MaxRunbookK8sScaleReplicas)
		}
		raw, _ := json.Marshal(map[string]any{"spec": map[string]int{"replicas": replicas}})
		path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s/scale", url.PathEscape(ns), url.PathEscape(dep))
		return path, "application/merge-patch+json", raw, nil

	case model.RunbookActionK8sCordonNode, model.RunbookActionK8sUncordonNode:
		node := paramStringOrDefault(params, "node", actionCfg.DefaultNodeName)
		if node == "" || len(node) > 253 || strings.Contains(node, "..") || strings.Contains(node, "/") || !model.K8sDNSSubdomainRegexp.MatchString(node) {
			return "", "", nil, fmt.Errorf("invalid Kubernetes node name")
		}
		raw, _ := json.Marshal(map[string]any{
			"spec": map[string]bool{
				"unschedulable": actionKind == model.RunbookActionK8sCordonNode,
			},
		})
		path := fmt.Sprintf("/api/v1/nodes/%s", url.PathEscape(node))
		return path, "application/strategic-merge-patch+json", raw, nil
	default:
		return "", "", nil, fmt.Errorf("unsupported Kubernetes runbook action %q", actionKind)
	}
}

func validateK8sNamespaceAndName(ns, dep string, allowedNamespaces []string) error {
	if !model.K8sDNSLabelRegexp.MatchString(ns) {
		return fmt.Errorf("invalid Kubernetes namespace %q", ns)
	}
	if !slices.Contains(allowedNamespaces, ns) {
		return fmt.Errorf("namespace %q is not permitted by target allowedNamespaces", ns)
	}
	if !model.K8sDNSLabelRegexp.MatchString(dep) {
		return fmt.Errorf("invalid Kubernetes deployment name %q", dep)
	}
	return nil
}

// buildCIDispatchRequest constructs a strict GitHub Actions or GitLab CI
// dispatch request carrying auth ONLY in headers (NEVER query string, [W1-P0-8]).
func buildCIDispatchRequest(cfg *model.CIPipelineTargetConfig, actionCfg model.RunbookActionConfig, params map[string]any, secret string) (string, []byte, map[string]string, error) {
	ref := paramStringOrDefault(params, "ref", actionCfg.DefaultRef)
	if !validGitRefValue(ref) {
		return "", nil, nil, fmt.Errorf("invalid git ref")
	}
	if len(cfg.AllowedRefs) > 0 && !slices.Contains(cfg.AllowedRefs, ref) {
		return "", nil, nil, fmt.Errorf("ref %q is not permitted by target allowedRefs", ref)
	}

	inputs := make(map[string]string)
	for k, v := range params {
		if k == "ref" || k == "workflowId" {
			continue
		}
		if isSecretNamedCIInputKey(k) {
			return "", nil, nil, fmt.Errorf("CI input key %q is forbidden", k)
		}
		if len(inputs) >= model.MaxRunbookParametersCount {
			break
		}
		strVal := fmt.Sprint(v)
		if len(strVal) > model.MaxRunbookParamStringBytes {
			return "", nil, nil, fmt.Errorf("CI input %q exceeds %d bytes", k, model.MaxRunbookParamStringBytes)
		}
		inputs[k] = strVal
	}

	base := strings.TrimRight(cfg.BaseURL, "/")
	switch cfg.Provider {
	case model.RunbookCIProviderGitHubActions:
		if !validSafeSegment(cfg.Owner) || !validSafeSegment(cfg.Repo) {
			return "", nil, nil, fmt.Errorf("invalid GitHub owner/repo configuration")
		}
		wf := paramStringOrDefault(params, "workflowId", actionCfg.DefaultWorkflowID)
		if !validSafeSegment(wf) {
			return "", nil, nil, fmt.Errorf("invalid GitHub workflowId")
		}
		if len(cfg.AllowedWorkflows) > 0 && !slices.Contains(cfg.AllowedWorkflows, wf) {
			return "", nil, nil, fmt.Errorf("workflowId %q is not permitted by target allowedWorkflows", wf)
		}
		u := fmt.Sprintf("%s/repos/%s/%s/actions/workflows/%s/dispatches",
			base, url.PathEscape(cfg.Owner), url.PathEscape(cfg.Repo), url.PathEscape(wf))
		body, _ := json.Marshal(map[string]any{"ref": ref, "inputs": inputs})
		headers := map[string]string{
			"Authorization": "Bearer " + secret,
			"Accept":        "application/vnd.github+json",
		}
		return u, body, headers, nil

	case model.RunbookCIProviderGitLabCI:
		if !gitlabProjectIDRegexp.MatchString(cfg.ProjectID) || strings.Contains(cfg.ProjectID, "..") {
			return "", nil, nil, fmt.Errorf("invalid GitLab projectId configuration")
		}
		u := fmt.Sprintf("%s/api/v4/projects/%s/pipeline", base, url.PathEscape(cfg.ProjectID))
		vars := make([]map[string]string, 0, len(inputs))
		for k, v := range inputs {
			vars = append(vars, map[string]string{"key": k, "value": v})
		}
		body, _ := json.Marshal(map[string]any{"ref": ref, "variables": vars})
		headers := map[string]string{
			"PRIVATE-TOKEN": secret,
		}
		return u, body, headers, nil
	default:
		return "", nil, nil, fmt.Errorf("unsupported CI provider %q", cfg.Provider)
	}
}

// newPinnedInternalHTTPClient builds an HTTPS-only, CA-pinned TLS 1.2+ client
// allowing RFC1918 cluster IPs while unconditionally blocking loopback,
// link-local, metadata, NAT64, and zoned-IPv6 addresses ([W1-P0-8]).
func newPinnedInternalHTTPClient(caCertPEM string, timeout time.Duration, allowLoopbackForDev bool) (*http.Client, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caCertPEM)) {
		return nil, errors.New("invalid pinned CA certificate PEM")
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	transport := &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       15 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, fmt.Errorf("invalid dial address: %w", splitErr)
			}
			if strings.Contains(host, "%") || webhook.IsDeniedMetadataHostname(host) {
				return nil, errors.New("runbook target host is forbidden")
			}
			if ipAddr, parseErr := netip.ParseAddr(host); parseErr == nil {
				if !(allowLoopbackForDev && ipAddr.IsLoopback() && ipAddr.Zone() == "") && webhook.IsAlwaysDeniedInternalAddr(ipAddr) {
					return nil, errors.New("runbook target IP address is forbidden")
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.Unmap().String(), port))
			}
			ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if lookupErr != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve runbook target host: %w", lookupErr)
			}
			for _, ip := range ips {
				if !(allowLoopbackForDev && ip.IsLoopback() && ip.Zone() == "") && webhook.IsAlwaysDeniedInternalAddr(ip) {
					return nil, errors.New("runbook target resolved to a forbidden IP address")
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func performBoundedRunbookHTTP(client *http.Client, req *http.Request, secret string) RunbookDispatchOutcome {
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusUnknown, ErrorCode: "target_timeout"}
		}
		return RunbookDispatchOutcome{FinalStatus: model.RunbookExecStatusFailed, ErrorCode: "target_request_failed"}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	// Drop ALL response headers; read at most 16 KiB and scrub secrets to <= 4 KiB ([W1-P0-9]).
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, model.MaxRunbookResponseReadBytes))
	summary := ScrubAndTruncateRunbookOutput(rawBody, secret)
	code := resp.StatusCode

	if code >= 300 && code < 400 {
		return RunbookDispatchOutcome{
			FinalStatus:   model.RunbookExecStatusFailed,
			HTTPStatus:    &code,
			OutputSummary: summary,
			ErrorCode:     "target_redirect_blocked",
		}
	}
	if code >= 200 && code < 300 {
		return RunbookDispatchOutcome{
			FinalStatus:   model.RunbookExecStatusSucceeded,
			HTTPStatus:    &code,
			OutputSummary: summary,
		}
	}
	return RunbookDispatchOutcome{
		FinalStatus:   model.RunbookExecStatusFailed,
		HTTPStatus:    &code,
		OutputSummary: summary,
		ErrorCode:     fmt.Sprintf("target_http_%d", code),
	}
}

var (
	scrubBearerRe          = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/-]+=*`)
	scrubTokenRe           = regexp.MustCompile(`(?:ghp_|github_pat_|glpat-|chmp_|chai_)[A-Za-z0-9_-]{6,}`)
	scrubJWTRe             = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	scrubPEMKeyRe          = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	scrubTruncatedPEMKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*$`)
	scrubKVSecretRe        = regexp.MustCompile(`(?i)("?(?:token|password|secret|api[_-]?key|authorization|private[_-]?token)"?\s*[:=]\s*)"?[^"\s,}\]]+"?`)
)

// ScrubAndTruncateRunbookOutput removes secrets/tokens/PEM keys (including PEM
// private keys truncated mid-block by the 16 KiB read cap) and truncates
// cleanly on UTF-8 rune boundaries to <= 4 KiB ([W1-P0-9]).
func ScrubAndTruncateRunbookOutput(raw []byte, secret string) string {
	s := strings.ToValidUTF8(string(raw), "")
	if secret != "" && len(secret) >= 4 {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	s = scrubPEMKeyRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = scrubTruncatedPEMKeyRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = scrubBearerRe.ReplaceAllString(s, "Bearer [REDACTED]")
	s = scrubTokenRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = scrubJWTRe.ReplaceAllString(s, "[REDACTED_JWT]")
	s = scrubKVSecretRe.ReplaceAllString(s, `${1}"[REDACTED]"`)
	s = strings.TrimSpace(s)
	if len(s) <= model.MaxRunbookOutputSummaryBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > model.MaxRunbookOutputSummaryBytes {
			break
		}
		cut = i
	}
	if !utf8.ValidString(s[:cut]) {
		return strings.ToValidUTF8(s[:model.MaxRunbookOutputSummaryBytes], "")
	}
	return s[:cut]
}

func isSecretNamedCIInputKey(key string) bool {
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.TrimSpace(key)))
	for _, needle := range []string{"password", "passwd", "secret", "token", "credential", "apikey", "privatekey", "authorization"} {
		if strings.Contains(norm, needle) {
			return true
		}
	}
	return false
}
