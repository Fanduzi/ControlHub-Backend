package opscli

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	CloudProviderAWS     = "aws"
	CloudProviderAliyun  = "aliyun"
	CloudProviderTencent = "tencent"

	CloudServiceCompute = "compute"
	CloudServiceRDS     = "rds"
	CloudServiceRedis   = "redis"
	CloudServiceLB      = "lb"

	cloudCollectorSource       = "controlhub-cloud-collector"
	cloudMaxPagesPerService    = 20
	cloudMaxResponseBodyBytes  = 10 << 20 // 10 MiB
	defaultCollectCloudTimeout = 30 * time.Second
)

var (
	allCloudServices = []string{CloudServiceCompute, CloudServiceLB, CloudServiceRDS, CloudServiceRedis}
	cloudRegionRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)
	cgnatPrefix      = netip.MustParsePrefix("100.64.0.0/10")
)

// ErrCloudActionForbidden indicates a cloud API call attempted an action not on
// the hardcoded read-only discovery allowlist (ADR-10 / [W2-P0-8]).
var ErrCloudActionForbidden = errors.New("cloud API action blocked by read-only discovery allowlist")

// CloudCredentials holds ephemeral provider credentials loaded strictly from
// environment variables (NEVER CLI flags, NEVER logged, NEVER serialized).
type CloudCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// CollectCloudConfig controls one execution of `controlhub collect cloud`.
type CollectCloudConfig struct {
	Provider        string
	Region          string
	Services        []string
	ServicesSubset  bool
	AccountLabel    string
	Environment     string
	ServerURL       string
	TokenEnv        string
	Token           string
	AccessKeyEnv    string
	SecretKeyEnv    string
	SessionTokenEnv string
	MaxItems        int
	ScanID          string
	Timeout         time.Duration
	DryRun          bool
	AutoConfirm     bool
	AllowCIDRs      []netip.Prefix

	// Separate HTTP clients isolate cloud API auth from ControlHub API auth.
	ControlHubClient *http.Client
	Now              func() time.Time

	// Test-only hooks (never exposed via CLI flags).
	allowLoopbackForTests bool
	endpointOverrides     map[string]string
	cloudHTTPClient       *http.Client
	getenv                func(string) string
}

// WithCloudTestHooks attaches local TLS mock cloud endpoints for integration
// tests. Endpoint overrides are intentionally never exposed as CLI flags.
func (c CollectCloudConfig) WithCloudTestHooks(client *http.Client, endpoints map[string]string, getenv func(string) string) CollectCloudConfig {
	c.allowLoopbackForTests = true
	c.cloudHTTPClient = client
	c.endpointOverrides = endpoints
	c.getenv = getenv
	return c
}

// IsAllowedCloudAction enforces the hardcoded read-only action allowlist before
// any cloud HTTP request is signed or dispatched (ADR-10 / [W2-P0-8]).
func IsAllowedCloudAction(provider, svc, action string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	s := strings.ToLower(strings.TrimSpace(svc))
	a := strings.TrimSpace(action)
	switch p {
	case CloudProviderAWS:
		switch s {
		case "ec2":
			return a == "DescribeInstances"
		case "rds":
			return a == "DescribeDBInstances"
		case "elasticache":
			return a == "DescribeCacheClusters" || a == "DescribeReplicationGroups"
		case "elbv2", "elasticloadbalancing":
			return a == "DescribeLoadBalancers"
		}
	case CloudProviderAliyun:
		switch s {
		case "ecs":
			return a == "DescribeInstances"
		case "rds":
			return a == "DescribeDBInstances"
		case "r-kvstore":
			return a == "DescribeInstances"
		case "slb":
			return a == "DescribeLoadBalancers"
		case "alb":
			return a == "ListLoadBalancers"
		}
	case CloudProviderTencent:
		switch s {
		case "cvm":
			return a == "DescribeInstances"
		case "cdb":
			return a == "DescribeDBInstances"
		case "redis":
			return a == "DescribeInstances"
		case "clb":
			return a == "DescribeLoadBalancers"
		}
	}
	return false
}

