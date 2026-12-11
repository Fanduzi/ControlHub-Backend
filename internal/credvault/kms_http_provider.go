package credvault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPKMSConfig configures the enterprise generic HTTP KMS provider (ADR-4).
type HTTPKMSConfig struct {
	Endpoint     string
	RemoteKeyID  string
	LogicalKeyID string
	BearerToken  string
	HTTPConfig   KMSHTTPConfig
}

// HTTPKMSProvider generates fresh 32-byte random DEKs locally and wraps/unwraps
// them via a minimal enterprise HTTP KMS contract (/v1/wrap, /v1/unwrap, /v1/health).
type HTTPKMSProvider struct {
	baseURL      string
	remoteKeyID  string
	logicalKeyID string
	bearerToken  string
	client       *http.Client
}

// NewHTTPKMSProvider validates cfg and constructs a hardened generic HTTP KMS provider.
func NewHTTPKMSProvider(cfg HTTPKMSConfig) (*HTTPKMSProvider, error) {
	parsedURL, err := ValidateKMSEndpointURL(cfg.Endpoint, cfg.HTTPConfig.AllowInsecureHTTP, cfg.HTTPConfig.AllowLoopback)
	if err != nil {
		return nil, err
	}
	remoteKeyID := strings.TrimSpace(cfg.RemoteKeyID)
	if remoteKeyID == "" || len(remoteKeyID) > 256 {
		return nil, fmt.Errorf("%w: CONTROLHUB_KMS_HTTP_KEY_ID is required", ErrKMSConfigInvalid)
	}
	bearerToken := strings.TrimSpace(cfg.BearerToken)
	hasMTLS := strings.TrimSpace(cfg.HTTPConfig.ClientCertFile) != "" && strings.TrimSpace(cfg.HTTPConfig.ClientKeyFile) != ""
	if !cfg.HTTPConfig.AllowInsecureHTTP && bearerToken == "" && !hasMTLS {
		return nil, fmt.Errorf("%w: http_kms in production requires CONTROLHUB_KMS_HTTP_TOKEN or mTLS client certificate", ErrKMSConfigInvalid)
	}
	logicalKeyID := strings.TrimSpace(cfg.LogicalKeyID)
	if logicalKeyID == "" {
		logicalKeyID = DeriveLogicalKeyID(ProviderNameHTTPKMS, remoteKeyID)
	}
	if err := ValidateKeyID(logicalKeyID); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKMSConfigInvalid, err)
	}
	client, err := NewKMSHTTPClient(cfg.HTTPConfig)
	if err != nil {
		return nil, err
	}
	return &HTTPKMSProvider{
		baseURL:      parsedURL.String(),
		remoteKeyID:  remoteKeyID,
		logicalKeyID: logicalKeyID,
		bearerToken:  bearerToken,
		client:       client,
	}, nil
}

func (p *HTTPKMSProvider) Name() string  { return ProviderNameHTTPKMS }
func (p *HTTPKMSProvider) KeyID() string { return p.logicalKeyID }
func (p *HTTPKMSProvider) Close() error {
	if p != nil && p.client != nil {
		p.client.CloseIdleConnections()
	}
	return nil
}

func (p *HTTPKMSProvider) GenerateDataKey(ctx context.Context, aad string) ([]byte, []byte, error) {
	plainDEK := make([]byte, KeySizeBytes)
	if _, err := io.ReadFull(rand.Reader, plainDEK); err != nil {
		clear(plainDEK)
		return nil, nil, fmt.Errorf("%w: generate random DEK", ErrKMSUnavailable)
	}
	payload := map[string]string{
		"keyId":        p.remoteKeyID,
		"plaintextDek": base64.StdEncoding.EncodeToString(plainDEK),
		"aad":          aad,
	}
	rawResp, err := p.doJSON(ctx, http.MethodPost, p.baseURL+"/v1/wrap", payload)
	if err != nil {
		clear(plainDEK)
		return nil, nil, err
	}
	var parsed struct {
		WrappedDEK string `json:"wrappedDek"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		clear(plainDEK)
		return nil, nil, ErrKMSResponseInvalid
	}
	wrapped, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.WrappedDEK))
	if err != nil || len(wrapped) == 0 {
		clear(plainDEK)
		return nil, nil, ErrKMSResponseInvalid
	}
	return plainDEK, wrapped, nil
}

func (p *HTTPKMSProvider) DecryptDataKey(ctx context.Context, wrappedDEK []byte, aad string) ([]byte, error) {
	if len(wrappedDEK) == 0 {
		return nil, ErrInvalidEnvelope
	}
	payload := map[string]string{
		"keyId":      p.remoteKeyID,
		"wrappedDek": base64.StdEncoding.EncodeToString(wrappedDEK),
		"aad":        aad,
	}
	rawResp, err := p.doJSON(ctx, http.MethodPost, p.baseURL+"/v1/unwrap", payload)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		PlaintextDEK string `json:"plaintextDek"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, ErrKMSResponseInvalid
	}
	plainDEK, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.PlaintextDEK))
	if err != nil || len(plainDEK) != KeySizeBytes {
		clear(plainDEK)
		return nil, ErrKMSResponseInvalid
	}
	return plainDEK, nil
}

func (p *HTTPKMSProvider) CheckHealth(ctx context.Context) (KMSHealthStatus, error) {
	start := time.Now()
	status := KMSHealthStatus{
		Provider: p.Name(),
		KeyID:    p.KeyID(),
	}
	_, err := p.doJSON(ctx, http.MethodGet, p.baseURL+"/v1/health", nil)
	status.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		status.Healthy = false
		status.Message = "HTTP KMS health check failed"
		return status, err
	}
	status.Healthy = true
	status.KeyState = "Enabled"
	status.Message = "HTTP KMS endpoint reachable"
	return status, nil
}

func (p *HTTPKMSProvider) doJSON(ctx context.Context, method, endpoint string, payload any) ([]byte, error) {
	var bodyReader *bytes.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, ErrKMSUnavailable
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, ErrKMSUnavailable
	}
	if p.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.bearerToken)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: HTTP KMS request failed", ErrKMSUnavailable)
	}
	defer resp.Body.Close()
	raw, readErr := readBoundedKMSResponse(resp.Body)
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: HTTP KMS returned HTTP %d", ErrKMSUnavailable, resp.StatusCode)
	}
	return raw, nil
}
