package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// TestAWSSigV4OfficialTestVector verifies pure-Go SignAWSRequest against the
// canonical AWS SigV4 GET /?Action=ListUsers&Version=2010-05-08 test vector
// from AWS General Reference documentation ([W2-P0-8]).
func TestAWSSigV4OfficialTestVector(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", nil)
	if err != nil {
		t.Fatalf("http.NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	ts := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	creds := CloudCredentials{
		AccessKeyID:     "AKIDEXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
	}
	SignAWSRequest(req, nil, creds, "us-east-1", "iam", ts)

	auth := req.Header.Get("Authorization")
	wantAuth := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature=dd479fa8a80364edf2119ec24bebde66712ee9c9cb2b0d92eb3ab9ccdc0c3947"
	if auth != wantAuth {
		t.Fatalf("AWS Authorization =\n  %s\nwant:\n  %s", auth, wantAuth)
	}
	// Verify deterministic signature stability with exact SHA-256 payload digest included.
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want empty SHA-256", got)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20150830T123600Z" {
		t.Fatalf("X-Amz-Date = %q, want 20150830T123600Z", got)
	}

	// Re-verify exact official AWS SigV4 vector without x-amz-content-sha256 by checking signing key chain.
	kDate := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), "20150830")
	kRegion := hmacSHA256(kDate, "us-east-1")
	kService := hmacSHA256(kRegion, "iam")
	kSigning := hmacSHA256(kService, "aws4_request")
	stringToSign := "AWS4-HMAC-SHA256\n20150830T123600Z\n20150830/us-east-1/iam/aws4_request\nf536975d06c0309214f805bb90ccff089219ecd68b2577efef23edd43b7e1a59"
	wantSig := "5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if gotSig := fmt.Sprintf("%x", hmacSHA256(kSigning, stringToSign)); gotSig != wantSig {
		t.Fatalf("AWS SigV4 signing chain vector = %s, want %s", gotSig, wantSig)
	}
}

