package credvault

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const maxVaultTokenFileBytes = 8 * 1024

// VaultTransitConfig configures the pure-Go HashiCorp Vault Transit KMS provider.
type VaultTransitConfig struct {
	Addr         string
	Token        string
	TokenFile    string
	Mount        string
	KeyName      string
	LogicalKeyID string
	Namespace    string
	Derived      bool
	HTTPConfig   KMSHTTPConfig
}

// VaultTransitProvider wraps and unwraps random 32-byte DEKs via HashiCorp
// Vault Transit without sending plaintext secrets over the network.
type VaultTransitProvider struct {
	baseURL      string
	token        string
	tokenFile    string
	mount        string
	keyName      string
	logicalKeyID string
	namespace    string
	derived      bool
	client       *http.Client
}

// NewVaultTransitProvider validates cfg and constructs a hardened Vault Transit provider.
func NewVaultTransitProvider(cfg VaultTransitConfig) (*VaultTransitProvider, error) {
	parsedURL, err := ValidateKMSEndpointURL(cfg.Addr, cfg.HTTPConfig.AllowInsecureHTTP, cfg.HTTPConfig.AllowLoopback)
	if err != nil {
		return nil, err
	}
	mount := strings.Trim(strings.TrimSpace(cfg.Mount), "/")
	if mount == "" {
		mount = "transit"
	}
	if err := validateVaultPath(mount, true); err != nil {
		return nil, fmt.Errorf("%w: invalid Vault Transit mount path", ErrKMSConfigInvalid)
	}
	keyName := strings.TrimSpace(cfg.KeyName)
	if err := validateVaultPath(keyName, false); err != nil {
		return nil, fmt.Errorf("%w: invalid Vault Transit key name", ErrKMSConfigInvalid)
	}
	token := strings.TrimSpace(cfg.Token)
	tokenFile := strings.TrimSpace(cfg.TokenFile)
	if token == "" && tokenFile == "" {
		return nil, fmt.Errorf("%w: Vault Transit requires CONTROLHUB_KMS_VAULT_TOKEN or CONTROLHUB_KMS_VAULT_TOKEN_FILE", ErrKMSConfigInvalid)
	}
	logicalKeyID := strings.TrimSpace(cfg.LogicalKeyID)
	if logicalKeyID == "" {
		logicalKeyID = DeriveLogicalKeyID(ProviderNameVaultTransit, mount+"/"+keyName)
	}
	if err := ValidateKeyID(logicalKeyID); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKMSConfigInvalid, err)
	}
	client, err := NewKMSHTTPClient(cfg.HTTPConfig)
	if err != nil {
		return nil, err
	}
	return &VaultTransitProvider{
		baseURL:      parsedURL.String(),
		token:        token,
		tokenFile:    tokenFile,
		mount:        mount,
		keyName:      keyName,
		logicalKeyID: logicalKeyID,
		namespace:    strings.TrimSpace(cfg.Namespace),
		derived:      cfg.Derived,
		client:       client,
	}, nil
}

func (p *VaultTransitProvider) Name() string  { return ProviderNameVaultTransit }
func (p *VaultTransitProvider) KeyID() string { return p.logicalKeyID }
func (p *VaultTransitProvider) Close() error {
	if p != nil && p.client != nil {
		p.client.CloseIdleConnections()
	}
	return nil
}

func (p *VaultTransitProvider) resolveToken() (string, error) {
	if p.tokenFile != "" {
		f, err := os.Open(p.tokenFile)
		if err != nil {
			return "", fmt.Errorf("%w: unable to read Vault token file", ErrKMSUnavailable)
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, maxVaultTokenFileBytes+1))
		defer clear(raw)
		if err != nil {
			return "", fmt.Errorf("%w: unable to read Vault token file", ErrKMSUnavailable)
		}
		if len(raw) > maxVaultTokenFileBytes {
			return "", fmt.Errorf("%w: Vault token file exceeds %d byte limit", ErrKMSConfigInvalid, maxVaultTokenFileBytes)
		}
		tok := strings.TrimSpace(string(raw))
		clear(raw)
		if tok == "" {
			return "", fmt.Errorf("%w: Vault token file is empty", ErrKMSUnavailable)
		}
		return tok, nil
	}
	if p.token == "" {
		return "", fmt.Errorf("%w: Vault token is empty", ErrKMSUnavailable)
	}
	return p.token, nil
}

