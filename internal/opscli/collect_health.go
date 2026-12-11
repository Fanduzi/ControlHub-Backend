package opscli

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	DefaultCollectorServerURL   = "http://127.0.0.1:8080"
	DefaultCollectorTokenEnv    = "CONTROLHUB_COLLECTOR_TOKEN"
	DefaultCollectorTimeout     = 3 * time.Second
	DefaultCollectorConcurrency = 8
	MinCollectorConcurrency     = 1
	MaxCollectorConcurrency     = 32

	defaultCollectorObserver = "controlhub-health-collector"
	collectorPageSize        = 200
	collectorMaxPages        = 500
	maxCollectorResponseBody = 2 << 20 // 2 MiB
)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CollectHealthUsageError indicates invalid CLI arguments or flag values
// (maps to process exit code 2).
type CollectHealthUsageError struct {
	Err error
}

func (e *CollectHealthUsageError) Error() string {
	return e.Err.Error()
}

func (e *CollectHealthUsageError) Unwrap() error {
	return e.Err
}

// CollectHealthConfig controls one execution of `controlhub collect health`.
// Bearer credentials are loaded strictly from the environment variable named
// by TokenEnv and are never accepted as a CLI flag.
type CollectHealthConfig struct {
	ServerURL   string
	TokenEnv    string
	Token       string
	Environment string
	Timeout     time.Duration
	Concurrency int
	DryRun      bool
	AllowCIDRs  []netip.Prefix

	// HTTPClient talks ONLY to the ControlHub API (carries the bearer token).
	// Target health probes NEVER reuse HTTPClient ([W2-P0-9]).
	HTTPClient *http.Client
	DialTCP    func(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error)
	LookupHost func(ctx context.Context, host string) ([]string, error)
	TLSRootCAs *x509.CertPool
	Now        func() time.Time

	allowLoopbackForTests bool
}

// CollectHealthTargetResult captures the probe and report outcome for one
// discovered CI target.
type CollectHealthTargetResult struct {
	ResourceID   uint64
	ResourceType model.ResourceType
	Name         string
	Protocol     model.ProbeProtocol
	Host         string
	Port         int
	Status       model.HealthStatus
	ObservedAt   time.Time
	Elapsed      time.Duration
	Summary      string
	Skipped      bool
	SkipReason   string
	Reported     bool
	ReportErr    string
	ProfileErr   string
}

// CollectHealthSummary aggregates one collector run across all discovered
// active database_instance resources.
type CollectHealthSummary struct {
	Discovered        int
	Probed            int
	Reported          int
	Healthy           int
	Warning           int
	Critical          int
	SkippedIncomplete int
	Errors            int
	DryRun            bool
	Results           []CollectHealthTargetResult
}

