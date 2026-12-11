package opscli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/service"
)

// SignAWSRequest signs req with pure-Go stdlib AWS Signature Version 4
// (AWS4-HMAC-SHA256) using canonical URI, sorted query encoding, signed headers,
// and SHA-256 payload digest (ADR-10 / [W2-P0-8]).
func SignAWSRequest(req *http.Request, payload []byte, creds CloudCredentials, region, serviceName string, now time.Time) {
	nowUTC := now.UTC()
	amzDate := nowUTC.Format("20060102T150405Z")
	dateStamp := nowUTC.Format("20060102")

	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Host = host
	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := awsCanonicalQueryString(req.URL.Query())

	headerNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if ct := strings.TrimSpace(req.Header.Get("Content-Type")); ct != "" {
		headerNames = append(headerNames, "content-type")
	}
	if creds.SessionToken != "" {
		headerNames = append(headerNames, "x-amz-security-token")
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
		canonHeaders.WriteString(collapseSpaces(val))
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
	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, serviceName)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, serviceName)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func awsCanonicalQueryString(vals url.Values) string {
	if len(vals) == 0 {
		return ""
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		vs := append([]string(nil), vals[k]...)
		sort.Strings(vs)
		ek := awsPercentEncode(k)
		for _, v := range vs {
			pairs = append(pairs, ek+"="+awsPercentEncode(v))
		}
	}
	return strings.Join(pairs, "&")
}

func awsPercentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func awsServiceEndpoint(servicePrefix, region string, overrides map[string]string) string {
	if overrides != nil {
		if ov := strings.TrimSpace(overrides[servicePrefix]); ov != "" {
			return strings.TrimRight(ov, "/")
		}
	}
	suffix := "amazonaws.com"
	if strings.HasPrefix(region, "cn-") {
		suffix = "amazonaws.com.cn"
	}
	return fmt.Sprintf("https://%s.%s.%s", servicePrefix, region, suffix)
}

func callAWSQueryAPI(
	ctx context.Context,
	client *http.Client,
	policy cloudSSRFPolicy,
	creds CloudCredentials,
	region, servicePrefix, signingService, action, apiVersion string,
	extraParams map[string]string,
	overrides map[string]string,
	now time.Time,
) ([]byte, int, error) {
	if !IsAllowedCloudAction(CloudProviderAWS, servicePrefix, action) {
		return nil, 0, fmt.Errorf("%w: aws/%s/%s", ErrCloudActionForbidden, servicePrefix, action)
	}
	params := url.Values{}
	params.Set("Action", action)
	params.Set("Version", apiVersion)
	for k, v := range extraParams {
		if v != "" {
			params.Set(k, v)
		}
	}
	bodyBytes := []byte(params.Encode())
	endpoint := awsServiceEndpoint(servicePrefix, region, overrides) + "/"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	SignAWSRequest(req, bodyBytes, creds, region, signingService, now)
	return executeReadOnlyCloudHTTP(ctx, client, policy, CloudProviderAWS, servicePrefix, action, req)
}