// ParseCollectCloudFlags parses and validates CLI flags for `controlhub collect cloud`.
// Cloud and ControlHub secrets are read strictly via env-var indirection, NEVER value flags.
func ParseCollectCloudFlags(args []string, getenv func(string) string, stderr io.Writer) (CollectCloudConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	defaultURL := strings.TrimSpace(getenv("CONTROLHUB_SERVER_URL"))
	if defaultURL == "" {
		defaultURL = DefaultCollectorServerURL
	}

	fs := flag.NewFlagSet("collect cloud", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	provider := fs.String("provider", "", "Cloud provider: aws, aliyun, or tencent (required)")
	region := fs.String("region", "", "Target cloud region (e.g. us-east-1, cn-hangzhou, ap-guangzhou)")
	servicesRaw := fs.String("services", "", "Optional comma-separated service subset: compute,rds,redis,lb (subset marks scan incomplete)")
	accountLabel := fs.String("account-label", "", "Optional non-secret logical account alias for external IDs (default: default)")
	serverURL := fs.String("server-url", defaultURL, "ControlHub API base URL")
	tokenEnv := fs.String("token-env", DefaultCollectorTokenEnv, "Env var holding ControlHub chmp_ inventory:ingest bearer token")
	accessKeyEnv := fs.String("access-key-env", "", "Optional env var name override for cloud access key ID")
	secretKeyEnv := fs.String("secret-key-env", "", "Optional env var name override for cloud secret access key")
	sessionTokenEnv := fs.String("session-token-env", "", "Optional env var name override for cloud session/STS token")
	environment := fs.String("environment", "", "Target ControlHub environment ID, slug, or name")
	maxItems := fs.Int("max-items", service.MaxIngestionRows, "Maximum discovered CIs to submit (1..500; truncations mark scan incomplete)")
	scanID := fs.String("scan-id", "", "Optional collector scan idempotency key (<= 255 bytes)")
	timeout := fs.Duration("timeout", defaultCollectCloudTimeout, "Per-request HTTP timeout")
	dryRun := fs.Bool("dry-run", false, "Discover cloud CIs and preview without calling /admin/ingestions/confirm")
	autoConfirm := fs.Bool("auto-confirm", false, "Automatically call /admin/ingestions/confirm when preview is confirmable")
	allowCIDRsRaw := fs.String("allow-cidrs", "", "Optional comma-separated CIDR allowlist for private cloud endpoints")

	if err := fs.Parse(args); err != nil {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: err}
	}
	if fs.NArg() > 0 {
		return CollectCloudConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("unexpected arguments for collect cloud: %s", strings.Join(fs.Args(), " ")),
		}
	}

	p := strings.ToLower(strings.TrimSpace(*provider))
	switch p {
	case CloudProviderAWS, CloudProviderAliyun, CloudProviderTencent:
	default:
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: errors.New("--provider must be one of aws, aliyun, or tencent")}
	}
	reg := strings.ToLower(strings.TrimSpace(*region))
	if !cloudRegionRegex.MatchString(reg) {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: errors.New("--region must be a valid lowercase region identifier (e.g. us-east-1, cn-hangzhou)")}
	}
	services, isSubset, err := parseCloudServicesFlag(*servicesRaw)
	if err != nil {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: err}
	}
	normalizedURL, err := normalizeCollectorServerURL(*serverURL)
	if err != nil {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: err}
	}
	tokEnv := strings.TrimSpace(*tokenEnv)
	if !envVarNamePattern.MatchString(tokEnv) {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: fmt.Errorf("--token-env must be a valid env var name (got %q)", tokEnv)}
	}
	akEnv, skEnv, stEnv := defaultCloudCredEnvNames(p)
	if v := strings.TrimSpace(*accessKeyEnv); v != "" {
		if !envVarNamePattern.MatchString(v) {
			return CollectCloudConfig{}, &CollectHealthUsageError{Err: fmt.Errorf("--access-key-env must be a valid env var name (got %q)", v)}
		}
		akEnv = v
	}
	if v := strings.TrimSpace(*secretKeyEnv); v != "" {
		if !envVarNamePattern.MatchString(v) {
			return CollectCloudConfig{}, &CollectHealthUsageError{Err: fmt.Errorf("--secret-key-env must be a valid env var name (got %q)", v)}
		}
		skEnv = v
	}
	if v := strings.TrimSpace(*sessionTokenEnv); v != "" {
		if !envVarNamePattern.MatchString(v) {
			return CollectCloudConfig{}, &CollectHealthUsageError{Err: fmt.Errorf("--session-token-env must be a valid env var name (got %q)", v)}
		}
		stEnv = v
	}
	if *timeout <= 0 {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: errors.New("--timeout must be positive")}
	}
	if *maxItems < 1 || *maxItems > service.MaxIngestionRows {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: fmt.Errorf("--max-items must be between 1 and %d", service.MaxIngestionRows)}
	}
	allowCIDRs, err := ParseAllowCIDRs(*allowCIDRsRaw)
	if err != nil {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: err}
	}
	cleanScanID := strings.TrimSpace(*scanID)
	if len(cleanScanID) > service.MaxCollectorScanIDBytes {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: fmt.Errorf("--scan-id must not exceed %d bytes", service.MaxCollectorScanIDBytes)}
	}
	token := strings.TrimSpace(getenv(tokEnv))
	if !*dryRun && token == "" {
		return CollectCloudConfig{}, fmt.Errorf("collector bearer token env var %s is not set (configure a Machine Credential with inventory:ingest scope)", tokEnv)
	}
	if !*dryRun && strings.TrimSpace(*environment) == "" {
		return CollectCloudConfig{}, &CollectHealthUsageError{Err: errors.New("--environment is required")}
	}

	return CollectCloudConfig{
		Provider:        p,
		Region:          reg,
		Services:        services,
		ServicesSubset:  isSubset,
		AccountLabel:    strings.TrimSpace(*accountLabel),
		Environment:     strings.TrimSpace(*environment),
		ServerURL:       normalizedURL,
		TokenEnv:        tokEnv,
		Token:           token,
		AccessKeyEnv:    akEnv,
		SecretKeyEnv:    skEnv,
		SessionTokenEnv: stEnv,
		MaxItems:        *maxItems,
		ScanID:          cleanScanID,
		Timeout:         *timeout,
		DryRun:          *dryRun,
		AutoConfirm:     *autoConfirm,
		AllowCIDRs:      allowCIDRs,
		getenv:          getenv,
	}, nil
}

