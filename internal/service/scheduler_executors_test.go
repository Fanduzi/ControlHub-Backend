package service

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

type fakeSchedulerProbeStore struct {
	probeTargets []SchedulerProbeTarget
	tlsTargets   []SchedulerTLSTarget
	failHealthID map[uint64]error
	failTLSID    map[uint64]error

	mu           sync.Mutex
	healthWrites int
	tlsWrites    int
	notifies     int
	tlsCerts     []model.ResourceTLSCertificate
}

func (f *fakeSchedulerProbeStore) ListActiveProbeTargets(context.Context, bool, int) ([]SchedulerProbeTarget, error) {
	return f.probeTargets, nil
}

func (f *fakeSchedulerProbeStore) ListTLSScanTargets(context.Context, int) ([]SchedulerTLSTarget, error) {
	return f.tlsTargets, nil
}

func (f *fakeSchedulerProbeStore) UpsertHealthObservationNoNotify(_ context.Context, resID uint64, _ model.HealthObservation) error {
	if err := f.failHealthID[resID]; err != nil {
		return err
	}
	f.mu.Lock()
	f.healthWrites++
	f.mu.Unlock()
	return nil
}

func (f *fakeSchedulerProbeStore) UpsertResourceTLSCertificate(_ context.Context, cert model.ResourceTLSCertificate) error {
	if err := f.failTLSID[cert.ResourceID]; err != nil {
		return err
	}
	f.mu.Lock()
	f.tlsWrites++
	f.tlsCerts = append(f.tlsCerts, cert)
	f.mu.Unlock()
	return nil
}

func (f *fakeSchedulerProbeStore) NotifyReadModelOnce(context.Context) {
	f.mu.Lock()
	f.notifies++
	f.mu.Unlock()
}

type fakeExpiryRepo struct {
	refs        []ExpirySweepCandidateRef
	failItemIDs map[uint64]error
	dispatched  atomic.Int32
}

func (f *fakeExpiryRepo) ListVisibleExpiryPage(context.Context, AuthenticatedUser, model.ExpiryRadarListQuery, time.Time) (ExpiryRadarPageResult, error) {
	return ExpiryRadarPageResult{}, nil
}

func (f *fakeExpiryRepo) ListSweepCandidateIDs(context.Context, int, bool, time.Time) ([]ExpirySweepCandidateRef, error) {
	return f.refs, nil
}

func (f *fakeExpiryRepo) ProcessSweepCandidate(_ context.Context, ref ExpirySweepCandidateRef, _ int, _ bool, _ time.Time) (ExpiryAlertOutcome, error) {
	if err := f.failItemIDs[ref.ItemID]; err != nil {
		return ExpiryAlertOutcome{}, err
	}
	f.dispatched.Add(1)
	return ExpiryAlertOutcome{AlertDispatched: true, AlertBucket: model.ExpiryBucket7d}, nil
}

type oneShotExpiryJobStore struct {
	fakeSchedulerJobStore
	claimedOnce *atomic.Bool
	job         model.ClaimedScheduledJob
}

func (s *oneShotExpiryJobStore) ClaimDueJobs(context.Context, string, time.Duration, int) ([]model.ClaimedScheduledJob, error) {
	if s.claimedOnce.CompareAndSwap(false, true) {
		return []model.ClaimedScheduledJob{s.job}, nil
	}
	return nil, nil
}

func (s *oneShotExpiryJobStore) CompleteJobRunWithFence(context.Context, ScheduledJobCompletionInput) (bool, error) {
	return true, nil
}

type fakeSchedulerJobStore struct {
	claimed       []model.ClaimedScheduledJob
	completeOK    bool
	completeErr   error
	reapCalled    atomic.Int32
	completeCalls atomic.Int32
}