func (p *VaultTransitProvider) GenerateDataKey(ctx context.Context, aad string) ([]byte, []byte, error) {
	payload := map[string]any{}
	if p.derived {
		payload["context"] = base64.StdEncoding.EncodeToString([]byte(aad))
	}
	endpoint := p.endpoint("datakey/plaintext")
	rawResp, err := p.doJSON(ctx, http.MethodPost, endpoint, payload)
	if err != nil {
		return nil, nil, err
	}
	var parsed struct {
		Data struct {
			Plaintext  string `json:"plaintext"`
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, nil, ErrKMSResponseInvalid
	}
	plainDEK, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.Data.Plaintext))
	if err != nil || len(plainDEK) != KeySizeBytes {
		clear(plainDEK)
		return nil, nil, ErrKMSResponseInvalid
	}
	wrapped := strings.TrimSpace(parsed.Data.Ciphertext)
	if wrapped == "" {
		clear(plainDEK)
		return nil, nil, ErrKMSResponseInvalid
	}
	return plainDEK, []byte(wrapped), nil
}

func (p *VaultTransitProvider) DecryptDataKey(ctx context.Context, wrappedDEK []byte, aad string) ([]byte, error) {
	if len(wrappedDEK) == 0 {
		return nil, ErrInvalidEnvelope
	}
	payload := map[string]any{
		"ciphertext": string(wrappedDEK),
	}
	if p.derived {
		payload["context"] = base64.StdEncoding.EncodeToString([]byte(aad))
	}
	endpoint := p.endpoint("decrypt")
	rawResp, err := p.doJSON(ctx, http.MethodPost, endpoint, payload)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, ErrKMSResponseInvalid
	}
	plainDEK, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.Data.Plaintext))
	if err != nil || len(plainDEK) != KeySizeBytes {
		clear(plainDEK)
		return nil, ErrKMSResponseInvalid
	}
	return plainDEK, nil
}

func (p *VaultTransitProvider) CheckHealth(ctx context.Context) (KMSHealthStatus, error) {
	start := time.Now()
	status := KMSHealthStatus{
		Provider: p.Name(),
		KeyID:    p.KeyID(),
	}
	endpoint := p.endpoint("keys")
	rawResp, err := p.doJSON(ctx, http.MethodGet, endpoint, nil)
	status.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		status.Healthy = false
		status.Message = "Vault Transit key check failed"
		return status, err
	}
	var parsed struct {
		Data struct {
			LatestVersion int  `json:"latest_version"`
			Derived       bool `json:"derived"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil || parsed.Data.LatestVersion <= 0 {
		status.Healthy = false
		status.Message = "Vault Transit returned invalid key metadata"
		return status, ErrKMSResponseInvalid
	}
	if p.derived && !parsed.Data.Derived {
		status.Healthy = false
		status.Message = "CONTROLHUB_KMS_VAULT_DERIVED=on but Vault Transit key is not configured with derived=true"
		return status, ErrKMSConfigInvalid
	}
	if !p.derived && parsed.Data.Derived {
		status.Healthy = false
		status.Message = "Vault Transit key is configured with derived=true but CONTROLHUB_KMS_VAULT_DERIVED is off"
		return status, ErrKMSConfigInvalid
	}
	status.Healthy = true
	status.KeyVersion = "v" + strconv.Itoa(parsed.Data.LatestVersion)
	status.KeyState = "Enabled"
	status.Message = "Vault Transit key verified"
	return status, nil
}

func (p *VaultTransitProvider) endpoint(action string) string {
	mountParts := strings.Split(p.mount, "/")
	for i := range mountParts {
		mountParts[i] = url.PathEscape(mountParts[i])
	}
	return p.baseURL + "/v1/" + strings.Join(mountParts, "/") + "/" + action + "/" + url.PathEscape(p.keyName)
}

func (p *VaultTransitProvider) doJSON(ctx context.Context, method, endpoint string, payload any) ([]byte, error) {
	token, err := p.resolveToken()
	if err != nil {
		return nil, err
	}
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
	req.Header.Set("X-Vault-Token", token)
	if p.namespace != "" {
		req.Header.Set("X-Vault-Namespace", p.namespace)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: Vault Transit request failed", ErrKMSUnavailable)
	}
	defer resp.Body.Close()
	raw, readErr := readBoundedKMSResponse(resp.Body)
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: Vault Transit returned HTTP %d", ErrKMSUnavailable, resp.StatusCode)
	}
	return raw, nil
}

func validateVaultPath(val string, allowSlash bool) error {
	if val == "" || len(val) > 128 {
		return ErrKMSConfigInvalid
	}
	segments := []string{val}
	if allowSlash {
		segments = strings.Split(val, "/")
	}
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return ErrKMSConfigInvalid
		}
		for _, r := range seg {
			if r <= 0x20 || r == 0x7f || r == '?' || r == '#' || r == '\\' || (!allowSlash && r == '/') {
				return ErrKMSConfigInvalid
			}
		}
	}
	return nil
}
