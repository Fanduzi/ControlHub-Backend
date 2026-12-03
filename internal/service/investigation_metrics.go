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

// InvestigationMetrics reads one rollup from an operator-configured Prometheus.
// The query identity and time window come from the stored deployment receipt.
type InvestigationMetrics struct {
	endpoint url.URL
	token    string
	metric   string
	client   *http.Client
	inFlight chan struct{}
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

func (m *InvestigationMetrics) read(ctx context.Context, receipt model.DeploymentReceipt, now time.Time) model.InvestigationLatency {
	anchor := receipt.DeployedAt.Truncate(time.Second)
	start := anchor.Add(-latencyRadius)
	end := anchor.Add(latencyRadius)
	result := model.InvestigationLatency{
		State: "disabled", Source: latencySource,
		Start: start, End: end, StepSeconds: int(latencyStep / time.Second), Points: []model.InvestigationLatencyPoint{},
	}
	if m == nil {
		return result
	}
	result.Metric = m.metric
	result.State = "source_unavailable"
	select {
	case m.inFlight <- struct{}{}:
		defer func() { <-m.inFlight }()
	default:
		return result
	}

	endpoint := m.endpoint
	queryEnd := min(end.Unix(), now.Unix())
	expectedPoints := 1 + int((queryEnd-start.Unix())/int64(result.StepSeconds))
	params := url.Values{
		"query": {fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(%s{controlhub_service_id="%d",controlhub_environment_id="%d"}[1m])))`,
			m.metric, receipt.ServiceID, receipt.EnvironmentID)},
		"start":   {strconv.FormatInt(start.Unix(), 10)},
		"end":     {strconv.FormatInt(queryEnd, 10)},
		"step":    {strconv.Itoa(result.StepSeconds)},
		"timeout": {"2s"},
		"limit":   {"2"},
	}
	endpoint.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return result
	}
	if m.token != "" {
		req.Header.Set("Authorization", "Bearer "+m.token)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return result
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result
	}
	const maxBodyBytes = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		return result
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
		return result
	}
	result.SampledAt = &now
	result.State = "no_data"
	if len(data.Data.Result) == 0 {
		return result
	}
	values := data.Data.Result[0].Values
	if len(values) > expectedPoints {
		result.State = "source_unavailable"
		result.SampledAt = nil
		return result
	}
	var previous int64
	for _, value := range values {
		var stamp int64
		var raw string
		if len(value) != 2 || json.Unmarshal(value[0], &stamp) != nil || json.Unmarshal(value[1], &raw) != nil ||
			stamp <= previous || stamp < start.Unix() || stamp > queryEnd || (stamp-start.Unix())%int64(result.StepSeconds) != 0 {
			result.State = "source_unavailable"
			result.SampledAt = nil
			result.Points = result.Points[:0]
			return result
		}
		previous = stamp
		seconds, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
			continue
		}
		result.Points = append(result.Points, model.InvestigationLatencyPoint{At: time.Unix(stamp, 0).UTC(), Seconds: seconds})
	}
	if len(result.Points) > 0 {
		result.State = "available"
		result.HasGaps = len(result.Points) < expectedPoints
	}
	return result
}
