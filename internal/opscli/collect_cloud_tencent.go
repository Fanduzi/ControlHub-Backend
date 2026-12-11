package opscli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/service"
)

// SignTencentTC3Request signs req with pure-Go stdlib TencentCloud TC3-HMAC-SHA256
// headers (X-TC-Action, X-TC-Version, X-TC-Timestamp, X-TC-Region, optional X-TC-Token)
// (ADR-10 / [W2-P0-8]).
func SignTencentTC3Request(req *http.Request, payload []byte, creds CloudCredentials, svc, action, apiVersion, region string, now time.Time) {
	nowUTC := now.UTC()
	tsStr := strconv.FormatInt(nowUTC.Unix(), 10)
	dateStamp := nowUTC.Format("2006-01-02")

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	contentType := strings.TrimSpace(req.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
		req.Header.Set("Content-Type", contentType)
	}
	req.Host = host
	req.Header.Set("Host", host)
	req.Header.Set("X-TC-Action", action)
	req.Header.Set("X-TC-Version", apiVersion)
	req.Header.Set("X-TC-Timestamp", tsStr)
	if region != "" {
		req.Header.Set("X-TC-Region", region)
	}
	if creds.SessionToken != "" {
		req.Header.Set("X-TC-Token", creds.SessionToken)
	}

	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])

	canonicalHeaders := fmt.Sprintf("content-type:%s\nhost:%s\nx-tc-action:%s\n",
		strings.ToLower(contentType), strings.ToLower(host), strings.ToLower(action))
	signedHeaders := "content-type;host;x-tc-action"
	canonicalRequest := strings.Join([]string{
		http.MethodPost,
		"/",
		"",
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	credentialScope := fmt.Sprintf("%s/%s/tc3_request", dateStamp, svc)
	stringToSign := strings.Join([]string{
		"TC3-HMAC-SHA256",
		tsStr,
		credentialScope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("TC3"+creds.SecretAccessKey), dateStamp)
	kService := hmacSHA256(kDate, svc)
	kSigning := hmacSHA256(kService, "tc3_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("TC3-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func tencentServiceEndpoint(svc string, overrides map[string]string) string {
	if overrides != nil {
		if ov := strings.TrimSpace(overrides[svc]); ov != "" {
			return strings.TrimRight(ov, "/")
		}
	}
	return fmt.Sprintf("https://%s.tencentcloudapi.com", svc)
}

func callTencentTC3API(
	ctx context.Context,
	client *http.Client,
	policy cloudSSRFPolicy,
	creds CloudCredentials,
	region, svc, action, apiVersion string,
	payload map[string]any,
	overrides map[string]string,
	now time.Time,
) ([]byte, int, error) {
	if !IsAllowedCloudAction(CloudProviderTencent, svc, action) {
		return nil, 0, fmt.Errorf("%w: tencent/%s/%s", ErrCloudActionForbidden, svc, action)
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	endpoint := tencentServiceEndpoint(svc, overrides) + "/"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	SignTencentTC3Request(req, bodyBytes, creds, svc, action, apiVersion, region, now)
	body, status, err := executeReadOnlyCloudHTTP(ctx, client, policy, CloudProviderTencent, svc, action, req)
	if err != nil {
		return body, status, err
	}
	// TencentCloud API 3.0 returns HTTP 200 OK with Response.Error for auth,
	// CAM permission, and throttle errors. Inspect Response.Error before
	// treating an empty payload as a complete 0-row discovery scan (P0-4).
	var errEnv struct {
		Response struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
		} `json:"Response"`
	}
	if json.Unmarshal(body, &errEnv) == nil && errEnv.Response.Error != nil && strings.TrimSpace(errEnv.Response.Error.Code) != "" {
		code := sanitizeTencentErrorCode(errEnv.Response.Error.Code)
		if code == "UnauthorizedOperation" ||
			strings.HasPrefix(code, "UnauthorizedOperation.") ||
			strings.HasPrefix(code, "AuthFailure.UnauthorizedOperation") {
			return nil, http.StatusForbidden, fmt.Errorf("tencent %s %s forbidden (%s)", svc, action, code)
		}
		return nil, http.StatusBadGateway, fmt.Errorf("tencent %s %s API error (%s)", svc, action, code)
	}
	return body, status, nil
}

func sanitizeTencentErrorCode(raw string) string {
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed) && b.Len() < 64; i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "UnknownError"
	}
	return b.String()
}

func discoverTencentRows(
	ctx context.Context,
	client *http.Client,
	policy cloudSSRFPolicy,
	creds CloudCredentials,
	region, accountLabel string,
	envID uint64,
	services []string,
	overrides map[string]string,
	nowFn func() time.Time,
) ([]service.IngestionRow, bool, []string, error) {
	var (
		rows      []service.IngestionRow
		truncated bool
		warnings  []string
	)
	if cloudServiceEnabled(services, CloudServiceCompute) {
		r, tr, warn, err := discoverTencentCVM(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
		if err != nil {
			return nil, false, nil, err
		}
		rows = append(rows, r...)
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}
	if cloudServiceEnabled(services, CloudServiceRDS) {
		r, tr, warn, err := discoverTencentCDB(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
		if err != nil {
			return nil, false, nil, err
		}
		rows = append(rows, r...)
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}
	if cloudServiceEnabled(services, CloudServiceRedis) {
		r, tr, warn, err := discoverTencentRedis(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
		if err != nil {
			return nil, false, nil, err
		}
		rows = append(rows, r...)
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}
	if cloudServiceEnabled(services, CloudServiceLB) {
		r, tr, warn, err := discoverTencentCLB(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
		if err != nil {
			return nil, false, nil, err
		}
		rows = append(rows, r...)
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}
	return rows, truncated, warnings, nil
}

func discoverTencentCVM(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	const limit = 100
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callTencentTC3API(ctx, client, policy, creds, region, "cvm", "DescribeInstances", "2017-03-12", map[string]any{
			"Offset": page * limit,
			"Limit":  limit,
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "tencent cvm DescribeInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Response struct {
				TotalCount  int `json:"TotalCount"`
				InstanceSet []struct {
					InstanceID         string   `json:"InstanceId"`
					InstanceName       string   `json:"InstanceName"`
					OsName             string   `json:"OsName"`
					InstanceState      string   `json:"InstanceState"`
					PrivateIPAddresses []string `json:"PrivateIpAddresses"`
					PublicIPAddresses  []string `json:"PublicIpAddresses"`
				} `json:"InstanceSet"`
			} `json:"Response"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode tencent cvm json: %w", err)
		}
		for _, inst := range resp.Response.InstanceSet {
			ip := ""
			if len(inst.PrivateIPAddresses) > 0 {
				ip = inst.PrivateIPAddresses[0]
			} else if len(inst.PublicIPAddresses) > 0 {
				ip = inst.PublicIPAddresses[0]
			}
			if row, ok := mapCloudComputeToRow(CloudProviderTencent, "tencent-cvm", accountLabel, region, envID, cloudComputeInstance{
				ID: inst.InstanceID, Name: inst.InstanceName, Hostname: inst.InstanceName, IPAddress: ip, OSName: inst.OsName, State: inst.InstanceState,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.Response.InstanceSet) == 0 || (page+1)*limit >= resp.Response.TotalCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("tencent cvm reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverTencentCDB(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	const limit = 100
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callTencentTC3API(ctx, client, policy, creds, region, "cdb", "DescribeDBInstances", "2017-03-20", map[string]any{
			"Offset": page * limit,
			"Limit":  limit,
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "tencent cdb DescribeDBInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Response struct {
				TotalCount int `json:"TotalCount"`
				Items      []struct {
					InstanceID    string `json:"InstanceId"`
					InstanceName  string `json:"InstanceName"`
					EngineVersion string `json:"EngineVersion"`
					Vip           string `json:"Vip"`
					Vport         int    `json:"Vport"`
					Status        int    `json:"Status"`
				} `json:"Items"`
			} `json:"Response"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode tencent cdb json: %w", err)
		}
		for _, db := range resp.Response.Items {
			state := "running"
			if db.Status != 1 {
				state = "warning"
			}
			port := db.Vport
			if port == 0 {
				port = 3306
			}
			if row, ok := mapCloudDatabaseToRow(CloudProviderTencent, "tencent-cdb", accountLabel, region, envID, cloudDatabaseInstance{
				ID: db.InstanceID, Name: db.InstanceName, Engine: "mysql", Version: db.EngineVersion,
				Host: db.Vip, Port: port, Role: "primary", State: state,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.Response.Items) == 0 || (page+1)*limit >= resp.Response.TotalCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("tencent cdb reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverTencentRedis(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	const limit = 100
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callTencentTC3API(ctx, client, policy, creds, region, "redis", "DescribeInstances", "2018-04-12", map[string]any{
			"Offset": page * limit,
			"Limit":  limit,
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "tencent redis DescribeInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Response struct {
				TotalCount  int `json:"TotalCount"`
				InstanceSet []struct {
					InstanceID   string `json:"InstanceId"`
					InstanceName string `json:"InstanceName"`
					Engine       string `json:"Engine"`
					WanIP        string `json:"WanIp"`
					Port         int    `json:"Port"`
					Status       int    `json:"Status"`
				} `json:"InstanceSet"`
			} `json:"Response"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode tencent redis json: %w", err)
		}
		for _, inst := range resp.Response.InstanceSet {
			state := "running"
			if inst.Status != 2 {
				state = "warning"
			}
			port := inst.Port
			if port == 0 {
				port = 6379
			}
			if row, ok := mapCloudDatabaseToRow(CloudProviderTencent, "tencent-redis", accountLabel, region, envID, cloudDatabaseInstance{
				ID: inst.InstanceID, Name: inst.InstanceName, Engine: "redis", Version: inst.Engine,
				Host: inst.WanIP, Port: port, Role: "primary", State: state,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.Response.InstanceSet) == 0 || (page+1)*limit >= resp.Response.TotalCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("tencent redis reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverTencentCLB(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	const limit = 100
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callTencentTC3API(ctx, client, policy, creds, region, "clb", "DescribeLoadBalancers", "2018-03-17", map[string]any{
			"Offset": page * limit,
			"Limit":  limit,
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "tencent clb DescribeLoadBalancers skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Response struct {
				TotalCount      int `json:"TotalCount"`
				LoadBalancerSet []struct {
					ID               string   `json:"LoadBalancerId"`
					Name             string   `json:"LoadBalancerName"`
					Domain           string   `json:"Domain"`
					LoadBalancerVips []string `json:"LoadBalancerVips"`
					Status           int      `json:"Status"`
				} `json:"LoadBalancerSet"`
			} `json:"Response"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode tencent clb json: %w", err)
		}
		for _, lb := range resp.Response.LoadBalancerSet {
			vip := ""
			if len(lb.LoadBalancerVips) > 0 {
				vip = lb.LoadBalancerVips[0]
			}
			state := "active"
			if lb.Status != 1 {
				state = "warning"
			}
			if row, ok := mapCloudLoadBalancerToRow(CloudProviderTencent, "tencent-clb", accountLabel, region, envID, cloudLoadBalancer{
				ID: lb.ID, Name: lb.Name, IPAddress: vip, DNSName: lb.Domain, State: state,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.Response.LoadBalancerSet) == 0 || (page+1)*limit >= resp.Response.TotalCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("tencent clb reached %d-page cap", cloudMaxPagesPerService), nil
}
