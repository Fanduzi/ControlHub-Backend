package ddlrunner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func newTestRunnerWithNoopBinaries(t *testing.T, baseURL string, override func(*RunnerConfig)) *Runner {
	t.Helper()
	client, err := NewClient(ClientConfig{
		BaseURL:               baseURL,
		Token:                 "chdr_" + strings.Repeat("c", 64),
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	missingDir := t.TempDir()
	cfg := RunnerConfig{
		GhOstBinary:           filepath.Join(missingDir, "no-gh-ost"),
		BinlogvizBinary:       filepath.Join(missingDir, "no-binlogviz"),
		MySQLBinary:           filepath.Join(missingDir, "no-mysql"),
		PGRepackBinary:        filepath.Join(missingDir, "no-pg-repack"),
		WorkDir:               t.TempDir(),
		AllowInsecureLocalDev: true,
		Logger:                log.New(io.Discard, "", 0),
	}
	if override != nil {
		override(&cfg)
	}
	return NewRunner(client, cfg)
}

func TestRunnerRunOnce_NoJobClaimed(t *testing.T) {
	t.Parallel()

	var claimCalls, leaseCalls, completeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ddl-runner/claim":
			claimCalls.Add(1)
			_, _ = w.Write([]byte(`{"claimed":false}`))
		case "/ddl-runner/executions/1/lease":
			leaseCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/ddl-runner/executions/1/complete":
			completeCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runner := newTestRunnerWithNoopBinaries(t, srv.URL, nil)
	claimed, err := runner.RunOnce(context.Background())
	if err != nil || claimed {
		t.Fatalf("RunOnce = (%v, %v), want (false, nil)", claimed, err)
	}
	if claimCalls.Load() != 1 || leaseCalls.Load() != 0 || completeCalls.Load() != 0 {
		t.Fatalf("calls claim=%d lease=%d complete=%d, want 1/0/0", claimCalls.Load(), leaseCalls.Load(), completeCalls.Load())
	}
}

func TestRunnerRunOnce_UnsupportedJobKindReportsFailed(t *testing.T) {
	t.Parallel()

	exp := time.Now().UTC().Add(2 * time.Minute)
	var (
		mu            sync.Mutex
		completeCalls int
		gotComplete   model.DDLRunnerCompleteRequest
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ddl-runner/claim":
			_ = json.NewEncoder(w).Encode(model.DDLRunnerClaimedJob{
				Claimed:        true,
				ExecutionID:    555,
				ExecutionKey:   "exec-unsupported-555",
				JobKind:        "unsupported_future_kind",
				LeaseToken:     "lease-tok-555",
				AttemptEpoch:   3,
				LeaseExpiresAt: &exp,
			})
		case "/ddl-runner/executions/555/lease":
			_ = json.NewEncoder(w).Encode(model.DDLRunnerLeaseResponse{
				Renewed:        true,
				LeaseExpiresAt: time.Now().UTC().Add(2 * time.Minute),
			})
		case "/ddl-runner/executions/555/complete":
			var req model.DDLRunnerCompleteRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			completeCalls++
			gotComplete = req
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(model.DDLRunnerCompleteResponse{
				ExecutionID: 555,
				Status:      req.Outcome,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runner := newTestRunnerWithNoopBinaries(t, srv.URL, func(cfg *RunnerConfig) {
		cfg.LeaseRenewInterval = 30 * time.Second
	})

	claimed, err := runner.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("RunOnce = (%v, %v), want (true, nil)", claimed, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if completeCalls != 1 {
		t.Fatalf("completeCalls = %d, want 1", completeCalls)
	}
	if gotComplete.Outcome != model.SQLExecStatusFailed || gotComplete.ErrorCode != "validation_failed" {
		t.Fatalf("completeReq = %+v, want outcome=failed errorCode=validation_failed", gotComplete)
	}
	if gotComplete.LeaseToken != "lease-tok-555" || gotComplete.AttemptEpoch != 3 || gotComplete.JobKind != "unsupported_future_kind" {
		t.Fatalf("unexpected complete metadata: %+v", gotComplete)
	}
}

func TestRunnerLeaseLoop_CancelOnLeaseLostHTTP409(t *testing.T) {
	t.Parallel()

	var leaseCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ddl-runner/executions/777/lease" {
			leaseCalls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"sql_exec_lease_lost","message":"lease superseded by newer attempt"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	runner := newTestRunnerWithNoopBinaries(t, srv.URL, func(cfg *RunnerConfig) {
		cfg.LeaseRenewInterval = 20 * time.Millisecond
		cfg.LeaseSafetyMargin = 15 * time.Second
	})

	leaseState := newLeaseCoordinator(time.Now().UTC().Add(2*time.Minute), 0, "")
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	job := model.DDLRunnerClaimedJob{
		ExecutionID:  777,
		LeaseToken:   "lease-tok-777",
		AttemptEpoch: 2,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.leaseLoop(runCtx, cancelRun, job, leaseState)
	}()

	select {
	case <-runCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("runCtx was not cancelled promptly after HTTP 409 lease loss")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("leaseLoop goroutine did not exit promptly after lease loss")
	}

	if leaseCalls.Load() < 1 {
		t.Fatalf("leaseCalls = %d, want >= 1", leaseCalls.Load())
	}
	if !leaseState.Snapshot().LeaseLost {
		t.Fatal("expected leaseState.Snapshot().LeaseLost == true after HTTP 409")
	}
}

func TestRunnerRun_InitialHeartbeatAndCleanContextExit(t *testing.T) {
	t.Parallel()

	var hbCalls, claimCalls atomic.Int32
	hbSeen := make(chan struct{}, 1)
	claimSeen := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ddl-runner/heartbeat":
			hbCalls.Add(1)
			select {
			case hbSeen <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"runnerId":1,"runnerKey":"rk_run","status":"active","lastHeartbeatAt":"2026-12-17T00:00:00Z"}`))
		case "/ddl-runner/claim":
			claimCalls.Add(1)
			select {
			case claimSeen <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"claimed":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runner := newTestRunnerWithNoopBinaries(t, srv.URL, func(cfg *RunnerConfig) {
		cfg.PollInterval = 25 * time.Millisecond
		cfg.HeartbeatInterval = 10 * time.Second
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runner.Run(ctx)
	}()

	select {
	case <-hbSeen:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("expected Runner.Run to emit an initial heartbeat")
	}

	select {
	case <-claimSeen:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("expected Runner.Run to poll /ddl-runner/claim")
	}

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Runner.Run error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Runner.Run did not exit cleanly after context cancellation")
	}

	if hbCalls.Load() < 1 {
		t.Fatalf("hbCalls = %d, want >= 1", hbCalls.Load())
	}
	if claimCalls.Load() < 1 {
		t.Fatalf("claimCalls = %d, want >= 1", claimCalls.Load())
	}
}