func (f *fakeSchedulerJobStore) ListScheduledJobs(context.Context, AuthenticatedUser, model.ScheduledJobListQuery) ([]model.ScheduledJob, int, error) {
	return nil, 0, nil
}
func (f *fakeSchedulerJobStore) GetScheduledJobByID(context.Context, AuthenticatedUser, uint64) (model.ScheduledJob, error) {
	return model.ScheduledJob{}, nil
}
func (f *fakeSchedulerJobStore) ListScheduledJobRuns(context.Context, AuthenticatedUser, uint64, model.ScheduledJobRunListQuery) ([]model.ScheduledJobRun, int, error) {
	return nil, 0, nil
}
func (f *fakeSchedulerJobStore) CreateScheduledJobWithAudit(context.Context, AuthenticatedUser, model.ScheduledJobCreateRequest, string, time.Time, time.Time) (model.ScheduledJob, error) {
	return model.ScheduledJob{}, nil
}
func (f *fakeSchedulerJobStore) UpdateScheduledJobWithAudit(context.Context, AuthenticatedUser, uint64, model.ScheduledJobPatchRequest, *string, *time.Time, time.Time) (model.ScheduledJob, error) {
	return model.ScheduledJob{}, nil
}
func (f *fakeSchedulerJobStore) DeleteScheduledJobWithAudit(context.Context, AuthenticatedUser, uint64, time.Time) error {
	return nil
}
func (f *fakeSchedulerJobStore) TriggerScheduledJobWithAudit(context.Context, AuthenticatedUser, uint64, time.Duration, time.Time) (model.ScheduledJobTriggerResponse, error) {
	return model.ScheduledJobTriggerResponse{}, nil
}
func (f *fakeSchedulerJobStore) ClaimDueJobs(context.Context, string, time.Duration, int) ([]model.ClaimedScheduledJob, error) {
	return f.claimed, nil
}
func (f *fakeSchedulerJobStore) ReapExpiredDisabledLeases(context.Context, int) (int, error) {
	f.reapCalled.Add(1)
	return 0, nil
}
func (f *fakeSchedulerJobStore) CompleteJobRunWithFence(context.Context, ScheduledJobCompletionInput) (bool, error) {
	f.completeCalls.Add(1)
	return f.completeOK, f.completeErr
}

type fakeFreezeLookupForDryRun struct {
	GovernanceWindowRepository
	err error
}

func (f *fakeFreezeLookupForDryRun) ListActiveChangeFreezesAt(context.Context, time.Time) ([]model.GovernanceWindow, error) {
	return nil, f.err
}

