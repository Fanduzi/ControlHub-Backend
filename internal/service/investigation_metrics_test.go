package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestInvestigationMetricsBoundsTheEvidenceItAdmits(t *testing.T) {
	receipt := model.DeploymentReceipt{EventID: "orders-1", ServiceID: 101, EnvironmentID: 2,
		DeployedAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	now := receipt.DeployedAt.Add(time.Hour)
	anchor := receipt.DeployedAt.Unix()
	matrix := func(values string) string {
		return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":%s}]}}`, values)
	}
	series := func(offset, count int64) string {
		points := make([]string, 0, count)
		for i := int64(0); i < count; i++ {
			step := offset + i*int64(latencyStep/time.Second)
			points = append(points, fmt.Sprintf("[%d,\"0.0%02d\"]", anchor+step, i))
		}
		return "[" + strings.Join(points, ",") + "]"
	}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		state   string
		points  int
		hasGaps bool
		sampled bool
	}{
		{"sampled window", http.StatusOK, matrix(series(-int64(latencyRadius/time.Second), 5)), "available", 5, true, true},
		{"empty result", http.StatusOK, `{"status":"success","data":{"resultType":"matrix","result":[]}}`, "no_data", 0, false, true},
		{"upstream failure", http.StatusServiceUnavailable, `{}`, "source_unavailable", 0, false, false},
		{"non-finite samples are not evidence", http.StatusOK, matrix(fmt.Sprintf(`[[%d,"NaN"],[%d,"+Inf"],[%d,"0.25"]]`, anchor-900, anchor-885, anchor-870)), "available", 1, true, true},
		{"off-grid timestamps", http.StatusOK, matrix(fmt.Sprintf(`[[%d,"0.25"]]`, anchor-899)), "source_unavailable", 0, false, false},
		{"future samples", http.StatusOK, matrix(fmt.Sprintf(`[[%d,"0.25"]]`, now.Unix()+15)), "source_unavailable", 0, false, false},
		{"more series than admitted", http.StatusOK, `{"status":"success","data":{"resultType":"matrix","result":[{"values":[]},{"values":[]}]}}`, "source_unavailable", 0, false, false},
		{"query warnings", http.StatusOK, `{"status":"success","warnings":["partial"],"data":{"resultType":"matrix","result":[]}}`, "source_unavailable", 0, false, false},
		{"scalar result", http.StatusOK, `{"status":"success","data":{"resultType":"scalar","result":[]}}`, "source_unavailable", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asks []url.Values
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/query_range" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				asks = append(asks, r.URL.Query())
				if got := r.Header.Get("Authorization"); got != "Bearer metrics-token" {
					t.Errorf("authorization = %q", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			endpoint, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			got := NewInvestigationMetrics(*endpoint, "metrics-token", "http_request_duration_seconds_bucket").read(context.Background(), receipt, now)
			if got.State != tc.state || len(got.Points) != tc.points || got.HasGaps != tc.hasGaps || (got.SampledAt != nil) != tc.sampled {
				t.Fatalf("state=%s points=%d gaps=%v sampled=%v, want %s/%d/%v/%v", got.State, len(got.Points), got.HasGaps, got.SampledAt != nil, tc.state, tc.points, tc.hasGaps, tc.sampled)
			}
			if tc.sampled && !got.SampledAt.Equal(now) {
				t.Fatal("captured evidence must name its own capture time")
			}
			if len(asks) == 0 {
				t.Fatal("the reader must call the configured source")
			}
			params := asks[0]
			if !strings.Contains(params.Get("query"), `controlhub_service_id="101",controlhub_environment_id="2"`) {
				t.Fatalf("selector must bind the receipt's service and environment, got %s", params.Get("query"))
			}
			if params.Get("start") != fmt.Sprint(anchor-int64(latencyRadius/time.Second)) || params.Get("end") != fmt.Sprint(min(now.Unix(), anchor+int64(latencyRadius/time.Second))) {
				t.Fatalf("window must centre on the deployment: start=%s end=%s", params.Get("start"), params.Get("end"))
			}
			if params.Get("step") != fmt.Sprint(int(latencyStep/time.Second)) {
				t.Fatalf("step = %s", params.Get("step"))
			}
		})
	}
	for _, window := range []struct {
		name string
		age  time.Duration
		omit int64
	}{
		{"all elapsed points in a recent deployment", 23 * time.Second, -1},
		{"a missing elapsed point", 23 * time.Second, 17},
		{"all points in a completed window", 16 * time.Minute, -1},
	} {
		t.Run(window.name, func(t *testing.T) {
			now := receipt.DeployedAt.Add(window.age)
			start := receipt.DeployedAt.Add(-latencyRadius).Unix()
			end := min(now.Unix(), receipt.DeployedAt.Add(latencyRadius).Unix())
			step := int64(latencyStep / time.Second)
			samples := make([]string, 0)
			for i := int64(0); start+i*step <= end; i++ {
				if i != window.omit {
					samples = append(samples, fmt.Sprintf(`[%d,"0.1"]`, start+i*step))
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("end"); got != fmt.Sprint(end) {
					t.Errorf("query end = %s, want %d", got, end)
				}
				_, _ = fmt.Fprint(w, matrix("["+strings.Join(samples, ",")+"]"))
			}))
			defer server.Close()
			endpoint, _ := url.Parse(server.URL)
			got := NewInvestigationMetrics(*endpoint, "", "http_request_duration_seconds_bucket").read(t.Context(), receipt, now)
			if got.State != "available" || len(got.Points) != len(samples) || got.HasGaps != (window.omit >= 0) {
				t.Fatalf("state %s, points %d, hasGaps %v", got.State, len(got.Points), got.HasGaps)
			}
		})
	}
	t.Run("oversized response is refused", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("x", 65<<10)))
		}))
		defer server.Close()
		endpoint, _ := url.Parse(server.URL)
		if got := NewInvestigationMetrics(*endpoint, "", "http_request_duration_seconds_bucket").read(context.Background(), receipt, now); got.State != "source_unavailable" {
			t.Fatalf("state = %s, want source_unavailable", got.State)
		}
	})
	t.Run("a redirect is not followed with the credential", func(t *testing.T) {
		redirected := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirected = true
			http.Redirect(w, r, "http://127.0.0.1:1/steal", http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		endpoint, _ := url.Parse(server.URL)
		if got := NewInvestigationMetrics(*endpoint, "metrics-token", "http_request_duration_seconds_bucket").read(context.Background(), receipt, now); got.State != "source_unavailable" || !redirected {
			t.Fatalf("state = %s, redirected = %v", got.State, redirected)
		}
	})
	t.Run("disabled without a configured source", func(t *testing.T) {
		var missing *InvestigationMetrics
		if got := missing.read(context.Background(), receipt, now); got.State != "disabled" || len(got.Points) != 0 {
			t.Fatalf("state = %s", got.State)
		}
		if got := missing.readErrorRate(context.Background(), receipt, now); got.State != "disabled" || len(got.Points) != 0 {
			t.Fatalf("error rate state = %s", got.State)
		}
	})
	t.Run("error rate rollup bounds ratios and stays disabled when unset", func(t *testing.T) {
		var queries []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("query")
			queries = append(queries, q)
			if strings.Contains(q, `code=~"5.."`) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"0"],[%d,"0.125"],[%d,"1.5"],[%d,"-0.1"]]}]}}`,
					anchor-900, anchor-885, anchor-870, anchor-855)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"0.05"]]}]}}`, anchor-900)
		}))
		defer server.Close()
		endpoint, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		// Unset error metric makes zero error-rate queries and reports disabled.
		latOnly, errDisabled := NewInvestigationMetrics(*endpoint, "", "http_request_duration_seconds_bucket").readAll(t.Context(), receipt, now)
		if latOnly.State != "available" || errDisabled.State != "disabled" || len(queries) != 1 {
			t.Fatalf("unset error metric: lat=%s err=%s queries=%d", latOnly.State, errDisabled.State, len(queries))
		}
		// Configured error metric queries bounded 5xx ratio and filters out-of-range ratios.
		queries = nil
		lat, errRate := NewInvestigationMetrics(*endpoint, "", "http_request_duration_seconds_bucket").
			WithErrorMetric("http_requests_total").
			readAll(t.Context(), receipt, now)
		if lat.State != "available" || errRate.State != "available" || len(errRate.Points) != 2 {
			t.Fatalf("dual signal: lat=%s err=%+v", lat.State, errRate)
		}
		if errRate.Points[0].Ratio != 0 || errRate.Points[1].Ratio != 0.125 || errRate.Metric != "http_requests_total" {
			t.Fatalf("unexpected error-rate points: %+v", errRate)
		}
		if len(queries) != 2 || !strings.Contains(queries[1], `controlhub_service_id="101",controlhub_environment_id="2",code=~"5.."`) {
			t.Fatalf("error-rate PromQL must bind service, environment, and 5xx code: %v", queries)
		}
	})
}