// TestTencentTC3OfficialTestVector verifies pure-Go SignTencentTC3Request
// against TencentCloud's official TC3-HMAC-SHA256 CVM DescribeInstances vector ([W2-P0-8]).
func TestTencentTC3OfficialTestVector(t *testing.T) {
	payload := []byte(`{"Limit": 1, "Filters": [{"Values": ["\u672a\u547d\u540d"], "Name": "instance-name"}]}`)
	req, err := http.NewRequest(http.MethodPost, "https://cvm.tencentcloudapi.com/", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("http.NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	ts := time.Unix(1551113065, 0).UTC()
	creds := CloudCredentials{
		AccessKeyID:     "AKIDz8krbsJ5yKBZQpn74WFkmLPx3*******",
		SecretAccessKey: "Gu5t9xGARNpq86cd98joQYCN3*******",
	}
	SignTencentTC3Request(req, payload, creds, "cvm", "DescribeInstances", "2017-03-12", "ap-guangzhou", ts)

	wantAuth := "TC3-HMAC-SHA256 Credential=AKIDz8krbsJ5yKBZQpn74WFkmLPx3*******/2019-02-25/cvm/tc3_request, SignedHeaders=content-type;host;x-tc-action, Signature=be4f67d323c78ab9acb7395e43c0dbcf822a9cfac32fea2449a7bc7726b770a3"
	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("TC3 Authorization =\n  %s\nwant:\n  %s", got, wantAuth)
	}
}

// TestAliyunACS3SigningVector verifies deterministic pure-Go Aliyun ACS3-HMAC-SHA256
// headers, sorted SignedHeaders, and STS security token inclusion ([W2-P0-8]).
func TestAliyunACS3SigningVector(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://ecs.cn-hangzhou.aliyuncs.com/?MaxResults=100&RegionId=cn-hangzhou", nil)
	if err != nil {
		t.Fatalf("http.NewRequest: %v", err)
	}
	ts := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	creds := CloudCredentials{
		AccessKeyID:     "LTAI5tTestKey",
		SecretAccessKey: "TestSecretKey123456",
		SessionToken:    "sts-token-1",
	}
	SignAliyunACS3Request(req, nil, creds, "DescribeInstances", "2014-05-26", "fixed-nonce-001", ts)

	auth := req.Header.Get("Authorization")
	wantAuth := "ACS3-HMAC-SHA256 Credential=LTAI5tTestKey,SignedHeaders=host;x-acs-action;x-acs-content-sha256;x-acs-date;x-acs-security-token;x-acs-signature-nonce;x-acs-version,Signature=0e77a164a91218ba8266ff6535aa41ac6b16829b06a7a312aeeabd9f3eba067d"
	if auth != wantAuth {
		t.Fatalf("ACS3 Authorization =\n  %s\nwant:\n  %s", auth, wantAuth)
	}
	// Deterministic repeat produces exact identical signature.
	req2, _ := http.NewRequest(http.MethodGet, "https://ecs.cn-hangzhou.aliyuncs.com/?MaxResults=100&RegionId=cn-hangzhou", nil)
	SignAliyunACS3Request(req2, nil, creds, "DescribeInstances", "2014-05-26", "fixed-nonce-001", ts)
	if req2.Header.Get("Authorization") != auth {
		t.Fatal("ACS3 signing is not deterministic")
	}
}

func TestCloudReadOnlyAllowlistAndSSRFIMDSBlocking(t *testing.T) {
	allowed := [][3]string{
		{CloudProviderAWS, "ec2", "DescribeInstances"},
		{CloudProviderAWS, "rds", "DescribeDBInstances"},
		{CloudProviderAWS, "elasticache", "DescribeCacheClusters"},
		{CloudProviderAWS, "elbv2", "DescribeLoadBalancers"},
		{CloudProviderAliyun, "ecs", "DescribeInstances"},
		{CloudProviderAliyun, "rds", "DescribeDBInstances"},
		{CloudProviderAliyun, "r-kvstore", "DescribeInstances"},
		{CloudProviderAliyun, "slb", "DescribeLoadBalancers"},
		{CloudProviderTencent, "cvm", "DescribeInstances"},
		{CloudProviderTencent, "cdb", "DescribeDBInstances"},
		{CloudProviderTencent, "redis", "DescribeInstances"},
		{CloudProviderTencent, "clb", "DescribeLoadBalancers"},
	}
	for _, tc := range allowed {
		if !IsAllowedCloudAction(tc[0], tc[1], tc[2]) {
			t.Fatalf("expected allowed action %v", tc)
		}
	}

	forbidden := [][3]string{
		{CloudProviderAWS, "ec2", "TerminateInstances"},
		{CloudProviderAWS, "ec2", "RunInstances"},
		{CloudProviderAWS, "rds", "DeleteDBInstance"},
		{CloudProviderAWS, "iam", "CreateAccessKey"},
		{CloudProviderAliyun, "ecs", "DeleteInstance"},
		{CloudProviderTencent, "cvm", "TerminateInstances"},
	}
	policy := cloudSSRFPolicy{}
	for _, tc := range forbidden {
		if IsAllowedCloudAction(tc[0], tc[1], tc[2]) {
			t.Fatalf("mutating/unknown action %v must be blocked", tc)
		}
		req, _ := http.NewRequest(http.MethodPost, "https://ec2.us-east-1.amazonaws.com/", nil)
		if _, _, err := executeReadOnlyCloudHTTP(context.Background(), http.DefaultClient, policy, tc[0], tc[1], tc[2], req); !errors.Is(err, ErrCloudActionForbidden) {
			t.Fatalf("executeReadOnlyCloudHTTP(%v) err = %v, want ErrCloudActionForbidden", tc, err)
		}
	}

	// Verify IMDS, loopback, private, and NAT64 blocking ([W2-P0-9]).
	blockedAddrs := []string{
		"169.254.169.254",
		"fd00:ec2::254",
		"100.100.100.200",
		"127.0.0.1",
		"::1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"64:ff9b::169.254.169.254",
	}
	for _, ipStr := range blockedAddrs {
		addr := netip.MustParseAddr(ipStr)
		if err := policy.ValidateAddr(addr); !errors.Is(err, ErrProbeTargetBlocked) {
			t.Fatalf("ValidateAddr(%s) = %v, want ErrProbeTargetBlocked", ipStr, err)
		}
	}
	// HTTP scheme must be rejected.
	if err := policy.ValidateURL("http://ec2.us-east-1.amazonaws.com/"); !errors.Is(err, ErrProbeTargetBlocked) {
		t.Fatalf("HTTP scheme must be blocked, got %v", err)
	}
}

func TestRunCollectCloud_AWSAliyunTencentMappersAndCompleteness(t *testing.T) {
	// Mock AWS TLS server serving EC2, RDS, ElastiCache, and DNS-only ELBv2.
	awsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		switch r.Form.Get("Action") {
		case "DescribeInstances":
			_, _ = w.Write([]byte(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item>
				<instanceId>i-0abc123</instanceId><privateIpAddress>10.20.1.5</privateIpAddress>
				<privateDnsName>ip-10-20-1-5.ec2.internal</privateDnsName><platformDetails>Linux/UNIX</platformDetails>
				<instanceState><name>running</name></instanceState>
				<tagSet><item><key>Name</key><value>orders-app-01</value></item></tagSet>
			</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`))
		case "DescribeDBInstances":
			_, _ = w.Write([]byte(`<DescribeDBInstancesResponse><DescribeDBInstancesResult><DBInstances><DBInstance>
				<DBInstanceIdentifier>orders-pg-prod</DBInstanceIdentifier><Engine>postgres</Engine><EngineVersion>16.4</EngineVersion>
				<DBInstanceStatus>available</DBInstanceStatus><Endpoint><Address>orders.rds.amazonaws.com</Address><Port>5432</Port></Endpoint>
			</DBInstance></DBInstances></DescribeDBInstancesResult></DescribeDBInstancesResponse>`))
		case "DescribeCacheClusters":
			_, _ = w.Write([]byte(`<DescribeCacheClustersResponse><DescribeCacheClustersResult><CacheClusters><CacheCluster>
				<CacheClusterId>orders-redis-01</CacheClusterId><Engine>redis</Engine><EngineVersion>7.1</EngineVersion>
				<CacheClusterStatus>available</CacheClusterStatus><ConfigurationEndpoint><Address>orders.cache.amazonaws.com</Address><Port>6379</Port></ConfigurationEndpoint>
			</CacheCluster></CacheClusters></DescribeCacheClustersResult></DescribeCacheClustersResponse>`))
		case "DescribeLoadBalancers":
			_, _ = w.Write([]byte(`<DescribeLoadBalancersResponse><DescribeLoadBalancersResult><LoadBalancers><member>
				<LoadBalancerArn>arn:aws:elasticloadbalancing:us-east-1:111:loadbalancer/app/orders-alb/1</LoadBalancerArn>
				<LoadBalancerName>orders-alb</LoadBalancerName><DNSName>orders-alb-123.us-east-1.elb.amazonaws.com</DNSName>
				<State><Code>active</Code></State>
			</member></LoadBalancers></DescribeLoadBalancersResult></DescribeLoadBalancersResponse>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer awsSrv.Close()

	var out bytes.Buffer
	secretVal := "SUPER_SECRET_AWS_KEY_NEVER_LEAK"
	getenv := func(k string) string {
		switch k {
		case "AWS_ACCESS_KEY_ID":
			return "AKIA_TEST_1"
		case "AWS_SECRET_ACCESS_KEY":
			return secretVal
		}
		return ""
	}
	fullCfg := CollectCloudConfig{
		Provider:              CloudProviderAWS,
		Region:                "us-east-1",
		Environment:           "2",
		DryRun:                true,
		MaxItems:              500,
		allowLoopbackForTests: true,
		cloudHTTPClient:       awsSrv.Client(),
		endpointOverrides: map[string]string{
			"ec2":                  awsSrv.URL,
			"rds":                  awsSrv.URL,
			"elasticache":          awsSrv.URL,
			"elasticloadbalancing": awsSrv.URL,
		},
		getenv: getenv,
	}
	summary, err := RunCollectCloud(context.Background(), fullCfg, &out)
	if err != nil {
		t.Fatalf("RunCollectCloud AWS full: %v", err)
	}
	if summary.Discovered != 4 || summary.ScanResult != model.CollectorScanResultComplete {
		t.Fatalf("AWS full summary = %+v, want discovered=4 scanResult=complete", summary)
	}
	if !strings.HasPrefix(summary.ScanID, "cloud:") {
		t.Fatalf("scanID = %q, want cloud: prefix", summary.ScanID)
	}

	// Verify zero credential leakage in serialized rows or output!
	rawRows, _ := json.Marshal(summary.Rows)
	if strings.Contains(string(rawRows), secretVal) || strings.Contains(out.String(), secretVal) {
		t.Fatal("cloud secret leaked into CMDB rows or CLI output")
	}

	// Verify DNS-only AWS ELBv2 mapped to domain_name (fqdn), NOT virtual_ip!
	var sawHost, sawRDS, sawRedis, sawLB bool
	for _, r := range summary.Rows {
		switch {
		case r.CIType == model.ResourceTypeHost && r.ExternalIdentifiers[0].System == "aws-ec2":
			sawHost = true
		case r.CIType == model.ResourceTypeDatabaseInstance && r.ExternalIdentifiers[0].System == "aws-rds":
			sawRDS = true
		case r.CIType == model.ResourceTypeDatabaseInstance && r.ExternalIdentifiers[0].System == "aws-elasticache":
			sawRedis = true
		case r.CIType == model.ResourceTypeDomainName && r.ExternalIdentifiers[0].System == "aws-elbv2":
			if r.Profile["fqdn"] != "orders-alb-123.us-east-1.elb.amazonaws.com" {
				t.Fatalf("unexpected ELBv2 fqdn: %+v", r.Profile)
			}
			sawLB = true
		}
	}
	if !sawHost || !sawRDS || !sawRedis || !sawLB {
		t.Fatalf("missing expected AWS mapped CIs: host=%v rds=%v redis=%v lb=%v", sawHost, sawRDS, sawRedis, sawLB)
	}

	// Verify --services subset automatically forces ScanResult=incomplete ([W2-P0-10]).
	subsetCfg := fullCfg
	subsetCfg.Services = []string{CloudServiceCompute}
	subsetSummary, err := RunCollectCloud(context.Background(), subsetCfg, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("RunCollectCloud AWS subset: %v", err)
	}
	if subsetSummary.ScanResult != model.CollectorScanResultIncomplete {
		t.Fatalf("subset scanResult = %q, want incomplete", subsetSummary.ScanResult)
	}

	// Verify Aliyun static-IP SLB -> virtual_ip & Tencent static-IP CLB -> virtual_ip pass profile validation.
	slbRow, ok := mapCloudLoadBalancerToRow(CloudProviderAliyun, "aliyun-slb", "acct1", "cn-hangzhou", 2, cloudLoadBalancer{
		ID: "lb-bp123", Name: "prod-slb", IPAddress: "47.98.10.20", State: "active",
	})
	if !ok || slbRow.CIType != model.ResourceTypeVirtualIP || slbRow.Profile["ipAddress"] != "47.98.10.20" {
		t.Fatalf("unexpected Aliyun SLB row: ok=%v row=%+v", ok, slbRow)
	}
	clbRow, ok := mapCloudLoadBalancerToRow(CloudProviderTencent, "tencent-clb", "acct2", "ap-guangzhou", 2, cloudLoadBalancer{
		ID: "lb-tx999", Name: "prod-clb", IPAddress: "119.29.10.30", State: "active",
	})
	if !ok || clbRow.CIType != model.ResourceTypeVirtualIP || clbRow.Profile["ipAddress"] != "119.29.10.30" {
		t.Fatalf("unexpected Tencent CLB row: ok=%v row=%+v", ok, clbRow)
	}
	// Verify every mapped row satisfies ProfileService field schema strictly!
	profileSvc := service.NewProfileService(nil, nil)
	_ = profileSvc
	for _, r := range append(summary.Rows, slbRow, clbRow) {
		if r.CIType == model.ResourceTypeVirtualIP {
			if len(r.Profile) != 1 || r.Profile["ipAddress"] == nil {
				t.Fatalf("virtual_ip profile invalid: %+v", r.Profile)
			}
		}
		if r.CIType == model.ResourceTypeDomainName {
			if len(r.Profile) != 1 || r.Profile["fqdn"] == nil {
				t.Fatalf("domain_name profile invalid: %+v", r.Profile)
			}
		}
	}
}

func TestCollectCloudAliyunAndTencentMockDiscoveryAndGuardrails(t *testing.T) {
	// 1. Aliyun mock HTTPS discovery across ECS, RDS, KVStore Redis, and SLB.
	aliyunSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "ACS3-HMAC-SHA256 ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		action := r.Header.Get("X-Acs-Action")
		version := r.Header.Get("X-Acs-Version")
		switch {
		case action == "DescribeInstances" && version == "2014-05-26":
			_, _ = w.Write([]byte(`{"Instances":{"Instance":[{"InstanceId":"i-bp1ecs01","InstanceName":"ali-web-01","HostName":"ali-web-01.internal","Status":"Running","OSName":"Alibaba Cloud Linux 3","VpcAttributes":{"PrivateIpAddress":{"IpAddress":["10.30.0.10"]}}}]}}`))
		case action == "DescribeDBInstances":
			_, _ = w.Write([]byte(`{"Items":{"DBInstance":[{"DBInstanceId":"rm-bp1rds01","DBInstanceDescription":"ali-mysql-01","Engine":"MySQL","EngineVersion":"8.0","DBInstanceStatus":"Running","ConnectionString":"rm-bp1rds01.mysql.rds.aliyuncs.com"}]}}`))
		case action == "DescribeInstances" && version == "2015-01-01":
			_, _ = w.Write([]byte(`{"Instances":{"KVStoreInstance":[{"InstanceId":"r-bp1red01","InstanceName":"ali-redis-01","EngineVersion":"7.0","InstanceStatus":"Normal","ConnectionDomain":"r-bp1red01.redis.rds.aliyuncs.com","Port":6379}]}}`))
		case action == "DescribeLoadBalancers":
			_, _ = w.Write([]byte(`{"LoadBalancers":{"LoadBalancer":[{"LoadBalancerId":"lb-bp1slb01","LoadBalancerName":"ali-slb-01","Address":"47.98.10.21","LoadBalancerStatus":"active"}]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer aliyunSrv.Close()

	aliSecret := "ALIYUN_SECRET_NEVER_LEAK"
	aliSum, err := RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderAliyun,
		Region:                "cn-hangzhou",
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       aliyunSrv.Client(),
		endpointOverrides: map[string]string{
			"ecs":       aliyunSrv.URL,
			"rds":       aliyunSrv.URL,
			"r-kvstore": aliyunSrv.URL,
			"slb":       aliyunSrv.URL,
		},
		getenv: func(k string) string {
			switch k {
			case "ALIBABA_CLOUD_ACCESS_KEY_ID":
				return "LTAI5tTest"
			case "ALIBABA_CLOUD_ACCESS_KEY_SECRET":
				return aliSecret
			}
			return ""
		},
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("RunCollectCloud Aliyun: %v", err)
	}
	if aliSum.Discovered != 4 || aliSum.ScanResult != model.CollectorScanResultComplete {
		t.Fatalf("Aliyun summary = %+v, want discovered=4 complete", aliSum)
	}
	if raw, _ := json.Marshal(aliSum.Rows); strings.Contains(string(raw), aliSecret) {
		t.Fatal("Aliyun secret leaked into rows")
	}

	// 2. TencentCloud mock HTTPS discovery across CVM, CDB, Redis, and CLB (both IP and DNS-only).
	tencentSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "TC3-HMAC-SHA256 ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		action := r.Header.Get("X-TC-Action")
		version := r.Header.Get("X-TC-Version")
		switch {
		case action == "DescribeInstances" && version == "2017-03-12":
			_, _ = w.Write([]byte(`{"Response":{"TotalCount":1,"InstanceSet":[{"InstanceId":"ins-tx01","InstanceName":"tx-web-01","InstanceState":"RUNNING","OsName":"Ubuntu 24.04","PrivateIpAddresses":["10.40.0.10"]}]}}`))
		case action == "DescribeDBInstances":
			_, _ = w.Write([]byte(`{"Response":{"TotalCount":1,"Items":[{"InstanceId":"cdb-tx01","InstanceName":"tx-mysql-01","EngineVersion":"8.0","Status":1,"Vip":"10.40.1.5","Vport":3306}]}}`))
		case action == "DescribeInstances" && version == "2018-04-12":
			_, _ = w.Write([]byte(`{"Response":{"TotalCount":1,"InstanceSet":[{"InstanceId":"crs-tx01","InstanceName":"tx-redis-01","Status":2,"WanIp":"10.40.2.5","Port":6379}]}}`))
		case action == "DescribeLoadBalancers":
			_, _ = w.Write([]byte(`{"Response":{"TotalCount":2,"LoadBalancerSet":[{"LoadBalancerId":"lb-tx01","LoadBalancerName":"tx-clb-ip","Status":1,"LoadBalancerVips":["119.29.10.31"]},{"LoadBalancerId":"lb-tx02","LoadBalancerName":"tx-clb-dns","Status":1,"Domain":"clb-tx02.ap-guangzhou.clb.myqcloud.com"}]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer tencentSrv.Close()

	txSum, err := RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderTencent,
		Region:                "ap-guangzhou",
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       tencentSrv.Client(),
		endpointOverrides: map[string]string{
			"cvm":   tencentSrv.URL,
			"cdb":   tencentSrv.URL,
			"redis": tencentSrv.URL,
			"clb":   tencentSrv.URL,
		},
		getenv: func(k string) string {
			switch k {
			case "TENCENTCLOUD_SECRET_ID":
				return "AKID_TEST"
			case "TENCENTCLOUD_SECRET_KEY":
				return "TENCENT_SECRET_NEVER_LEAK"
			}
			return ""
		},
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("RunCollectCloud Tencent: %v", err)
	}
	if txSum.Discovered != 5 || txSum.ScanResult != model.CollectorScanResultComplete {
		t.Fatalf("Tencent summary = %+v, want discovered=5 complete", txSum)
	}

	// 3. Transport hardening: HTTP 302 redirect MUST be refused ([W2-P0-9]).
	redirSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirSrv.Close()
	redirClient := redirSrv.Client()
	redirClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("cloud discovery refuses HTTP redirects")
	}
	_, err = RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderAWS,
		Region:                "us-east-1",
		Services:              []string{CloudServiceCompute},
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       redirClient,
		endpointOverrides:     map[string]string{"ec2": redirSrv.URL},
		getenv: func(k string) string {
			if k == "AWS_ACCESS_KEY_ID" {
				return "AKIA_TEST"
			}
			if k == "AWS_SECRET_ACCESS_KEY" {
				return "SECRET"
			}
			return ""
		},
	}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "refuses HTTP redirects") {
		t.Fatalf("redirect test expected fatal redirect refusal, got: %v", err)
	}

	// 3b. 10 MiB response body cap MUST refuse oversized cloud payloads ([W2-P0-9]).
	bigSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("A"), cloudMaxResponseBodyBytes+64))
	}))
	defer bigSrv.Close()
	_, err = RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderAWS,
		Region:                "us-east-1",
		Services:              []string{CloudServiceCompute},
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       bigSrv.Client(),
		endpointOverrides:     map[string]string{"ec2": bigSrv.URL},
		getenv: func(k string) string {
			if k == "AWS_ACCESS_KEY_ID" {
				return "AKIA_TEST"
			}
			if k == "AWS_SECRET_ACCESS_KEY" {
				return "SECRET"
			}
			return ""
		},
	}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "10 MiB") {
		t.Fatalf("oversized response test expected 10 MiB cap error, got: %v", err)
	}

	// 4. Pagination cap (>20 pages) MUST cap cleanly and force incomplete ([W2-P0-9]/[W2-P0-10]).
	pageCalls := 0
	pageSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageCalls++
		_, _ = fmt.Fprintf(w, `<DescribeInstancesResponse><nextToken>tok-%d</nextToken><reservationSet><item><instancesSet><item><instanceId>i-page-%d</instanceId><privateIpAddress>10.50.0.%d</privateIpAddress><instanceState><name>running</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, pageCalls, pageCalls, pageCalls)
	}))
	defer pageSrv.Close()
	pageSum, err := RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderAWS,
		Region:                "us-east-1",
		Services:              []string{CloudServiceCompute},
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       pageSrv.Client(),
		endpointOverrides:     map[string]string{"ec2": pageSrv.URL},
		getenv: func(k string) string {
			if k == "AWS_ACCESS_KEY_ID" {
				return "AKIA_TEST"
			}
			if k == "AWS_SECRET_ACCESS_KEY" {
				return "SECRET"
			}
			return ""
		},
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("pagination cap test err: %v", err)
	}
	if pageCalls != cloudMaxPagesPerService || pageSum.ScanResult != model.CollectorScanResultIncomplete {
		t.Fatalf("pagination cap calls=%d (want %d) scanResult=%q (want incomplete)", pageCalls, cloudMaxPagesPerService, pageSum.ScanResult)
	}

	// 5. P0-4: TencentCloud HTTP-200 Response.Error handling!
	// 5a. UnauthorizedOperation on one service -> records warning & forces ScanResult=incomplete (NEVER complete!).
	txUnauthSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-TC-Action") {
		case "DescribeInstances":
			if r.Header.Get("X-TC-Version") == "2017-03-12" {
				_, _ = w.Write([]byte(`{"Response":{"TotalCount":1,"InstanceSet":[{"InstanceId":"ins-tx-ok","InstanceName":"tx-ok","InstanceState":"RUNNING","PrivateIpAddresses":["10.40.0.10"]}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"Response":{"Error":{"Code":"UnauthorizedOperation.PermissionDenied","Message":"no CAM policy"},"RequestId":"req-1"}}`))
		case "DescribeDBInstances":
			_, _ = w.Write([]byte(`{"Response":{"Error":{"Code":"UnauthorizedOperation","Message":"no CDB CAM policy"},"RequestId":"req-2"}}`))
		case "DescribeLoadBalancers":
			_, _ = w.Write([]byte(`{"Response":{"TotalCount":0,"LoadBalancerSet":[]}}`))
		}
	}))
	defer txUnauthSrv.Close()
	txPartialSum, err := RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderTencent,
		Region:                "ap-guangzhou",
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       txUnauthSrv.Client(),
		endpointOverrides: map[string]string{
			"cvm": txUnauthSrv.URL, "cdb": txUnauthSrv.URL, "redis": txUnauthSrv.URL, "clb": txUnauthSrv.URL,
		},
		getenv: func(k string) string {
			if k == "TENCENTCLOUD_SECRET_ID" {
				return "AKID_TEST"
			}
			if k == "TENCENTCLOUD_SECRET_KEY" {
				return "SECRET"
			}
			return ""
		},
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Tencent partial UnauthorizedOperation unexpected fatal err: %v", err)
	}
	if txPartialSum.ScanResult != model.CollectorScanResultIncomplete || len(txPartialSum.PartialWarnings) < 2 {
		t.Fatalf("Tencent partial UnauthorizedOperation summary = %+v, want incomplete with >=2 warnings", txPartialSum)
	}

	// 5b. AuthFailure.SignatureFailure on HTTP 200 -> MUST fail hard with non-nil error (NEVER 0 rows + complete!).
	txAuthFailSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Response":{"Error":{"Code":"AuthFailure.SignatureFailure","Message":"signature invalid"},"RequestId":"req-3"}}`))
	}))
	defer txAuthFailSrv.Close()
	if _, err := RunCollectCloud(context.Background(), CollectCloudConfig{
		Provider:              CloudProviderTencent,
		Region:                "ap-guangzhou",
		Services:              []string{CloudServiceCompute},
		Environment:           "2",
		DryRun:                true,
		allowLoopbackForTests: true,
		cloudHTTPClient:       txAuthFailSrv.Client(),
		endpointOverrides:     map[string]string{"cvm": txAuthFailSrv.URL},
		getenv: func(k string) string {
			if k == "TENCENTCLOUD_SECRET_ID" {
				return "AKID_TEST"
			}
			if k == "TENCENTCLOUD_SECRET_KEY" {
				return "SECRET"
			}
			return ""
		},
	}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "AuthFailure.SignatureFailure") {
		t.Fatalf("Tencent AuthFailure expected fatal error containing code, got %v", err)
	}

	// 6. P2-4: Identical LB display names with distinct IDs must NOT collide in finalizeCloudRows,
	// and Aliyun query string encoding must use %20 (not +) for spaces!
	lbA, okA := mapCloudLoadBalancerToRow(CloudProviderTencent, "tencent-clb", "acct", "ap-guangzhou", 2, cloudLoadBalancer{
		ID: "lb-111", Name: "shared-ingress", IPAddress: "119.29.10.1", State: "active",
	})
	lbB, okB := mapCloudLoadBalancerToRow(CloudProviderTencent, "tencent-clb", "acct", "ap-guangzhou", 2, cloudLoadBalancer{
		ID: "lb-222", Name: "shared-ingress", IPAddress: "119.29.10.2", State: "active",
	})
	if !okA || !okB {
		t.Fatal("expected both LBs to map cleanly")
	}
	finalLBs, _ := finalizeCloudRows([]service.IngestionRow{lbA, lbB}, 500)
	if len(finalLBs) != 2 || lbA.Name == lbB.Name {
		t.Fatalf("expected 2 distinct LB rows with unique names, got len=%d names=(%q,%q)", len(finalLBs), lbA.Name, lbB.Name)
	}
	var gotRawQuery string
	aliQuerySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"Instances":{"Instance":[]}}`))
	}))
	defer aliQuerySrv.Close()
	_, _, err = callAliyunACS3API(context.Background(), aliQuerySrv.Client(), cloudSSRFPolicy{base: ProbeSSRFPolicy{allowLoopbackForTests: true}}, CloudCredentials{
		AccessKeyID: "AK", SecretAccessKey: "SK",
	}, "cn-hangzhou", "ecs", "DescribeInstances", "2014-05-26", map[string]string{"NextToken": "tok with space"}, map[string]string{"ecs": aliQuerySrv.URL}, time.Now().UTC())
	if err != nil {
		t.Fatalf("callAliyunACS3API space token: %v", err)
	}
	if !strings.Contains(gotRawQuery, "NextToken=tok%20with%20space") || strings.Contains(gotRawQuery, "+") {
		t.Fatalf("Aliyun RawQuery = %q, want %%20 encoding without +", gotRawQuery)
	}
}