func defaultCloudCredEnvNames(provider string) (akEnv, skEnv, stEnv string) {
	switch provider {
	case CloudProviderAWS:
		return "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"
	case CloudProviderAliyun:
		return "ALIBABA_CLOUD_ACCESS_KEY_ID", "ALIBABA_CLOUD_ACCESS_KEY_SECRET", "ALIBABA_CLOUD_SECURITY_TOKEN"
	case CloudProviderTencent:
		return "TENCENTCLOUD_SECRET_ID", "TENCENTCLOUD_SECRET_KEY", "TENCENTCLOUD_TOKEN"
	default:
		return "", "", ""
	}
}

func parseCloudServicesFlag(raw string) ([]string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return append([]string(nil), allCloudServices...), false, nil
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		svc := strings.ToLower(strings.TrimSpace(part))
		switch svc {
		case CloudServiceCompute, CloudServiceRDS, CloudServiceRedis, CloudServiceLB:
		default:
			return nil, false, fmt.Errorf("--services contains unsupported service %q (allowed: compute, rds, redis, lb)", part)
		}
		if _, dup := seen[svc]; dup {
			continue
		}
		seen[svc] = struct{}{}
		out = append(out, svc)
	}
	sort.Strings(out)
	return out, len(out) < len(allCloudServices), nil
}

// cloudSSRFPolicy wraps ProbeSSRFPolicy to enforce dial-time IMDS, loopback,
// NAT64, link-local, AND private/CGNAT IP blocking for public cloud API clients.
type cloudSSRFPolicy struct {
	base ProbeSSRFPolicy
}