func discoverAWSRows(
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
		r, tr, warn, err := discoverAWSEC2(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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
		r, tr, warn, err := discoverAWSRDS(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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
		r, tr, warn, err := discoverAWSElastiCache(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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
		r, tr, warn, err := discoverAWSELBv2(ctx, client, policy, creds, region, accountLabel, envID, overrides, nowFn)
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

func discoverAWSEC2(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	nextToken := ""
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callAWSQueryAPI(ctx, client, policy, creds, region, "ec2", "ec2", "DescribeInstances", "2016-11-15", map[string]string{"NextToken": nextToken}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aws ec2 DescribeInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			NextToken      string `xml:"nextToken"`
			ReservationSet []struct {
				Instances []struct {
					InstanceID       string `xml:"instanceId"`
					PrivateIPAddress string `xml:"privateIpAddress"`
					IPAddress        string `xml:"ipAddress"`
					PrivateDNSName   string `xml:"privateDnsName"`
					PlatformDetails  string `xml:"platformDetails"`
					State            struct {
						Name string `xml:"name"`
					} `xml:"instanceState"`
					Tags []struct {
						Key   string `xml:"key"`
						Value string `xml:"value"`
					} `xml:"tagSet>item"`
				} `xml:"instancesSet>item"`
			} `xml:"reservationSet>item"`
		}
		if err := xml.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aws ec2 xml: %w", err)
		}
		for _, res := range resp.ReservationSet {
			for _, inst := range res.Instances {
				if strings.EqualFold(inst.State.Name, "terminated") {
					continue
				}
				name := inst.InstanceID
				for _, tag := range inst.Tags {
					if tag.Key == "Name" && strings.TrimSpace(tag.Value) != "" {
						name = strings.TrimSpace(tag.Value)
						break
					}
				}
				ip := inst.PrivateIPAddress
				if ip == "" {
					ip = inst.IPAddress
				}
				hostname := inst.PrivateDNSName
				if hostname == "" {
					hostname = name
				}
				if row, ok := mapCloudComputeToRow(CloudProviderAWS, "aws-ec2", accountLabel, region, envID, cloudComputeInstance{
					ID: inst.InstanceID, Name: name, Hostname: hostname, IPAddress: ip, OSName: inst.PlatformDetails, State: inst.State.Name,
				}); ok {
					rows = append(rows, row)
				}
			}
		}
		nextToken = strings.TrimSpace(resp.NextToken)
		if nextToken == "" {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aws ec2 reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverAWSRDS(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	marker := ""
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callAWSQueryAPI(ctx, client, policy, creds, region, "rds", "rds", "DescribeDBInstances", "2014-10-31", map[string]string{"Marker": marker}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aws rds DescribeDBInstances skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Marker      string `xml:"DescribeDBInstancesResult>Marker"`
			DBInstances []struct {
				ID            string `xml:"DBInstanceIdentifier"`
				Engine        string `xml:"Engine"`
				EngineVersion string `xml:"EngineVersion"`
				Status        string `xml:"DBInstanceStatus"`
				Endpoint      struct {
					Address string `xml:"Address"`
					Port    int    `xml:"Port"`
				} `xml:"Endpoint"`
			} `xml:"DescribeDBInstancesResult>DBInstances>DBInstance"`
		}
		if err := xml.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aws rds xml: %w", err)
		}
		for _, db := range resp.DBInstances {
			if row, ok := mapCloudDatabaseToRow(CloudProviderAWS, "aws-rds", accountLabel, region, envID, cloudDatabaseInstance{
				ID: db.ID, Name: db.ID, Engine: db.Engine, Version: db.EngineVersion,
				Host: db.Endpoint.Address, Port: db.Endpoint.Port, Role: "primary", State: db.Status,
			}); ok {
				rows = append(rows, row)
			}
		}
		marker = strings.TrimSpace(resp.Marker)
		if marker == "" {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aws rds reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverAWSElastiCache(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	marker := ""
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callAWSQueryAPI(ctx, client, policy, creds, region, "elasticache", "elasticache", "DescribeCacheClusters", "2015-02-02", map[string]string{
			"ShowCacheNodeInfo": "true",
			"Marker":            marker,
		}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aws elasticache DescribeCacheClusters skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Marker        string `xml:"DescribeCacheClustersResult>Marker"`
			CacheClusters []struct {
				ID            string `xml:"CacheClusterId"`
				Engine        string `xml:"Engine"`
				EngineVersion string `xml:"EngineVersion"`
				Status        string `xml:"CacheClusterStatus"`
				ConfigEndpt   struct {
					Address string `xml:"Address"`
					Port    int    `xml:"Port"`
				} `xml:"ConfigurationEndpoint"`
				Nodes []struct {
					Endpoint struct {
						Address string `xml:"Address"`
						Port    int    `xml:"Port"`
					} `xml:"Endpoint"`
				} `xml:"CacheNodes>CacheNode"`
			} `xml:"DescribeCacheClustersResult>CacheClusters>CacheCluster"`
		}
		if err := xml.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aws elasticache xml: %w", err)
		}
		for _, c := range resp.CacheClusters {
			host := c.ConfigEndpt.Address
			port := c.ConfigEndpt.Port
			if host == "" && len(c.Nodes) > 0 {
				host = c.Nodes[0].Endpoint.Address
				port = c.Nodes[0].Endpoint.Port
			}
			if port == 0 {
				port = 6379
			}
			engine := c.Engine
			if engine == "" {
				engine = "redis"
			}
			if row, ok := mapCloudDatabaseToRow(CloudProviderAWS, "aws-elasticache", accountLabel, region, envID, cloudDatabaseInstance{
				ID: c.ID, Name: c.ID, Engine: engine, Version: c.EngineVersion,
				Host: host, Port: port, Role: "primary", State: c.Status,
			}); ok {
				rows = append(rows, row)
			}
		}
		marker = strings.TrimSpace(resp.Marker)
		if marker == "" {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aws elasticache reached %d-page cap", cloudMaxPagesPerService), nil
}

func discoverAWSELBv2(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, creds CloudCredentials, region, accountLabel string, envID uint64, overrides map[string]string, nowFn func() time.Time) ([]service.IngestionRow, bool, string, error) {
	var rows []service.IngestionRow
	marker := ""
	for page := 0; page < cloudMaxPagesPerService; page++ {
		body, status, err := callAWSQueryAPI(ctx, client, policy, creds, region, "elasticloadbalancing", "elasticloadbalancing", "DescribeLoadBalancers", "2015-12-01", map[string]string{"Marker": marker}, overrides, nowFn())
		if err != nil {
			if status == http.StatusForbidden {
				return rows, false, "aws elbv2 DescribeLoadBalancers skipped (HTTP 403)", nil
			}
			return nil, false, "", err
		}
		var resp struct {
			Marker        string `xml:"DescribeLoadBalancersResult>NextMarker"`
			LoadBalancers []struct {
				ARN     string `xml:"LoadBalancerArn"`
				Name    string `xml:"LoadBalancerName"`
				DNSName string `xml:"DNSName"`
				State   struct {
					Code string `xml:"Code"`
				} `xml:"State"`
			} `xml:"DescribeLoadBalancersResult>LoadBalancers>member"`
		}
		if err := xml.Unmarshal(body, &resp); err != nil {
			return nil, false, "", fmt.Errorf("decode aws elbv2 xml: %w", err)
		}
		for _, lb := range resp.LoadBalancers {
			id := lb.Name
			if lb.ARN != "" {
				id = lb.ARN
			}
			if row, ok := mapCloudLoadBalancerToRow(CloudProviderAWS, "aws-elbv2", accountLabel, region, envID, cloudLoadBalancer{
				ID: id, Name: lb.Name, DNSName: lb.DNSName, State: lb.State.Code,
			}); ok {
				rows = append(rows, row)
			}
		}
		marker = strings.TrimSpace(resp.Marker)
		if marker == "" {
			return rows, false, "", nil
		}
	}
	return rows, true, fmt.Sprintf("aws elbv2 reached %d-page cap", cloudMaxPagesPerService), nil
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
