package opscli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/service"
)

// SignAliyunACS3Request signs req with pure-Go stdlib Aliyun ACS3-HMAC-SHA256
// signature headers (x-acs-action, x-acs-version, x-acs-date, x-acs-signature-nonce,
// x-acs-content-sha256, optional x-acs-security-token) (ADR-10 / [W2-P0-8]).
func SignAliyunACS3Request(req *http.Request, payload []byte, creds CloudCredentials, action, apiVersion, nonce string, now time.Time) {
	nowUTC := now.UTC()
	acsDate := nowUTC.Format("2006-01-02T15:04:05Z")
	if nonce == "" {
		var b [16]byte
		_, _ = rand.Read(b[:])
		nonce = hex.EncodeToString(b[:])
	}
	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Host = host
	req.Header.Set("Host", host)
	req.Header.Set("x-acs-action", action)
	req.Header.Set("x-acs-version", apiVersion)
	req.Header.Set("x-acs-date", acsDate)
	req.Header.Set("x-acs-signature-nonce", nonce)
	req.Header.Set("x-acs-content-sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("x-acs-security-token", creds.SessionToken)
	}

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := awsCanonicalQueryString(req.URL.Query())

	headerNames := []string{
		"host",
		"x-acs-action",
		"x-acs-content-sha256",
		"x-acs-date",
		"x-acs-signature-nonce",
		"x-acs-version",
	}
	if creds.SessionToken != "" {
		headerNames = append(headerNames, "x-acs-security-token")
	}
	sort.Strings(headerNames)

	var canonHeaders strings.Builder
	for _, k := range headerNames {
		val := strings.TrimSpace(req.Header.Get(k))
		if k == "host" {
			val = host
		}
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(val)
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	crSum := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "ACS3-HMAC-SHA256\n" + hex.EncodeToString(crSum[:])
	signature := hex.EncodeToString(hmacSHA256([]byte(creds.SecretAccessKey), stringToSign))

	authHeader := fmt.Sprintf("ACS3-HMAC-SHA256 Credential=%s,SignedHeaders=%s,Signature=%s",
		creds.AccessKeyID, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func aliyunServiceEndpoint(svc, region string, overrides map[string]string) string {
	if overrides != nil {
		if ov := strings.TrimSpace(overrides[svc]); ov != "" {
			return strings.TrimRight(ov, "/")
		}
	}
	switch svc {
	case "ecs":
		return fmt.Sprintf("https://ecs.%s.aliyuncs.com", region)
	case "slb":
		return fmt.Sprintf("https://slb.%s.aliyuncs.com", region)
	case "rds":
		return "https://rds.aliyuncs.com"
	case "r-kvstore":
		return "https://r-kvstore.aliyuncs.com"
	default:
		return fmt.Sprintf("https://%s.%s.aliyuncs.com", svc, region)
	}
}

func callAliyunACS3API(
	ctx context.Context,
	client *http.Client,
	policy cloudSSRFPolicy,
	creds CloudCredentials,
	region, svc, action, apiVersion string,
	queryParams map[string]string,
	overrides map[string]string,
	now time.Time,
) ([]byte, int, error) {
	if !IsAllowedCloudAction(CloudProviderAliyun, svc, action) {
		return nil, 0, fmt.Errorf("%w: aliyun/%s/%s", ErrCloudActionForbidden, svc, action)
	}
	q := url.Values{}
	q.Set("RegionId", region)
	for k, v := range queryParams {
		if v != "" {
			q.Set(k, v)
		}
	}
	fullURL := aliyunServiceEndpoint(svc, region, overrides) + "/?" + awsCanonicalQueryString(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	SignAliyunACS3Request(req, nil, creds, action, apiVersion, "", now)
	return executeReadOnlyCloudHTTP(ctx, client, policy, CloudProviderAliyun, svc, action, req)
}

func discoverAliyunRows(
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
		r, tr, warn, err := discoverAliyunECS(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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
		r, tr, warn, err := discoverAliyunRDS(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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
		r, tr, warn, err := discoverAliyunRedis(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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
		r, tr, warn, err := discoverAliyunSLB(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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

func discoverAliyunECS(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	nextToken := ""
	for page := 0; page < cloudMaxPagesPerService; page++ {
		params := map[string]string{"MaxResults": "100"}
		if nextToken != "" {
			params["NextToken"] = nextToken
		}
		body, status, err := callAliyunACS3API(ctx, client, policy, creds, region, "ecs", "DescribeInstances", "2014-05-26", params, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aliyun ecs DescribeInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			NextToken string `json:"NextToken"`
			Instances struct {
				Instance []struct {
					InstanceID   string `json:"InstanceId"`
					InstanceName string `json:"InstanceName"`
					HostName     string `json:"HostName"`
					OSName       string `json:"OSName"`
					Status       string `json:"Status"`
					VpcAttrs     struct {
						PrivateIPAddress struct {
							IPAddress []string `json:"IpAddress"`
						} `json:"PrivateIpAddress"`
					} `json:"VpcAttributes"`
					PublicIPAddress struct {
						IPAddress []string `json:"IpAddress"`
					} `json:"PublicIpAddress"`
				} `json:"Instance"`
			} `json:"Instances"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aliyun ecs json: %w", err)
		}
		for _, inst := range resp.Instances.Instance {
			ip := ""
			if len(inst.VpcAttrs.PrivateIPAddress.IPAddress) > 0 {
				ip = inst.VpcAttrs.PrivateIPAddress.IPAddress[0]
			} else if len(inst.PublicIPAddress.IPAddress) > 0 {
				ip = inst.PublicIPAddress.IPAddress[0]
			}
			if row, ok := mapCloudComputeToRow(CloudProviderAliyun, "aliyun-ecs", accountLabel, region, envID, cloudComputeInstance{
				ID: inst.InstanceID, Name: inst.InstanceName, Hostname: inst.HostName, IPAddress: ip, OSName: inst.OSName, State: inst.Status,
			}); ok {
				rows = append(rows, row)
			}
		}
		nextToken = strings.TrimSpace(resp.NextToken)
		if nextToken == "" {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aliyun ecs reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverAliyunRDS(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	for page := 1; page <= cloudMaxPagesPerService; page++ {
		body, status, err := callAliyunACS3API(ctx, client, policy, creds, region, "rds", "DescribeDBInstances", "2014-08-15", map[string]string{
			"PageSize":   "100",
			"PageNumber": strconv.Itoa(page),
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aliyun rds DescribeDBInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			TotalRecordCount int `json:"TotalRecordCount"`
			PageRecordCount  int `json:"PageRecordCount"`
			Items            struct {
				DBInstance []struct {
					ID               string `json:"DBInstanceId"`
					Description      string `json:"DBInstanceDescription"`
					Engine           string `json:"Engine"`
					EngineVersion    string `json:"EngineVersion"`
					ConnectionString string `json:"ConnectionString"`
					Status           string `json:"DBInstanceStatus"`
				} `json:"DBInstance"`
			} `json:"Items"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aliyun rds json: %w", err)
		}
		for _, db := range resp.Items.DBInstance {
			port := defaultPortForEngine(db.Engine)
			if row, ok := mapCloudDatabaseToRow(CloudProviderAliyun, "aliyun-rds", accountLabel, region, envID, cloudDatabaseInstance{
				ID: db.ID, Name: db.Description, Engine: db.Engine, Version: db.EngineVersion,
				Host: db.ConnectionString, Port: port, Role: "primary", State: db.Status,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.Items.DBInstance) == 0 || page*100 >= resp.TotalRecordCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aliyun rds reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverAliyunRedis(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	for page := 1; page <= cloudMaxPagesPerService; page++ {
		body, status, err := callAliyunACS3API(ctx, client, policy, creds, region, "r-kvstore", "DescribeInstances", "2015-01-01", map[string]string{
			"PageSize":   "50",
			"PageNumber": strconv.Itoa(page),
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aliyun r-kvstore DescribeInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			TotalCount int `json:"TotalCount"`
			Instances  struct {
				KVStoreInstance []struct {
					ID               string `json:"InstanceId"`
					Name             string `json:"InstanceName"`
					EngineVersion    string `json:"EngineVersion"`
					ConnectionDomain string `json:"ConnectionDomain"`
					Port             int    `json:"Port"`
					Status           string `json:"InstanceStatus"`
				} `json:"KVStoreInstance"`
			} `json:"Instances"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aliyun redis json: %w", err)
		}
		for _, inst := range resp.Instances.KVStoreInstance {
			port := inst.Port
			if port == 0 {
				port = 6379
			}
			if row, ok := mapCloudDatabaseToRow(CloudProviderAliyun, "aliyun-redis", accountLabel, region, envID, cloudDatabaseInstance{
				ID: inst.ID, Name: inst.Name, Engine: "redis", Version: inst.EngineVersion,
				Host: inst.ConnectionDomain, Port: port, Role: "primary", State: inst.Status,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.Instances.KVStoreInstance) == 0 || page*50 >= resp.TotalCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aliyun redis reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverAliyunSLB(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	for page := 1; page <= cloudMaxPagesPerService; page++ {
		body, status, err := callAliyunACS3API(ctx, client, policy, creds, region, "slb", "DescribeLoadBalancers", "2014-05-15", map[string]string{
			"PageSize":   "100",
			"PageNumber": strconv.Itoa(page),
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aliyun slb DescribeLoadBalancers skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			TotalCount    int `json:"TotalCount"`
			LoadBalancers struct {
				LoadBalancer []struct {
					ID      string `json:"LoadBalancerId"`
					Name    string `json:"LoadBalancerName"`
					Address string `json:"Address"`
					Status  string `json:"LoadBalancerStatus"`
				} `json:"LoadBalancer"`
			} `json:"LoadBalancers"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aliyun slb json: %w", err)
		}
		for _, lb := range resp.LoadBalancers.LoadBalancer {
			if row, ok := mapCloudLoadBalancerToRow(CloudProviderAliyun, "aliyun-slb", accountLabel, region, envID, cloudLoadBalancer{
				ID: lb.ID, Name: lb.Name, IPAddress: lb.Address, DNSName: lb.Address, State: lb.Status,
			}); ok {
				rows = append(rows, row)
			}
		}
		if len(resp.LoadBalancers.LoadBalancer) == 0 || page*100 >= resp.TotalCount {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aliyun slb reached %d-page cap", cloudMaxPagesPerService), nil
}
