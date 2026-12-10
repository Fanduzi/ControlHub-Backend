package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

	HTTPClient *http.Client
	DialTCP    func(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error)
	Now        func() time.Time
}

// CollectHealthTargetResult captures the probe and report outcome for one
// discovered database_instance CI.
type CollectHealthTargetResult struct {
	ResourceID uint64
	Name       string
	Host       string
	Port       int
	Status     model.HealthStatus
	ObservedAt time.Time
	Elapsed    time.Duration
	Summary    string
	Skipped    bool
	SkipReason string
	Reported   bool
	ReportErr  string
	ProfileErr string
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
	timeout := fs.Duration("timeout", DefaultCollectorTimeout, "Per-target read-only TCP dial timeout")
	concurrency := fs.Int("concurrency", DefaultCollectorConcurrency, "Concurrent TCP probe workers (1..32)")
	dryRun := fs.Bool("dry-run", false, "Probe targets and print results without POSTing health observations")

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
	dialFn := cfg.DialTCP
	if dialFn == nil {
		dialFn = defaultTCPDialProbe
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	var envFilterID *uint64
	if envFilter := strings.TrimSpace(cfg.Environment); envFilter != "" {
		resolvedID, err := resolveCollectorEnvironmentID(ctx, client, serverURL, token, envFilter)
		if err != nil {
			return summary, err
		}
		envFilterID = &resolvedID
	}

	targets, err := discoverDatabaseInstances(ctx, client, serverURL, token, envFilterID)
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
					results[idx] = probeAndReportTarget(ctx, client, dialFn, nowFn, serverURL, token, cfg.Timeout, cfg.DryRun, targets[idx])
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
		return summary, fmt.Errorf("failed to resolve profiles for all %d discovered database instances", summary.Discovered)
	}
	if !cfg.DryRun && summary.Probed > 0 && summary.Reported == 0 {
		return summary, fmt.Errorf("failed to report health observations for all %d probed database instances", summary.Probed)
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

func discoverDatabaseInstances(ctx context.Context, client *http.Client, serverURL, token string, envFilterID *uint64) ([]model.Resource, error) {
	var discovered []model.Resource
	seen := make(map[uint64]struct{})

	for page := 1; page <= collectorMaxPages; page++ {
		q := url.Values{}
		q.Set("resourceType", string(model.ResourceTypeDatabaseInstance))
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
			if item.ResourceType != "" && item.ResourceType != model.ResourceTypeDatabaseInstance {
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
	return discovered, nil
}

func probeAndReportTarget(
	ctx context.Context,
	client *http.Client,
	dialFn func(context.Context, string, time.Duration) (time.Duration, error),
	nowFn func() time.Time,
	serverURL, token string,
	timeout time.Duration,
	dryRun bool,
	res model.Resource,
) CollectHealthTargetResult {
	out := CollectHealthTargetResult{
		ResourceID: res.ID,
		Name:       res.Name,
	}

	profile, err := fetchResourceProfile(ctx, client, serverURL, token, res.ID)
	if err != nil {
		out.ProfileErr = err.Error()
		return out
	}

	host, port, ok := extractProfileEndpoint(profile.Profile)
	if !ok {
		out.Skipped = true
		out.SkipReason = "incomplete_profile"
		return out
	}
	out.Host = host
	out.Port = port

	elapsed, dialErr := dialFn(ctx, net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	out.Elapsed = elapsed
	out.ObservedAt = nowFn().UTC()
	out.Status, out.Summary = classifyTCPProbe(elapsed, dialErr, timeout)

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

func defaultTCPDialProbe(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error) {
	dialer := net.Dialer{Timeout: timeout}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	elapsed := time.Since(start)
	if err != nil {
		return elapsed, err
	}
	_ = conn.Close()
	return elapsed, nil
}

func classifyTCPProbe(elapsed time.Duration, dialErr error, timeout time.Duration) (model.HealthStatus, string) {
	if dialErr != nil {
		return model.HealthStatusCritical, classifyTCPDialError(dialErr)
	}
	ms := elapsed.Milliseconds()
	if elapsed > timeout/2 {
		return model.HealthStatusWarning, fmt.Sprintf("tcp probe slow (%dms)", ms)
	}
	return model.HealthStatusHealthy, fmt.Sprintf("tcp probe ok (%dms)", ms)
}

func classifyTCPDialError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "tcp probe failed: timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "tcp probe failed: canceled"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "tcp probe failed: timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "tcp probe failed: dns error"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "tcp probe failed: connection refused"
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "tcp probe failed: host unreachable"
	}
	return "tcp probe failed: dial error"
}

func extractProfileEndpoint(profile map[string]any) (string, int, bool) {
	if len(profile) == 0 {
		return "", 0, false
	}
	rawHost, ok := profile["host"]
	if !ok {
		return "", 0, false
	}
	hostStr, ok := rawHost.(string)
	if !ok {
		return "", 0, false
	}
	host := strings.TrimSpace(hostStr)
	if host == "" {
		return "", 0, false
	}
	port, ok := parseProfilePort(profile["port"])
	if !ok || port < 1 || port > 65535 {
		return "", 0, false
	}
	return host, port, true
}

func parseProfilePort(raw any) (int, bool) {
	switch v := raw.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case uint64:
		if v > 65535 {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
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
		target := net.JoinHostPort(r.Host, strconv.Itoa(r.Port))
		if summary.DryRun {
			fmt.Fprintf(out, "%sresource=%d name=%s target=%s status=%s summary=%q\n",
				prefix, r.ResourceID, r.Name, target, r.Status, r.Summary)
			continue
		}
		if r.ReportErr != "" {
			fmt.Fprintf(out, "resource=%d name=%s target=%s status=%s reported=false error=%q summary=%q\n",
				r.ResourceID, r.Name, target, r.Status, r.ReportErr, r.Summary)
			continue
		}
		fmt.Fprintf(out, "resource=%d name=%s target=%s status=%s reported=true summary=%q\n",
			r.ResourceID, r.Name, target, r.Status, r.Summary)
	}
	fmt.Fprintf(out, "collect health summary: probed=%d reported=%d healthy=%d warning=%d critical=%d skipped=%d errors=%d\n",
		summary.Probed, summary.Reported, summary.Healthy, summary.Warning, summary.Critical, summary.SkippedIncomplete, summary.Errors)
}