// ParseCollectHealthFlags parses and validates flags for `controlhub collect health`.
// Usage/flag errors are returned wrapped in *CollectHealthUsageError; missing
// token env values return a regular error so callers can distinguish exit 2 vs 1.
func ParseCollectHealthFlags(args []string, getenv func(string) string, stderr io.Writer) (CollectHealthConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	defaultURL := strings.TrimSpace(getenv("CONTROLHUB_SERVER_URL"))
	if defaultURL == "" {
		defaultURL = DefaultCollectorServerURL
	}

	fs := flag.NewFlagSet("collect health", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	serverURL := fs.String("server-url", defaultURL, "ControlHub API base URL (default from CONTROLHUB_SERVER_URL or http://127.0.0.1:8080)")
	tokenEnv := fs.String("token-env", DefaultCollectorTokenEnv, "Environment variable name holding the Machine Credential bearer token")
	environment := fs.String("environment", "", "Optional environment ID, slug, or name filter")
	timeout := fs.Duration("timeout", DefaultCollectorTimeout, "Per-target read-only probe timeout")
	concurrency := fs.Int("concurrency", DefaultCollectorConcurrency, "Concurrent probe workers (1..32)")
	dryRun := fs.Bool("dry-run", false, "Probe targets and print results without POSTing health observations")
	allowCIDRsRaw := fs.String("allow-cidrs", "", "Optional comma-separated CIDR allowlist for probe targets (never overrides metadata/loopback denylist)")

	if err := fs.Parse(args); err != nil {
		return CollectHealthConfig{}, &CollectHealthUsageError{Err: err}
	}
	if fs.NArg() > 0 {
		return CollectHealthConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("unexpected arguments for collect health: %s", strings.Join(fs.Args(), " ")),
		}
	}

	normalizedURL, err := normalizeCollectorServerURL(*serverURL)
	if err != nil {
		return CollectHealthConfig{}, &CollectHealthUsageError{Err: err}
	}
	envName := strings.TrimSpace(*tokenEnv)
	if !envVarNamePattern.MatchString(envName) {
		return CollectHealthConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--token-env must be a valid environment variable name (got %q)", envName),
		}
	}
	if *timeout <= 0 {
		return CollectHealthConfig{}, &CollectHealthUsageError{
			Err: errors.New("--timeout must be positive"),
		}
	}
	if *concurrency < MinCollectorConcurrency || *concurrency > MaxCollectorConcurrency {
		return CollectHealthConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--concurrency must be between %d and %d", MinCollectorConcurrency, MaxCollectorConcurrency),
		}
	}
	allowCIDRs, err := ParseAllowCIDRs(*allowCIDRsRaw)
	if err != nil {
		return CollectHealthConfig{}, &CollectHealthUsageError{Err: err}
	}

	token := strings.TrimSpace(getenv(envName))
	if token == "" {
		return CollectHealthConfig{}, fmt.Errorf("collector bearer token env var %s is not set (configure a Machine Credential with inventory:read and health:write scopes)", envName)
	}

	return CollectHealthConfig{
		ServerURL:   normalizedURL,
		TokenEnv:    envName,
		Token:       token,
		Environment: strings.TrimSpace(*environment),
		Timeout:     *timeout,
		Concurrency: *concurrency,
		DryRun:      *dryRun,
		AllowCIDRs:  allowCIDRs,
	}, nil
}

// RunCollectHealth discovers active database_instance resources, resolves each
// target's host/port profile, performs bounded concurrent read-only TCP dial
// probes (never opening SQL sessions or touching DB credentials), reports
// observations unless DryRun is set, and writes a concise summary to out.
func RunCollectHealth(ctx context.Context, cfg CollectHealthConfig, out io.Writer) (CollectHealthSummary, error) {
	summary := CollectHealthSummary{DryRun: cfg.DryRun}

	serverURL, err := normalizeCollectorServerURL(cfg.ServerURL)
	if err != nil {
		return summary, err
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		envName := cfg.TokenEnv
		if envName == "" {
			envName = DefaultCollectorTokenEnv
		}
		return summary, fmt.Errorf("collector bearer token env var %s is not set", envName)
	}
	if cfg.Timeout <= 0 {
		return summary, errors.New("probe timeout must be positive")
	}
	concurrency := cfg.Concurrency
	if concurrency == 0 {
		concurrency = DefaultCollectorConcurrency
	}
	if concurrency < MinCollectorConcurrency || concurrency > MaxCollectorConcurrency {
		return summary, fmt.Errorf("concurrency must be between %d and %d", MinCollectorConcurrency, MaxCollectorConcurrency)
	}

	client := cfg.HTTPClient
	if client == nil {
		httpTimeout := 10 * time.Second
		if cfg.Timeout*2 > httpTimeout {
			httpTimeout = cfg.Timeout * 2
		}
		client = &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	policy := ProbeSSRFPolicy{
		AllowCIDRs:            cfg.AllowCIDRs,
		allowLoopbackForTests: cfg.allowLoopbackForTests,
	}
	exec := &probeExecutor{
		policy:     policy,
		timeout:    cfg.Timeout,
		nowFn:      nowFn,
		dialTCP:    cfg.DialTCP,
		lookupHost: cfg.LookupHost,
		rootCAs:    cfg.TLSRootCAs,
		limiter:    newHostProbeLimiter(),
	}

	var envFilterID *uint64
	if envFilter := strings.TrimSpace(cfg.Environment); envFilter != "" {
		resolvedID, err := resolveCollectorEnvironmentID(ctx, client, serverURL, token, envFilter)
		if err != nil {
			return summary, err
		}
		envFilterID = &resolvedID
	}

	probeConfigs, err := discoverProbeConfigs(ctx, client, serverURL, token, envFilterID)
	if err != nil {
		return summary, err
	}

	targets, err := discoverProbeTargets(ctx, client, serverURL, token, envFilterID, probeConfigs)
	if err != nil {
		return summary, err
	}
	summary.Discovered = len(targets)

	results := make([]CollectHealthTargetResult, len(targets))
	if len(targets) > 0 {
		workers := concurrency
		if workers > len(targets) {
			workers = len(targets)
		}
		jobs := make(chan int)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					res := targets[idx]
					var pcfg *model.ResourceProbeConfig
					if found, ok := probeConfigs[res.ID]; ok {
						copied := found
						pcfg = &copied
					}
					results[idx] = probeAndReportTarget(ctx, client, exec, nowFn, serverURL, token, cfg.DryRun, res, pcfg)
				}
			}()
		}
		for i := range targets {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].ResourceID < results[j].ResourceID
	})
	summary.Results = results

	for _, r := range results {
		if r.ProfileErr != "" {
			summary.Errors++
			continue
		}
		if r.Skipped {
			summary.SkippedIncomplete++
			continue
		}
		summary.Probed++
		switch r.Status {
		case model.HealthStatusHealthy:
			summary.Healthy++
		case model.HealthStatusWarning:
			summary.Warning++
		case model.HealthStatusCritical:
			summary.Critical++
		}
		if !cfg.DryRun {
			if r.Reported {
				summary.Reported++
			} else {
				summary.Errors++
			}
		}
	}

	if out != nil {
		writeCollectHealthReport(out, summary)
	}

	if summary.Discovered > 0 && summary.Probed == 0 && summary.SkippedIncomplete == 0 && summary.Errors > 0 {
		return summary, fmt.Errorf("failed to resolve profiles for all %d discovered resources", summary.Discovered)
	}
	if !cfg.DryRun && summary.Probed > 0 && summary.Reported == 0 {
		return summary, fmt.Errorf("failed to report health observations for all %d probed resources", summary.Probed)
	}
	return summary, nil
}

func normalizeCollectorServerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("--server-url must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("--server-url must be a valid http:// or https:// URL")
	}
	if u.User != nil {
		return "", errors.New("--server-url must not include embedded credentials")
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

func resolveCollectorEnvironmentID(ctx context.Context, client *http.Client, serverURL, token, filter string) (uint64, error) {
	req, err := newCollectorRequest(ctx, http.MethodGet, serverURL+"/environments", token, nil)
	if err != nil {
		return 0, fmt.Errorf("build environments request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, errors.New("discover environments failed: request error")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("discover environments failed: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Items []model.Environment `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCollectorResponseBody)).Decode(&payload); err != nil {
		return 0, fmt.Errorf("decode environments response: %w", err)
	}
	for _, env := range payload.Items {
		if strconv.FormatUint(env.ID, 10) == filter ||
			strings.EqualFold(env.Slug, filter) ||
			strings.EqualFold(env.Name, filter) {
			return env.ID, nil
		}
	}
	return 0, fmt.Errorf("environment %q not found", filter)
}

func discoverProbeConfigs(ctx context.Context, client *http.Client, serverURL, token string, envFilterID *uint64) (map[uint64]model.ResourceProbeConfig, error) {
	q := url.Values{}
	if envFilterID != nil {
		q.Set("environmentId", strconv.FormatUint(*envFilterID, 10))
	}
	endpoint := serverURL + "/resource-probe-configs"
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	req, err := newCollectorRequest(ctx, http.MethodGet, endpoint, token, nil)
	if err != nil {
		return nil, fmt.Errorf("build probe configs request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("discover probe configs failed: request error")
	}
	defer resp.Body.Close()

	// Backward compatibility with servers that do not expose /resource-probe-configs yet.
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return map[uint64]model.ResourceProbeConfig{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("discover probe configs failed: HTTP %d", resp.StatusCode)
	}
	var payload model.ResourceProbeConfigListResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCollectorResponseBody)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode probe configs response: %w", err)
	}
	byResource := make(map[uint64]model.ResourceProbeConfig, len(payload.Items))
	for _, item := range payload.Items {
		if item.ResourceID == 0 {
			continue
		}
		if envFilterID != nil && item.EnvironmentID != 0 && item.EnvironmentID != *envFilterID {
			continue
		}
		byResource[item.ResourceID] = item
	}
	return byResource, nil
}

func discoverProbeTargets(
	ctx context.Context,
	client *http.Client,
	serverURL, token string,
	envFilterID *uint64,
	probeConfigs map[uint64]model.ResourceProbeConfig,
) ([]model.Resource, error) {
	var discovered []model.Resource
	seen := make(map[uint64]struct{})

	for page := 1; page <= collectorMaxPages; page++ {
		q := url.Values{}
		q.Add("resourceType", string(model.ResourceTypeDatabaseInstance))
		q.Add("resourceType", string(model.ResourceTypeDatabaseProxy))
		q.Add("resourceType", string(model.ResourceTypeDomainName))
		q.Set("page", strconv.Itoa(page))
		q.Set("pageSize", strconv.Itoa(collectorPageSize))
		if envFilterID != nil {
			q.Set("environmentId", strconv.FormatUint(*envFilterID, 10))
		}
		endpoint := serverURL + "/resources?" + q.Encode()
		req, err := newCollectorRequest(ctx, http.MethodGet, endpoint, token, nil)
		if err != nil {
			return nil, fmt.Errorf("build resource discovery request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New("discover resources failed: request error")
		}
		var body struct {
			Items    []model.Resource `json:"items"`
			PageInfo *model.PageInfo  `json:"pageInfo"`
		}
		statusCode := resp.StatusCode
		var decodeErr error
		if statusCode == http.StatusOK {
			decodeErr = json.NewDecoder(io.LimitReader(resp.Body, maxCollectorResponseBody)).Decode(&body)
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		}
		resp.Body.Close()

		if statusCode != http.StatusOK {
			return nil, fmt.Errorf("discover resources failed: HTTP %d", statusCode)
		}
		if decodeErr != nil {
			return nil, fmt.Errorf("decode resources response: %w", decodeErr)
		}

		for _, item := range body.Items {
			if item.ID == 0 || item.IsArchived() {
				continue
			}
			if envFilterID != nil && item.EnvironmentID != *envFilterID {
				continue
			}
			if _, dup := seen[item.ID]; dup {
				continue
			}
			seen[item.ID] = struct{}{}
			discovered = append(discovered, item)
		}

		if body.PageInfo == nil || !body.PageInfo.HasNextPage || len(body.Items) == 0 {
			break
		}
	}

	// Merge probe-configured non-default resources (e.g., host, virtual_ip, service).
	extraIDs := make([]uint64, 0, len(probeConfigs))
	for resID, pcfg := range probeConfigs {
		if !pcfg.Enabled {
			continue
		}
		if _, exists := seen[resID]; exists {
			continue
		}
		extraIDs = append(extraIDs, resID)
	}
	sort.Slice(extraIDs, func(i, j int) bool { return extraIDs[i] < extraIDs[j] })
	for _, resID := range extraIDs {
		pcfg := probeConfigs[resID]
		seen[resID] = struct{}{}
		discovered = append(discovered, model.Resource{
			ID:            pcfg.ResourceID,
			ResourceType:  pcfg.ResourceType,
			Name:          pcfg.ResourceName,
			EnvironmentID: pcfg.EnvironmentID,
		})
	}
	return discovered, nil
}

func probeAndReportTarget(
	ctx context.Context,
	client *http.Client,
	exec *probeExecutor,
	nowFn func() time.Time,
	serverURL, token string,
	dryRun bool,
	res model.Resource,
	probeCfg *model.ResourceProbeConfig,
) CollectHealthTargetResult {
	out := CollectHealthTargetResult{
		ResourceID:   res.ID,
		ResourceType: res.ResourceType,
		Name:         res.Name,
	}

	if probeCfg != nil && !probeCfg.Enabled {
		out.Skipped = true
		out.SkipReason = "probe_disabled"
		return out
	}

	profile, err := fetchResourceProfile(ctx, client, serverURL, token, res.ID)
	if err != nil {
		out.ProfileErr = err.Error()
		return out
	}
	if out.ResourceType == "" {
		out.ResourceType = profile.ResourceType
		res.ResourceType = profile.ResourceType
	}

	target, skipReason, ok := resolveProbeTarget(res, profile.Profile, probeCfg)
	if !ok {
		out.Skipped = true
		out.SkipReason = skipReason
		return out
	}
	out.Protocol = target.Protocol
	out.Host = target.Host
	out.Port = target.Port

	status, elapsed, summary := exec.execute(ctx, target)
	out.Elapsed = elapsed
	out.ObservedAt = nowFn().UTC()
	out.Status = status
	out.Summary = summary

	if dryRun {
		return out
	}

	obs := model.HealthObservation{
		Status:     out.Status,
		ObservedAt: out.ObservedAt,
		Observer:   defaultCollectorObserver,
	}
	if err := postHealthObservation(ctx, client, serverURL, token, res.ID, obs); err != nil {
		out.ReportErr = err.Error()
		return out
	}
	out.Reported = true
	return out
}

func fetchResourceProfile(ctx context.Context, client *http.Client, serverURL, token string, resourceID uint64) (*model.ResourceProfileResponse, error) {
	endpoint := fmt.Sprintf("%s/resources/%d/profile", serverURL, resourceID)
	req, err := newCollectorRequest(ctx, http.MethodGet, endpoint, token, nil)
	if err != nil {
		return nil, errors.New("profile request invalid")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("profile fetch failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("profile fetch returned HTTP %d", resp.StatusCode)
	}
	var payload model.ResourceProfileResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCollectorResponseBody)).Decode(&payload); err != nil {
		return nil, errors.New("profile response invalid JSON")
	}
	return &payload, nil
}

func postHealthObservation(ctx context.Context, client *http.Client, serverURL, token string, resourceID uint64, obs model.HealthObservation) error {
	raw, err := json.Marshal(obs)
	if err != nil {
		return errors.New("marshal health observation failed")
	}
	endpoint := fmt.Sprintf("%s/resources/%d/health-observations", serverURL, resourceID)
	req, err := newCollectorRequest(ctx, http.MethodPost, endpoint, token, bytes.NewReader(raw))
	if err != nil {
		return errors.New("observation request invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("observation POST failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("observation POST returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func newCollectorRequest(ctx context.Context, method, endpoint, token string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func writeCollectHealthReport(out io.Writer, summary CollectHealthSummary) {
	prefix := ""
	if summary.DryRun {
		prefix = "[dry-run] "
	}
	for _, r := range summary.Results {
		if r.ProfileErr != "" {
			fmt.Fprintf(out, "%sresource=%d name=%s error=%q\n", prefix, r.ResourceID, r.Name, r.ProfileErr)
			continue
		}
		if r.Skipped {
			fmt.Fprintf(out, "%sresource=%d name=%s skipped=%s\n", prefix, r.ResourceID, r.Name, r.SkipReason)
			continue
		}
		target := r.Host
		if r.Port > 0 {
			target = net.JoinHostPort(r.Host, strconv.Itoa(r.Port))
		}
		if summary.DryRun {
			fmt.Fprintf(out, "%sresource=%d name=%s protocol=%s target=%s status=%s summary=%q\n",
				prefix, r.ResourceID, r.Name, r.Protocol, target, r.Status, r.Summary)
			continue
		}
		if r.ReportErr != "" {
			fmt.Fprintf(out, "resource=%d name=%s protocol=%s target=%s status=%s reported=false error=%q summary=%q\n",
				r.ResourceID, r.Name, r.Protocol, target, r.Status, r.ReportErr, r.Summary)
			continue
		}
		fmt.Fprintf(out, "resource=%d name=%s protocol=%s target=%s status=%s reported=true summary=%q\n",
			r.ResourceID, r.Name, r.Protocol, target, r.Status, r.Summary)
	}
	fmt.Fprintf(out, "collect health summary: probed=%d reported=%d healthy=%d warning=%d critical=%d skipped=%d errors=%d\n",
		summary.Probed, summary.Reported, summary.Healthy, summary.Warning, summary.Critical, summary.SkippedIncomplete, summary.Errors)
}
