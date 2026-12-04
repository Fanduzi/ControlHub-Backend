package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	latencySource = "Prometheus"
	latencyRadius = 15 * time.Minute
	latencyStep   = 15 * time.Second
)

// InvestigationMetrics reads bounded latency and optional error-rate rollups
// from an operator-configured Prometheus. The query identity and time window
// come from the stored deployment receipt.
type InvestigationMetrics struct {
	endpoint    url.URL
	token       string
	metric      string
	errorMetric string
	client      *http.Client
	inFlight    chan struct{}
}

func NewInvestigationMetrics(endpoint url.URL, token, metric string) *InvestigationMetrics {
	// The configured endpoint is the only destination allowed for this token.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &InvestigationMetrics{
		endpoint: *endpoint.JoinPath("api/v1/query_range"), token: token, metric: metric,
		client: &http.Client{Transport: transport, Timeout: 3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		inFlight: make(chan struct{}, 2),
	}
}

// WithErrorMetric enables the bounded 5xx error-rate rollup alongside p95
// latency using the same configured Prometheus origin and credentials.
func (m *InvestigationMetrics) WithErrorMetric(metric string) *InvestigationMetrics {
	if m != nil {
		m.errorMetric = metric
	}
	return m
}

func (m *InvestigationMetrics) readAll(ctx context.Context, receipt model.DeploymentReceipt, now time.Time) (model.InvestigationLatency, model.InvestigationErrorRate) {
	anchor := receipt.DeployedAt.Truncate(time.Second)
	start := anchor.Add(-latencyRadius)
	end := anchor.Add(latencyRadius)
	stepSec := int(latencyStep / time.Second)
	latency := model.InvestigationLatency{
		State: "disabled", Source: latencySource,
		Start: start, End: end, StepSeconds: stepSec, Points: []model.InvestigationLatencyPoint{},
	}
	errorRate := model.InvestigationErrorRate{
		State: "disabled", Source: latencySource,
		Start: start, End: end, StepSeconds: stepSec, Points: []model.InvestigationErrorRatePoint{},
	}
	if m == nil {
		return latency, errorRate
	}
	latency.Metric = m.metric
	latency.State = "source_unavailable"
	if m.errorMetric != "" {
		errorRate.Metric = m.errorMetric
		errorRate.State = "source_unavailable"
	}
	select {
	case m.inFlight <- struct{}{}:
		defer func() { <-m.inFlight }()
	default:
		return latency, errorRate
	}
	latency = m.readLatencyLocked(ctx, receipt, now, start, end, stepSec)
	if m.errorMetric != "" {
		errorRate = m.readErrorRateLocked(ctx, receipt, now, start, end, stepSec)
	}
	return latency, errorRate
}

func (m *InvestigationMetrics) read(ctx context.Context, receipt model.DeploymentReceipt, now time.Time) model.InvestigationLatency {
	latency, _ := m.readAll(ctx, receipt, now)
	return latency
}

func (m *InvestigationMetrics) readErrorRate(ctx context.Context, receipt model.DeploymentReceipt, now time.Time) model.InvestigationErrorRate {
	_, errorRate := m.readAll(ctx, receipt, now)
	return errorRate
}

type prometheusSample struct {
	at    time.Time
	value float64
}

