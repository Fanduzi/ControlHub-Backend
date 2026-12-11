package opscli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	k8sCollectorSource       = "controlhub-k8s-collector"
	k8sPageLimit             = 200
	k8sMaxPagesPerKind       = 20
	k8sMaxResponseBodyBytes  = 8 << 20 // 8 MiB per page
	defaultCollectK8sTimeout = 15 * time.Second
)

// CollectK8sConfig controls one execution of `controlhub collect k8s`.
// ControlHub credentials come strictly from TokenEnv (never CLI flags), and
// Kubernetes API credentials stay isolated in a separate HTTPS client ([W2-P0-3]).
type CollectK8sConfig struct {
	ServerURL      string
	TokenEnv       string
	Token          string
	Environment    string
	ClusterName    string
	Namespaces     []string
	KubeconfigPath string
	KubeContext    string
	MaxItems       int
	ScanID         string
	Timeout        time.Duration
	DryRun         bool
	AutoConfirm    bool
	AllowCIDRs     []netip.Prefix

	// Separate HTTP clients prevent any bearer token leakage between K8s and ControlHub.
	ControlHubClient *http.Client
	Now              func() time.Time

	// Test-only hooks (never exposed via CLI flags).
	allowLoopbackForTests bool
	inClusterTokenPath    string
	inClusterCAPath       string
	getenv                func(string) string
}

// ParseCollectK8sFlags parses and validates CLI flags for `controlhub collect k8s`.
func ParseCollectK8sFlags(args []string, getenv func(string) string, stderr io.Writer) (CollectK8sConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	defaultURL := strings.TrimSpace(getenv("CONTROLHUB_SERVER_URL"))
	if defaultURL == "" {
		defaultURL = DefaultCollectorServerURL
	}

	fs := flag.NewFlagSet("collect k8s", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	serverURL := fs.String("server-url", defaultURL, "ControlHub API base URL")
	tokenEnv := fs.String("token-env", DefaultCollectorTokenEnv, "Env var holding ControlHub chmp_ inventory:ingest bearer token")
	environment := fs.String("environment", "", "Target ControlHub environment ID, slug, or name")
	clusterName := fs.String("cluster-name", "", "Logical Kubernetes cluster identifier (defaults to kubeconfig cluster or 'in-cluster')")
	namespacesRaw := fs.String("namespaces", "", "Optional comma-separated Kubernetes namespaces to discover (default: cluster-wide)")
	kubeconfig := fs.String("kubeconfig", "", "Optional path to kubeconfig file (exec plugins strictly refused; defaults to in-cluster ServiceAccount)")
	kubeContext := fs.String("context", "", "Optional kubeconfig context name (defaults to current-context)")
	maxItems := fs.Int("max-items", service.MaxIngestionRows, "Maximum discovered CIs to submit (1..500; truncations automatically mark scan incomplete)")
	scanID := fs.String("scan-id", "", "Optional collector scan idempotency key (<= 255 bytes)")
	timeout := fs.Duration("timeout", defaultCollectK8sTimeout, "Per-request HTTP timeout")
	dryRun := fs.Bool("dry-run", false, "Discover resources and preview without calling /admin/ingestions/confirm")
	autoConfirm := fs.Bool("auto-confirm", false, "Automatically call /admin/ingestions/confirm when preview is confirmable")
	allowCIDRsRaw := fs.String("allow-cidrs", "", "Optional comma-separated CIDR allowlist for Kubernetes API endpoint")

	if err := fs.Parse(args); err != nil {
		return CollectK8sConfig{}, &CollectHealthUsageError{Err: err}
	}
	if fs.NArg() > 0 {
		return CollectK8sConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("unexpected arguments for collect k8s: %s", strings.Join(fs.Args(), " ")),
		}
	}

	normalizedURL, err := normalizeCollectorServerURL(*serverURL)
	if err != nil {
		return CollectK8sConfig{}, &CollectHealthUsageError{Err: err}
	}
	envName := strings.TrimSpace(*tokenEnv)
	if !envVarNamePattern.MatchString(envName) {
		return CollectK8sConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--token-env must be a valid environment variable name (got %q)", envName),
		}
	}
	if *timeout <= 0 {
		return CollectK8sConfig{}, &CollectHealthUsageError{Err: errors.New("--timeout must be positive")}
	}
	if *maxItems < 1 || *maxItems > service.MaxIngestionRows {
		return CollectK8sConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--max-items must be between 1 and %d", service.MaxIngestionRows),
		}
	}
	namespaces, err := parseK8sNamespacesFlag(*namespacesRaw)
	if err != nil {
		return CollectK8sConfig{}, &CollectHealthUsageError{Err: err}
	}
	allowCIDRs, err := ParseAllowCIDRs(*allowCIDRsRaw)
	if err != nil {
		return CollectK8sConfig{}, &CollectHealthUsageError{Err: err}
	}
	cleanScanID := strings.TrimSpace(*scanID)
	if len(cleanScanID) > service.MaxCollectorScanIDBytes {
		return CollectK8sConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--scan-id must not exceed %d bytes", service.MaxCollectorScanIDBytes),
		}
	}

	token := strings.TrimSpace(getenv(envName))
	if !*dryRun && token == "" {
		return CollectK8sConfig{}, fmt.Errorf("collector bearer token env var %s is not set (configure a Machine Credential with inventory:ingest scope)", envName)
	}
	if !*dryRun && strings.TrimSpace(*environment) == "" {
		return CollectK8sConfig{}, &CollectHealthUsageError{Err: errors.New("--environment is required")}
	}

	return CollectK8sConfig{
		ServerURL:      normalizedURL,
		TokenEnv:       envName,
		Token:          token,
		Environment:    strings.TrimSpace(*environment),
		ClusterName:    strings.TrimSpace(*clusterName),
		Namespaces:     namespaces,
		KubeconfigPath: strings.TrimSpace(*kubeconfig),
		KubeContext:    strings.TrimSpace(*kubeContext),
		MaxItems:       *maxItems,
		ScanID:         cleanScanID,
		Timeout:        *timeout,
		DryRun:         *dryRun,
		AutoConfirm:    *autoConfirm,
		AllowCIDRs:     allowCIDRs,
		getenv:         getenv,
	}, nil
}