func (p cloudSSRFPolicy) ValidateAddr(addr netip.Addr) error {
	if err := p.base.ValidateAddr(addr); err != nil {
		return err
	}
	clean := addr.WithZone("").Unmap()
	if clean.IsLoopback() && p.base.allowLoopbackForTests {
		return nil
	}
	if len(p.base.AllowCIDRs) > 0 {
		// Explicit AllowCIDRs already validated in p.base.ValidateAddr.
		return nil
	}
	if clean.IsPrivate() || cgnatPrefix.Contains(clean) {
		return fmt.Errorf("%w: private or CGNAT address blocked for cloud API", ErrProbeTargetBlocked)
	}
	return nil
}

func (p cloudSSRFPolicy) ValidateURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return fmt.Errorf("%w: cloud API endpoint must be https:// without embedded credentials", ErrProbeTargetBlocked)
	}
	host := u.Hostname()
	if err := p.base.ValidateHostname(host); err != nil {
		return err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return p.ValidateAddr(addr)
	}
	return nil
}

func (p cloudSSRFPolicy) DialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrProbeTargetBlocked)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: non-IP dial address", ErrProbeTargetBlocked)
	}
	return p.ValidateAddr(addr)
}

func buildSafeCloudHTTPClient(policy cloudSSRFPolicy, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultCollectCloudTimeout
	}
	dialer := &net.Dialer{
		Timeout: timeout,
		Control: policy.DialControl,
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil, // NoProxy prevents SSRF/credential leakage via ambient HTTP_PROXY
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: min(timeout, 10*time.Second),
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// RunCollectCloud executes pure-Go read-only cloud asset discovery for AWS,
// Aliyun, or TencentCloud and submits validated CMDB rows to ControlHub.
func RunCollectCloud(ctx context.Context, cfg CollectCloudConfig, out io.Writer) (DiscoverySubmitSummary, error) {
	summary := DiscoverySubmitSummary{
		Source:     "cloud",
		DryRun:     cfg.DryRun,
		ScanResult: model.CollectorScanResultComplete,
	}
	if cfg.MaxItems == 0 {
		cfg.MaxItems = service.MaxIngestionRows
	}
	if cfg.MaxItems < 1 || cfg.MaxItems > service.MaxIngestionRows {
		return summary, fmt.Errorf("maxItems must be between 1 and %d", service.MaxIngestionRows)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultCollectCloudTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	getenv := cfg.getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if len(cfg.Services) == 0 {
		cfg.Services = append([]string(nil), allCloudServices...)
	} else if len(cfg.Services) < len(allCloudServices) {
		cfg.ServicesSubset = true
	}

	akEnv, skEnv, stEnv := cfg.AccessKeyEnv, cfg.SecretKeyEnv, cfg.SessionTokenEnv
	if akEnv == "" || skEnv == "" {
		defAK, defSK, defST := defaultCloudCredEnvNames(cfg.Provider)
		if akEnv == "" {
			akEnv = defAK
		}
		if skEnv == "" {
			skEnv = defSK
		}
		if stEnv == "" {
			stEnv = defST
		}
	}
	creds := CloudCredentials{
		AccessKeyID:     strings.TrimSpace(getenv(akEnv)),
		SecretAccessKey: strings.TrimSpace(getenv(skEnv)),
		SessionToken:    strings.TrimSpace(getenv(stEnv)),
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return summary, fmt.Errorf("cloud credentials missing: set %s and %s environment variables", akEnv, skEnv)
	}

	serverURL := ""
	if strings.TrimSpace(cfg.ServerURL) != "" {
		var err error
		serverURL, err = normalizeCollectorServerURL(cfg.ServerURL)
		if err != nil {
			return summary, err
		}
	}
	if !cfg.DryRun {
		if serverURL == "" {
			return summary, errors.New("--server-url is required")
		}
		if strings.TrimSpace(cfg.Token) == "" {
			return summary, errors.New("collector bearer token is required")
		}
	}

	policy := cloudSSRFPolicy{
		base: ProbeSSRFPolicy{
			AllowCIDRs:            cfg.AllowCIDRs,
			allowLoopbackForTests: cfg.allowLoopbackForTests,
		},
	}
	cloudClient := cfg.cloudHTTPClient
	if cloudClient == nil {
		cloudClient = buildSafeCloudHTTPClient(policy, cfg.Timeout)
	}
	chClient := cfg.ControlHubClient
	if chClient == nil {
		chClient = newControlHubCollectorClient(cfg.Timeout)
	}

	envID, err := resolveDiscoveryEnvironmentID(ctx, chClient, serverURL, cfg.Token, cfg.Environment, cfg.DryRun)
	if err != nil {
		return summary, err
	}
	summary.EnvironmentID = envID

	accountLabel := sanitizeDiscoveryToken(cfg.AccountLabel, 32)
	if accountLabel == "" {
		accountLabel = "default"
	}

	var (
		rows      []service.IngestionRow
		truncated bool
		warnings  []string
	)
	switch cfg.Provider {
	case CloudProviderAWS:
		rows, truncated, warnings, err = discoverAWSRows(ctx, cloudClient, policy, creds, cfg.Region, accountLabel, envID, cfg.Services, cfg.endpointOverrides, nowFn)
	case CloudProviderAliyun:
		rows, truncated, warnings, err = discoverAliyunRows(ctx, cloudClient, policy, creds, cfg.Region, accountLabel, envID, cfg.Services, cfg.endpointOverrides, nowFn)
	case CloudProviderTencent:
		rows, truncated, warnings, err = discoverTencentRows(ctx, cloudClient, policy, creds, cfg.Region, accountLabel, envID, cfg.Services, cfg.endpointOverrides, nowFn)
	default:
		return summary, fmt.Errorf("unsupported cloud provider %q", cfg.Provider)
	}
	if err != nil {
		return summary, err
	}

	rows, capTrunc := finalizeCloudRows(rows, cfg.MaxItems)
	truncated = truncated || capTrunc
	summary.Rows = rows
	summary.Discovered = len(rows)
	summary.Truncated = truncated
	summary.PartialWarnings = warnings
	if cfg.ServicesSubset || truncated || len(warnings) > 0 {
		summary.ScanResult = model.CollectorScanResultIncomplete
	}

	scanID := strings.TrimSpace(cfg.ScanID)
	if scanID == "" {
		scanID = mintCollectorScanID("cloud", cfg.Provider+"-"+cfg.Region+"-"+accountLabel, nowFn())
	}
	summary.ScanID = scanID

	if err := submitDiscoveryIngestion(
		ctx, chClient, serverURL, cfg.Token, rows, scanID, summary.ScanResult,
		cfg.DryRun, cfg.AutoConfirm, &summary,
	); err != nil {
		return summary, err
	}

	printDiscoverySummary(out, summary)
	return summary, nil
}

func executeReadOnlyCloudHTTP(ctx context.Context, client *http.Client, policy cloudSSRFPolicy, provider, svc, action string, req *http.Request) ([]byte, int, error) {
	if !IsAllowedCloudAction(provider, svc, action) {
		return nil, 0, fmt.Errorf("%w: %s/%s/%s", ErrCloudActionForbidden, provider, svc, action)
	}
	if err := policy.ValidateURL(req.URL.String()); err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", discoveryCollectorUserAgent)

	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, 0, fmt.Errorf("%s %s %s request failed: %w", provider, svc, action, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, cloudMaxResponseBodyBytes+1))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read %s %s response: %w", provider, svc, err)
	}
	if len(body) > cloudMaxResponseBodyBytes {
		return nil, resp.StatusCode, fmt.Errorf("%s %s %s response exceeded 10 MiB limit", provider, svc, action)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("%s %s %s returned HTTP %d", provider, svc, action, resp.StatusCode)
	}
	return body, resp.StatusCode, nil
}

func cloudServiceEnabled(services []string, target string) bool {
	return slices.Contains(services, target)
}