func TestSchedulerExecutors_SharedReplicaConcurrencyAndHostLimiter(t *testing.T) {
	var (
		activeTotal atomic.Int32
		peakTotal   atomic.Int32
		activeHost  atomic.Int32
		peakHost    atomic.Int32
	)
	recordEnter := func(isSameHost bool) {
		cur := activeTotal.Add(1)
		for {
			p := peakTotal.Load()
			if cur <= p || peakTotal.CompareAndSwap(p, cur) {
				break
			}
		}
		if isSameHost {
			hc := activeHost.Add(1)
			for {
				p := peakHost.Load()
				if hc <= p || peakHost.CompareAndSwap(p, hc) {
					break
				}
			}
		}
	}

	// Start 4 distinct HTTP servers on 127.0.0.1 (same host -> HostLimiter must serialize to 1!)
	// plus test replica semaphore with Concurrency=3 (and clamping when 16 is passed).
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		recordEnter(true)
		time.Sleep(25 * time.Millisecond)
		activeHost.Add(-1)
		activeTotal.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()
	httpPort := httpSrv.Listener.Addr().(*net.TCPAddr).Port

	// Also create a self-signed TLS server on 127.0.0.1 sharing the same host limiter.
	cert, pool := newUnitSelfSignedCert(t)
	tlsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tls: %v", err)
	}
	defer tlsLn.Close()
	go func() {
		for {
			raw, aErr := tlsLn.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				recordEnter(true)
				time.Sleep(25 * time.Millisecond)
				// Decrement before completing TLS handshake (matching httpSrv above) so the
				// client cannot finish HandshakeContext and release HostLimiter before the
				// server goroutine decrements its counter.
				activeHost.Add(-1)
				activeTotal.Add(-1)
				srv := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
				_ = srv.Handshake()
			}(raw)
		}
	}()
	tlsPort := tlsLn.Addr().(*net.TCPAddr).Port

	host := "127.0.0.1"
	path := "/"
	probeTargets := make([]SchedulerProbeTarget, 0, 4)
	tlsTargets := make([]SchedulerTLSTarget, 0, 4)
	for i := uint64(1); i <= 4; i++ {
		p := httpPort
		probeTargets = append(probeTargets, SchedulerProbeTarget{
			Resource: model.Resource{ID: i, ResourceType: model.ResourceTypeService, Name: "svc"},
			ProbeConfig: &model.ResourceProbeConfig{
				ResourceID: i,
				Protocol:   model.ProbeProtocolHTTP,
				Port:       &p,
				Path:       &path,
				TargetHost: &host,
				Enabled:    true,
			},
		})
		tlsTargets = append(tlsTargets, SchedulerTLSTarget{
			ResourceID: 100 + i,
			TargetHost: "127.0.0.1",
			Port:       tlsPort,
			ServerName: "unit.internal.example",
		})
	}

	// Clamping check: Concurrency=16 must clamp to maxReplicaSchedulerConcurrency (8).
	clampedExec := NewSchedulerExecutors(SchedulerExecutorsOptions{Concurrency: 16})
	if clampedExec.concurrency != maxReplicaSchedulerConcurrency || cap(clampedExec.workerSem) != maxReplicaSchedulerConcurrency {
		t.Fatalf("expected concurrency clamped to %d, got %d (sem cap %d)", maxReplicaSchedulerConcurrency, clampedExec.concurrency, cap(clampedExec.workerSem))
	}

	store := &fakeSchedulerProbeStore{probeTargets: probeTargets, tlsTargets: tlsTargets}
	exec := NewSchedulerExecutors(SchedulerExecutorsOptions{
		ProbeStore:  store,
		SSRFPolicy:  netprobe.SSRFPolicy{AllowLoopbackForTests: true},
		Concurrency: 3,
		TLSRootCAs:  pool,
	})

	// Launch 2 overlapping active_health_probe jobs + 2 overlapping tls_cert_scan jobs concurrently.
	var wg sync.WaitGroup
	jobs := []model.ScheduledJob{
		{ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true, ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`)},
		{ID: 2, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true, ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`)},
		{ID: 3, JobKind: model.ScheduledJobKindTLSCertScan, IsGlobal: true, ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`)},
		{ID: 4, JobKind: model.ScheduledJobKindTLSCertScan, IsGlobal: true, ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`)},
	}
	for _, j := range jobs {
		wg.Add(1)
		go func(job model.ScheduledJob) {
			defer wg.Done()
			res := exec.Execute(context.Background(), job)
			if !res.Succeeded {
				t.Errorf("job %d (%s) failed: %+v", job.ID, job.JobKind, res)
			}
		}(j)
	}
	wg.Wait()

	if peakTotal.Load() > 3 {
		t.Fatalf("replica peak concurrency = %d, want <= 3", peakTotal.Load())
	}
	if peakHost.Load() > 1 {
		t.Fatalf("shared HostLimiter peak concurrency on 127.0.0.1 = %d, want <= 1", peakHost.Load())
	}
}

