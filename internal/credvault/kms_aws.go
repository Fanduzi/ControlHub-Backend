package credvault

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var awsRegionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+)+-[0-9]+$`)

// AWSKMSConfig configures the standalone pure-Go AWS KMS provider (zero AWS SDK deps).
type AWSKMSConfig struct {
	Region          string
	AWSKeyID        string
	LogicalKeyID    string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Endpoint        string
	HTTPConfig      KMSHTTPConfig
	Now             func() time.Time
}

// AWSKMSProvider wraps and unwraps random 32-byte DEKs via AWS KMS JSON-RPC 1.1
// (TrentService.GenerateDataKey, Decrypt, DescribeKey) signed with pure-Go SigV4.
type AWSKMSProvider struct {
	region          string
	awsKeyID        string
	logicalKeyID    string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	endpoint        string
	client          *http.Client
	now             func() time.Time
}

// NewAWSKMSProvider validates cfg and constructs a hardened pure-Go AWS KMS provider.
func NewAWSKMSProvider(cfg AWSKMSConfig) (*AWSKMSProvider, error) {
	region := strings.TrimSpace(cfg.Region)
	if !awsRegionPattern.MatchString(region) {
		return nil, fmt.Errorf("%w: CONTROLHUB_KMS_AWS_REGION must be a valid AWS region identifier", ErrKMSConfigInvalid)
	}
	awsKeyID := strings.TrimSpace(cfg.AWSKeyID)
	if awsKeyID == "" || len(awsKeyID) > 256 {
		return nil, fmt.Errorf("%w: CONTROLHUB_KMS_AWS_KEY_ID is required", ErrKMSConfigInvalid)
	}
	accessKeyID := strings.TrimSpace(cfg.AccessKeyID)
	secretAccessKey := strings.TrimSpace(cfg.SecretAccessKey)
	if accessKeyID == "" || secretAccessKey == "" {
		return nil, fmt.Errorf("%w: AWS KMS access key ID and secret access key are required", ErrKMSConfigInvalid)
	}

	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	if rawEndpoint == "" {
		domain := "amazonaws.com"
		if strings.HasPrefix(region, "cn-") {
			domain = "amazonaws.com.cn"
		}
		rawEndpoint = fmt.Sprintf("https://kms.%s.%s", region, domain)
	}
	parsedURL, err := ValidateKMSEndpointURL(rawEndpoint, cfg.HTTPConfig.AllowInsecureHTTP, cfg.HTTPConfig.AllowLoopback)
	if err != nil {
		return nil, err
	}

	logicalKeyID := strings.TrimSpace(cfg.LogicalKeyID)
	if logicalKeyID == "" {
		logicalKeyID = DeriveLogicalKeyID(ProviderNameAWSKMS, awsKeyID)
	}
	if err := ValidateKeyID(logicalKeyID); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKMSConfigInvalid, err)
	}

	client, err := NewKMSHTTPClient(cfg.HTTPConfig)
	if err != nil {
		return nil, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	endpoint := parsedURL.String()
	if parsedURL.Path == "" {
		endpoint += "/"
	}
	return &AWSKMSProvider{
		region:          region,
		awsKeyID:        awsKeyID,
		logicalKeyID:    logicalKeyID,
		accessKeyID:     accessKeyID,
		secretAccessKey: secretAccessKey,
		sessionToken:    strings.TrimSpace(cfg.SessionToken),
		endpoint:        endpoint,
		client:          client,
		now:             nowFn,
	}, nil
}

func (p *AWSKMSProvider) Name() string  { return ProviderNameAWSKMS }
func (p *AWSKMSProvider) KeyID() string { return p.logicalKeyID }
func (p *AWSKMSProvider) Close() error {
	if p != nil && p.client != nil {
		p.client.CloseIdleConnections()
	}
	return nil
}

func (p *AWSKMSProvider) GenerateDataKey(ctx context.Context, aad string) ([]byte, []byte, error) {
	reqBody := map[string]any{
		"KeyId":   p.awsKeyID,
		"KeySpec": "AES_256",
		"EncryptionContext": map[string]string{
			"controlhub_app": "controlhub",
			"controlhub_aad": aad,
		},
	}
	rawResp, err := p.doRPC(ctx, "TrentService.GenerateDataKey", reqBody)
	if err != nil {
		return nil, nil, err
	}
	var parsed struct {
		Plaintext      string `json:"Plaintext"`
		CiphertextBlob string `json:"CiphertextBlob"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, nil, ErrKMSResponseInvalid
	}
	plainDEK, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.Plaintext))
	if err != nil || len(plainDEK) != KeySizeBytes {
		clear(plainDEK)
		return nil, nil, ErrKMSResponseInvalid
	}
	wrapped, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.CiphertextBlob))
	if err != nil || len(wrapped) == 0 {
		clear(plainDEK)
		return nil, nil, ErrKMSResponseInvalid
	}
	return plainDEK, wrapped, nil
}