func (m *InvestigationMetrics) queryRangeLocked(ctx context.Context, promql string, start, end, now time.Time, stepSec int) (state string, sampledAt *time.Time, expected int, samples []prometheusSample) {
	queryEnd := min(end.Unix(), now.Unix())
	expected = 1 + int((queryEnd-start.Unix())/int64(stepSec))
	endpoint := m.endpoint
	params := url.Values{
		"query":   {promql},
		"start":   {strconv.FormatInt(start.Unix(), 10)},
		"end":     {strconv.FormatInt(queryEnd, 10)},
		"step":    {strconv.Itoa(stepSec)},
		"timeout": {"2s"},
		"limit":   {"2"},
	}
	endpoint.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return "source_unavailable", nil, expected, nil
	}
	if m.token != "" {
		req.Header.Set("Authorization", "Bearer "+m.token)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return "source_unavailable", nil, expected, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "source_unavailable", nil, expected, nil
	}
	const maxBodyBytes = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		return "source_unavailable", nil, expected, nil
	}
	var data struct {
		Status   string
		Warnings []string
		Data     struct {
			ResultType string
			Result     []struct{ Values [][]json.RawMessage }
		}
	}
	if json.Unmarshal(body, &data) != nil || data.Status != "success" || data.Data.ResultType != "matrix" || len(data.Warnings) != 0 || len(data.Data.Result) > 1 {
		return "source_unavailable", nil, expected, nil
	}
	captured := now
	if len(data.Data.Result) == 0 {
		return "no_data", &captured, expected, nil
	}
	values := data.Data.Result[0].Values
	if len(values) > expected {
		return "source_unavailable", nil, expected, nil
	}
	var previous int64
	out := make([]prometheusSample, 0, len(values))
	for _, value := range values {
		var stamp int64
		var raw string
		if len(value) != 2 || json.Unmarshal(value[0], &stamp) != nil || json.Unmarshal(value[1], &raw) != nil ||
			stamp <= previous || stamp < start.Unix() || stamp > queryEnd || (stamp-start.Unix())%int64(stepSec) != 0 {
			return "source_unavailable", nil, expected, nil
		}
		previous = stamp
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			continue
		}
		out = append(out, prometheusSample{at: time.Unix(stamp, 0).UTC(), value: parsed})
	}
	return "no_data", &captured, expected, out
}

func (m *InvestigationMetrics) readLatencyLocked(ctx context.Context, receipt model.DeploymentReceipt, now, start, end time.Time, stepSec int) model.InvestigationLatency {
	result := model.InvestigationLatency{
		State: "source_unavailable", Source: latencySource, Metric: m.metric,
		Start: start, End: end, StepSeconds: stepSec, Points: []model.InvestigationLatencyPoint{},
	}
	promql := fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(%s{controlhub_service_id="%d",controlhub_environment_id="%d"}[1m])))`,
		m.metric, receipt.ServiceID, receipt.EnvironmentID)
	state, sampledAt, expected, samples := m.queryRangeLocked(ctx, promql, start, end, now, stepSec)
	result.State = state
	result.SampledAt = sampledAt
	if state == "source_unavailable" {
		return result
	}
	for _, sample := range samples {
		if sample.value < 0 {
			continue
		}
		result.Points = append(result.Points, model.InvestigationLatencyPoint{At: sample.at, Seconds: sample.value})
	}
	if len(result.Points) > 0 {
		result.State = "available"
		result.HasGaps = len(result.Points) < expected
	}
	return result
}

func (m *InvestigationMetrics) readErrorRateLocked(ctx context.Context, receipt model.DeploymentReceipt, now, start, end time.Time, stepSec int) model.InvestigationErrorRate {
	result := model.InvestigationErrorRate{
		State: "source_unavailable", Source: latencySource, Metric: m.errorMetric,
		Start: start, End: end, StepSeconds: stepSec, Points: []model.InvestigationErrorRatePoint{},
	}
	promql := fmt.Sprintf(`(sum(rate(%s{controlhub_service_id="%d",controlhub_environment_id="%d",code=~"5.."}[1m])) or vector(0)) / (sum(rate(%s{controlhub_service_id="%d",controlhub_environment_id="%d"}[1m])) > 0)`,
		m.errorMetric, receipt.ServiceID, receipt.EnvironmentID,
		m.errorMetric, receipt.ServiceID, receipt.EnvironmentID)
	state, sampledAt, expected, samples := m.queryRangeLocked(ctx, promql, start, end, now, stepSec)
	result.State = state
	result.SampledAt = sampledAt
	if state == "source_unavailable" {
		return result
	}
	for _, sample := range samples {
		if sample.value < 0 || sample.value > 1.001 {
			continue
		}
		ratio := sample.value
		if ratio > 1 {
			ratio = 1
		}
		result.Points = append(result.Points, model.InvestigationErrorRatePoint{At: sample.at, Ratio: ratio})
	}
	if len(result.Points) > 0 {
		result.State = "available"
		result.HasGaps = len(result.Points) < expected
	}
	return result
}