func TestSchedulerExecutors_PersistenceFailuresVsNegativeProbesAndLostFence(t *testing.T) {
	// Negative HTTP 500 probe with successful DB persistence MUST succeed.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	port := errSrv.Listener.Addr().(*net.TCPAddr).Port
	host := "127.0.0.1"
	path := "/"
	t1 := SchedulerProbeTarget{
		Resource: model.Resource{ID: 1, ResourceType: model.ResourceTypeService, Name: "svc-1"},
		ProbeConfig: &model.ResourceProbeConfig{
			ResourceID: 1, Protocol: model.ProbeProtocolHTTP, Port: &port, Path: &path, TargetHost: &host, Enabled: true,
		},
	}
	t2 := SchedulerProbeTarget{
		Resource: model.Resource{ID: 2, ResourceType: model.ResourceTypeService, Name: "svc-2"},
		ProbeConfig: &model.ResourceProbeConfig{
			ResourceID: 2, Protocol: model.ProbeProtocolHTTP, Port: &port, Path: &path, TargetHost: &host, Enabled: true,
		},
	}

	t.Run("negative probe persisted cleanly succeeds", func(t *testing.T) {
		store := &fakeSchedulerProbeStore{probeTargets: []SchedulerProbeTarget{t1}}
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{
			ProbeStore: store,
			SSRFPolicy: netprobe.SSRFPolicy{AllowLoopbackForTests: true},
		})
		res := exec.Execute(context.Background(), model.ScheduledJob{
			ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true,
			ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`),
		})
		if !res.Succeeded {
			t.Fatalf("expected negative HTTP 500 probe with clean DB write to succeed, got %+v", res)
		}
	})

	t.Run("all-failed and partial probe persistence fail while preserving isolation", func(t *testing.T) {
		allFailStore := &fakeSchedulerProbeStore{
			probeTargets: []SchedulerProbeTarget{t1, t2},
			failHealthID: map[uint64]error{1: errors.New("db write failed"), 2: errors.New("db write failed")},
		}
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{
			ProbeStore: allFailStore,
			SSRFPolicy: netprobe.SSRFPolicy{AllowLoopbackForTests: true},
		})
		res := exec.Execute(context.Background(), model.ScheduledJob{
			ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true,
			ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`),
		})
		if res.Succeeded || res.ErrorCode != "probe_persistence_failed" {
			t.Fatalf("expected probe_persistence_failed on all-failed store, got %+v", res)
		}

		partialStore := &fakeSchedulerProbeStore{
			probeTargets: []SchedulerProbeTarget{t1, t2},
			failHealthID: map[uint64]error{2: errors.New("db write failed")},
		}
		execPartial := NewSchedulerExecutors(SchedulerExecutorsOptions{
			ProbeStore: partialStore,
			SSRFPolicy: netprobe.SSRFPolicy{AllowLoopbackForTests: true},
		})
		resPartial := execPartial.Execute(context.Background(), model.ScheduledJob{
			ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true,
			ConfigJSON: json.RawMessage(`{"timeoutSeconds":3,"maxTargets":10}`),
		})
		if resPartial.Succeeded || resPartial.ErrorCode != "probe_persistence_failed" {
			t.Fatalf("expected probe_persistence_failed on partial failure, got %+v", resPartial)
		}
		if partialStore.healthWrites != 1 {
			t.Fatalf("expected item 1 still persisted under partial failure, got %d writes", partialStore.healthWrites)
		}
	})

	t.Run("all-failed and partial expiry sweep persistence fail with per-item isolation", func(t *testing.T) {
		refs := []ExpirySweepCandidateRef{
			{ItemKind: model.ExpiryItemKindTLSCert, ItemID: 10},
			{ItemKind: model.ExpiryItemKindTLSCert, ItemID: 11},
		}
		allFailRepo := &fakeExpiryRepo{
			refs:        refs,
			failItemIDs: map[uint64]error{10: errors.New("tx failed"), 11: errors.New("tx failed")},
		}
		svcAll := NewExpiryRadarService(allFailRepo, nil)
		sumAll, err := svcAll.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
		if err == nil || sumAll.Errors != 2 || sumAll.AlertsDispatched != 0 {
			t.Fatalf("expected all-failed sweep error with errors=2, got sum=%+v err=%v", sumAll, err)
		}

		partialRepo := &fakeExpiryRepo{
			refs:        refs,
			failItemIDs: map[uint64]error{11: errors.New("tx failed")},
		}
		svcPartial := NewExpiryRadarService(partialRepo, nil)
		sumPartial, err := svcPartial.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
		if err == nil || sumPartial.Errors != 1 || sumPartial.AlertsDispatched != 1 {
			t.Fatalf("expected partial sweep error with 1 dispatched & 1 error, got sum=%+v err=%v", sumPartial, err)
		}
	})

	t.Run("lost fence and completion error never emit succeeded hook", func(t *testing.T) {
		probeStore := &fakeSchedulerProbeStore{probeTargets: nil}
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{ProbeStore: probeStore})
		claimed := []model.ClaimedScheduledJob{{
			Job:        model.ScheduledJob{ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true, ConfigJSON: json.RawMessage(`{}`)},
			RunID:      10,
			LeaseToken: "tok",
		}}

		for _, tc := range []struct {
			name         string
			applied      bool
			completeErr  error
			wantOutcomes []string
		}{
			// Late completion after another replica already reclaimed/reaped the lease
			// must NOT emit a second lease_expired metric (P2-5).
			{"lost fence emits no duplicate outcome", false, nil, nil},
			{"completion error", false, errors.New("commit failed"), []string{model.ScheduledJobRunStatusFailed}},
			{"committed applied", true, nil, []string{model.ScheduledJobRunStatusSucceeded}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var outcomes []string
				store := &fakeSchedulerJobStore{claimed: claimed, completeOK: tc.applied, completeErr: tc.completeErr}
				sched := NewBuiltinScheduler(store, exec, BuiltinSchedulerOptions{
					OnRunOutcome: func(_ string, result string, _ time.Duration) {
						outcomes = append(outcomes, result)
					},
				})
				if _, err := sched.ProcessOnce(context.Background()); err != nil {
					t.Fatalf("ProcessOnce: %v", err)
				}
				if store.reapCalled.Load() != 1 {
					t.Fatalf("expected ReapExpiredDisabledLeases called once, got %d", store.reapCalled.Load())
				}
				if len(outcomes) != len(tc.wantOutcomes) {
					t.Fatalf("outcomes = %v, want %v", outcomes, tc.wantOutcomes)
				}
				for i := range outcomes {
					if outcomes[i] != tc.wantOutcomes[i] {
						t.Fatalf("outcomes[%d] = %q, want %q", i, outcomes[i], tc.wantOutcomes[i])
					}
				}
			})
		}
	})

	t.Run("reclaimed expired lease counted strictly once across two registries", func(t *testing.T) {
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{ProbeStore: &fakeSchedulerProbeStore{}})
		priorRunID := uint64(10)

		regA := metrics.NewRegistry("1.6.0")
		regB := metrics.NewRegistry("1.6.0")

		// Replica B reclaims A's expired lease (ReclaimedPriorID = 10) and completes cleanly.
		storeB := &fakeSchedulerJobStore{
			claimed: []model.ClaimedScheduledJob{{
				Job:              model.ScheduledJob{ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true, ConfigJSON: json.RawMessage(`{}`)},
				RunID:            11,
				LeaseToken:       "tok-b",
				ReclaimedPriorID: &priorRunID,
			}},
			completeOK: true,
		}
		schedB := NewBuiltinScheduler(storeB, exec, BuiltinSchedulerOptions{
			ReplicaID:    "replica-b",
			OnRunOutcome: regB.RecordSchedulerRun,
		})
		if _, err := schedB.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("replica B ProcessOnce: %v", err)
		}

		// Replica A finishes late and loses the fencing token (applied == false, err == nil).
		storeA := &fakeSchedulerJobStore{
			claimed: []model.ClaimedScheduledJob{{
				Job:        model.ScheduledJob{ID: 1, JobKind: model.ScheduledJobKindActiveHealthProbe, IsGlobal: true, ConfigJSON: json.RawMessage(`{}`)},
				RunID:      priorRunID,
				LeaseToken: "tok-a-stale",
			}},
			completeOK: false,
		}
		schedA := NewBuiltinScheduler(storeA, exec, BuiltinSchedulerOptions{
			ReplicaID:    "replica-a",
			OnRunOutcome: regA.RecordSchedulerRun,
		})
		if _, err := schedA.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("replica A ProcessOnce: %v", err)
		}

		var bufA, bufB bytes.Buffer
		regA.WritePrometheus(&bufA)
		regB.WritePrometheus(&bufB)
		outA, outB := bufA.String(), bufB.String()

		if !strings.Contains(outA, `controlhub_scheduler_runs_total{job_kind="active_health_probe",result="lease_expired"} 0`) {
			t.Fatalf("replica A late completion must NOT increment lease_expired:\n%s", outA)
		}
		if !strings.Contains(outA, `controlhub_scheduler_runs_total{job_kind="active_health_probe",result="succeeded"} 0`) {
			t.Fatalf("replica A lost fence must NOT increment succeeded:\n%s", outA)
		}
		if !strings.Contains(outB, `controlhub_scheduler_runs_total{job_kind="active_health_probe",result="lease_expired"} 1`) {
			t.Fatalf("replica B reclaim must increment lease_expired once:\n%s", outB)
		}
		if !strings.Contains(outB, `controlhub_scheduler_runs_total{job_kind="active_health_probe",result="succeeded"} 1`) {
			t.Fatalf("replica B committed completion must increment succeeded once:\n%s", outB)
		}
	})

	t.Run("expiry alert observer registered before BuiltinScheduler.Start fires race-free on first tick", func(t *testing.T) {
		expiryRepo := &fakeExpiryRepo{
			refs: []ExpirySweepCandidateRef{{ItemKind: model.ExpiryItemKindTLSCert, ItemID: 77}},
		}
		expirySvc := NewExpiryRadarService(expiryRepo, nil)
		alertObserved := make(chan string, 1)
		// Register observer strictly BEFORE Start() (P2-6).
		expirySvc.WithMetricsObserver(func(itemKind, bucket string) {
			select {
			case alertObserved <- itemKind + ":" + bucket:
			default:
			}
		})

		var claimedOnce atomic.Bool
		oneShotStore := &oneShotExpiryJobStore{
			claimedOnce: &claimedOnce,
			job: model.ClaimedScheduledJob{
				Job: model.ScheduledJob{
					ID:         99,
					JobKind:    model.ScheduledJobKindExpiryRadarSweep,
					IsGlobal:   true,
					ConfigJSON: json.RawMessage(`{"horizonDays":30}`),
				},
				RunID:      1,
				LeaseToken: "tok-first-tick",
			},
		}
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{ExpiryService: expirySvc})
		sched := NewBuiltinScheduler(oneShotStore, exec, BuiltinSchedulerOptions{
			ReplicaID:    "replica-race-check",
			PollInterval: 5 * time.Millisecond,
		})
		sched.Start()
		defer sched.Close()

		select {
		case got := <-alertObserved:
			if got != model.ExpiryItemKindTLSCert+":"+model.ExpiryBucket7d {
				t.Fatalf("observed alert = %q, want tls_cert:7d", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for first scheduled expiry_radar_sweep tick alert")
		}
	})
}