func parseK8sNamespacesFlag(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		ns := strings.TrimSpace(p)
		if ns == "" || !model.K8sDNSLabelRegexp.MatchString(ns) {
			return nil, fmt.Errorf("--namespaces contains invalid DNS-1123 namespace %q", p)
		}
		if _, dup := seen[ns]; dup {
			continue
		}
		seen[ns] = struct{}{}
		out = append(out, ns)
	}
	sort.Strings(out)
	return out, nil
}

// RunCollectK8s executes pure-Go read-only discovery against Kubernetes non-secret
// APIs (nodes, deployments, statefulsets, services, ingresses) and submits
// schema-exact rows to ControlHub's multipart ingestion preview/confirm endpoints.
func RunCollectK8s(ctx context.Context, cfg CollectK8sConfig, out io.Writer) (DiscoverySubmitSummary, error) {
	summary := DiscoverySubmitSummary{
		Source:     "k8s",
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
		cfg.Timeout = defaultCollectK8sTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	getenv := cfg.getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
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

	// Build isolated Kubernetes API client (NEVER shares token or transport with ControlHub).
	apiCfg, err := loadK8sAPIConfig(cfg, getenv)
	if err != nil {
		return summary, err
	}
	policy := ProbeSSRFPolicy{
		AllowCIDRs:            cfg.AllowCIDRs,
		allowLoopbackForTests: cfg.allowLoopbackForTests,
	}
	k8sClient, k8sBaseURL, err := buildSafeK8sHTTPClient(apiCfg, policy, cfg.Timeout)
	if err != nil {
		return summary, err
	}

	clusterName := sanitizeDiscoveryToken(cfg.ClusterName, 48)
	if clusterName == "" {
		clusterName = sanitizeDiscoveryToken(apiCfg.ClusterName, 48)
	}
	if clusterName == "" {
		clusterName = "default"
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

	k8s := &k8sReadOnlyClient{
		client:      k8sClient,
		baseURL:     k8sBaseURL,
		bearerToken: apiCfg.BearerToken,
	}

	rows, truncated, warnings, err := discoverK8sRows(ctx, k8s, clusterName, envID, cfg.Namespaces, cfg.MaxItems)
	if err != nil {
		return summary, err
	}
	summary.Rows = rows
	summary.Discovered = len(rows)
	summary.Truncated = truncated
	summary.PartialWarnings = warnings
	if truncated || len(warnings) > 0 {
		summary.ScanResult = model.CollectorScanResultIncomplete
	}

	scanID := strings.TrimSpace(cfg.ScanID)
	if scanID == "" {
		scanID = mintCollectorScanID("k8s", clusterName, nowFn())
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

type k8sReadOnlyClient struct {
	client      *http.Client
	baseURL     string
	bearerToken string
}

func (c *k8sReadOnlyClient) getJSON(ctx context.Context, apiPath, continueToken string, dst any) (int, error) {
	if !isAllowedK8sDiscoveryPath(apiPath) {
		return 0, fmt.Errorf("blocked disallowed Kubernetes API path %q", apiPath)
	}
	q := url.Values{}
	q.Set("limit", strconv.Itoa(k8sPageLimit))
	if continueToken != "" {
		q.Set("continue", continueToken)
	}
	fullURL := c.baseURL + apiPath + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return 0, errors.New("invalid Kubernetes request URL")
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", discoveryCollectorUserAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("kubernetes API GET %s failed: %w", apiPath, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, k8sMaxResponseBodyBytes+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read kubernetes API %s response: %w", apiPath, err)
	}
	if len(body) > k8sMaxResponseBodyBytes {
		return resp.StatusCode, fmt.Errorf("kubernetes API %s response exceeded %d bytes", apiPath, k8sMaxResponseBodyBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("kubernetes API GET %s returned HTTP %d", apiPath, resp.StatusCode)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return resp.StatusCode, fmt.Errorf("decode kubernetes API %s JSON: %w", apiPath, err)
	}
	return resp.StatusCode, nil
}

// isAllowedK8sDiscoveryPath strictly allowlists ONLY the 5 non-secret read-only
// K8s resource endpoints. Secrets, ConfigMaps, Pods, Events, and ServiceAccounts
// can never be requested even via malformed flags or responses ([W2-P0-3]).
func isAllowedK8sDiscoveryPath(p string) bool {
	switch p {
	case "/api/v1/nodes",
		"/apis/apps/v1/deployments",
		"/apis/apps/v1/statefulsets",
		"/api/v1/services",
		"/apis/networking.k8s.io/v1/ingresses":
		return true
	}
	for _, spec := range []struct{ prefix, suffix string }{
		{"/apis/apps/v1/namespaces/", "/deployments"},
		{"/apis/apps/v1/namespaces/", "/statefulsets"},
		{"/api/v1/namespaces/", "/services"},
		{"/apis/networking.k8s.io/v1/namespaces/", "/ingresses"},
	} {
		if strings.HasPrefix(p, spec.prefix) && strings.HasSuffix(p, spec.suffix) {
			ns := strings.TrimSuffix(strings.TrimPrefix(p, spec.prefix), spec.suffix)
			if model.K8sDNSLabelRegexp.MatchString(ns) {
				return true
			}
		}
	}
	return false
}

func listK8sPages(
	ctx context.Context,
	_ *k8sReadOnlyClient,
	apiPath string,
	tolerateMissingOrForbidden bool,
	fetchPage func(continueToken string) (nextContinue string, statusCode int, err error),
) (truncated bool, warning string, err error) {
	cont := ""
	for page := 0; page < k8sMaxPagesPerKind; page++ {
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		next, status, err := fetchPage(cont)
		if err != nil {
			if tolerateMissingOrForbidden && (status == http.StatusForbidden || status == http.StatusNotFound) {
				return false, fmt.Sprintf("%s skipped (HTTP %d)", apiPath, status), nil
			}
			return false, "", err
		}
		if strings.TrimSpace(next) == "" {
			return false, "", nil
		}
		cont = next
	}
	return true, fmt.Sprintf("%s reached %d-page cap", apiPath, k8sMaxPagesPerKind), nil
}