func (p *AWSKMSProvider) DecryptDataKey(ctx context.Context, wrappedDEK []byte, aad string) ([]byte, error) {
	if len(wrappedDEK) == 0 {
		return nil, ErrInvalidEnvelope
	}
	reqBody := map[string]any{
		"CiphertextBlob": base64.StdEncoding.EncodeToString(wrappedDEK),
		"KeyId":          p.awsKeyID,
		"EncryptionContext": map[string]string{
			"controlhub_app": "controlhub",
			"controlhub_aad": aad,
		},
	}
	rawResp, err := p.doRPC(ctx, "TrentService.Decrypt", reqBody)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Plaintext string `json:"Plaintext"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, ErrKMSResponseInvalid
	}
	plainDEK, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.Plaintext))
	if err != nil || len(plainDEK) != KeySizeBytes {
		clear(plainDEK)
		return nil, ErrKMSResponseInvalid
	}
	return plainDEK, nil
}

func (p *AWSKMSProvider) CheckHealth(ctx context.Context) (KMSHealthStatus, error) {
	start := time.Now()
	status := KMSHealthStatus{
		Provider: p.Name(),
		KeyID:    p.KeyID(),
	}
	rawResp, err := p.doRPC(ctx, "TrentService.DescribeKey", map[string]any{
		"KeyId": p.awsKeyID,
	})
	status.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		status.Healthy = false
		status.Message = "AWS KMS DescribeKey failed"
		return status, err
	}
	var parsed struct {
		KeyMetadata struct {
			KeyState string `json:"KeyState"`
		} `json:"KeyMetadata"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil || parsed.KeyMetadata.KeyState == "" {
		status.Healthy = false
		status.Message = "AWS KMS DescribeKey returned invalid metadata"
		return status, ErrKMSResponseInvalid
	}
	status.KeyState = parsed.KeyMetadata.KeyState
	if parsed.KeyMetadata.KeyState != "Enabled" {
		status.Healthy = false
		status.Message = fmt.Sprintf("AWS KMS key state is %s (expected Enabled)", parsed.KeyMetadata.KeyState)
		return status, ErrKMSUnavailable
	}
	status.Healthy = true
	status.Message = "AWS KMS key is Enabled"
	return status, nil
}

func (p *AWSKMSProvider) doRPC(ctx context.Context, target string, body map[string]any) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, ErrKMSUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, ErrKMSUnavailable
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", target)
	SignAWSKMSRequest(req, payload, p.accessKeyID, p.secretAccessKey, p.sessionToken, p.region, p.now())

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: AWS KMS request failed", ErrKMSUnavailable)
	}
	defer resp.Body.Close()
	raw, readErr := readBoundedKMSResponse(resp.Body)
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: AWS KMS returned HTTP %d", ErrKMSUnavailable, resp.StatusCode)
	}
	return raw, nil
}