func TestSchedulerExecutors_RunbookDryRunRejectsDisabledTargetFailedFreezeAndUnpublishedVersion(t *testing.T) {
	stgEnvID := uint64(2)
	stgTier := model.EnvironmentTierStaging
	pubVer := uint32(1)
	targetID := uint64(77)

	baseDetail := &model.RunbookDetail{
		Runbook: model.Runbook{
			ID: 50, Slug: "stg-wh", Status: model.RunbookStatusPublished,
			ScopeEnvironmentID: &stgEnvID, EnvironmentTier: &stgTier,
			LatestVersion: 2, PublishedVersion: &pubVer,
		},
	}
	baseVer := &model.RunbookVersion{
		ID: 1, RunbookID: 50, Version: 1, ActionKind: model.RunbookActionWebhookCall, TargetID: &targetID,
	}

	t.Run("disabled webhook target fails dry-run with valid=false", func(t *testing.T) {
		rbRepo := &fakeRunbookRepoForMFA{detail: baseDetail, version: baseVer}
		targetRepo := &fakeRunbookTargetRepoForMFA{
			target: &model.RunbookTargetRecord{
				RunbookTarget: model.RunbookTarget{
					ID: targetID, Name: "stg-hook", TargetType: model.RunbookTargetTypeWebhook,
					ScopeEnvironmentID: &stgEnvID, EnvironmentTier: &stgTier, Enabled: false,
				},
			},
		}
		rbSvc := NewRunbookService(rbRepo, targetRepo, nil, nil, nil, fixedServiceClock{now: time.Now().UTC()})
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{RunbookSvc: rbSvc})
		res := exec.Execute(context.Background(), model.ScheduledJob{
			ID: 1, JobKind: model.ScheduledJobKindRunbookDryRun, IsGlobal: true,
			ConfigJSON: json.RawMessage(`{"runbookId":50,"version":1}`),
		})
		if res.Succeeded {
			t.Fatalf("expected disabled target dry-run to fail, got %+v", res)
		}
		var sum runbookDryRunSummary
		if err := json.Unmarshal([]byte(res.SummaryJSON), &sum); err != nil || sum.Valid {
			t.Fatalf("expected valid=false summary, got %s (err=%v)", res.SummaryJSON, err)
		}
	})

	t.Run("failed freeze lookup fails dry-run with valid=false", func(t *testing.T) {
		rbRepo := &fakeRunbookRepoForMFA{detail: baseDetail, version: baseVer}
		targetRepo := &fakeRunbookTargetRepoForMFA{
			target: &model.RunbookTargetRecord{
				RunbookTarget: model.RunbookTarget{
					ID: targetID, Name: "stg-hook", TargetType: model.RunbookTargetTypeWebhook,
					ScopeEnvironmentID: &stgEnvID, EnvironmentTier: &stgTier, Enabled: true,
				},
			},
		}
		rbSvc := NewRunbookService(rbRepo, targetRepo, &fakeFreezeLookupForDryRun{err: errors.New("freeze store unavailable")}, nil, nil, fixedServiceClock{now: time.Now().UTC()})
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{RunbookSvc: rbSvc})
		res := exec.Execute(context.Background(), model.ScheduledJob{
			ID: 1, JobKind: model.ScheduledJobKindRunbookDryRun, IsGlobal: true,
			ConfigJSON: json.RawMessage(`{"runbookId":50,"version":1}`),
		})
		if res.Succeeded {
			t.Fatalf("expected failed freeze lookup to fail dry-run, got %+v", res)
		}
		var sum runbookDryRunSummary
		if err := json.Unmarshal([]byte(res.SummaryJSON), &sum); err != nil || sum.Valid {
			t.Fatalf("expected valid=false summary on freeze error, got %s (err=%v)", res.SummaryJSON, err)
		}
	})

	t.Run("unpublished draft version fails runtime preflight", func(t *testing.T) {
		rbRepo := &fakeRunbookRepoForMFA{detail: baseDetail, version: baseVer}
		rbSvc := NewRunbookService(rbRepo, nil, nil, nil, nil, fixedServiceClock{now: time.Now().UTC()})
		exec := NewSchedulerExecutors(SchedulerExecutorsOptions{RunbookSvc: rbSvc})
		res := exec.Execute(context.Background(), model.ScheduledJob{
			ID: 1, JobKind: model.ScheduledJobKindRunbookDryRun, IsGlobal: true,
			ConfigJSON: json.RawMessage(`{"runbookId":50,"version":2}`),
		})
		if res.Succeeded || res.ErrorCode != "runbook_not_published" {
			t.Fatalf("expected runbook_not_published for draft v2, got %+v", res)
		}
	})
}

func newUnitSelfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "unit.internal.example"},
		DNSNames:              []string{"unit.internal.example"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}
