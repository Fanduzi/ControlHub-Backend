package outbox

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

type fakeOutboxStore struct {
	mu               sync.Mutex
	now              time.Time
	events           []Event
	incidentStates   map[uint64]string
	targetDeliveries map[uint64]map[uint64]TargetDeliveryStatus
	outcomes         map[uint64]string
	retryDelays      map[uint64]time.Duration
	lastErr          map[uint64]string
}

func newFakeOutboxStore(now time.Time, events ...Event) *fakeOutboxStore {
	return &fakeOutboxStore{
		now:              now,
		events:           events,
		incidentStates:   make(map[uint64]string),
		targetDeliveries: make(map[uint64]map[uint64]TargetDeliveryStatus),
		outcomes:         make(map[uint64]string),
		retryDelays:      make(map[uint64]time.Duration),
		lastErr:          make(map[uint64]string),
	}
}

func (s *fakeOutboxStore) ClaimDue(_ context.Context, _ string, _ time.Duration, limit int) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Event, 0)
	for i := range s.events {
		if len(out) >= limit {
			break
		}
		ev := &s.events[i]
		if ev.Status == "pending" {
			ev.Status = "leased"
			ev.Attempts++
			ev.LeaseToken = NewLeaseToken()
			ev.DBNow = s.now
			out = append(out, *ev)
		}
	}
	return out, nil
}

func (s *fakeOutboxStore) GetIncidentState(_ context.Context, incidentID uint64) (string, uint64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.incidentStates[incidentID]
	return st, 1, ok, nil
}

func (s *fakeOutboxStore) EnsureTargetDeliveries(_ context.Context, outboxID uint64, eventUUID string, webhookIDs []uint64) (map[uint64]TargetDeliveryStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.targetDeliveries[outboxID]
	if m == nil {
		m = make(map[uint64]TargetDeliveryStatus)
		s.targetDeliveries[outboxID] = m
	}
	for _, wid := range webhookIDs {
		if _, ok := m[wid]; !ok {
			m[wid] = TargetDeliveryStatus{
				WebhookID:  wid,
				DeliveryID: DeterministicDeliveryID(eventUUID, wid),
				Status:     "pending",
			}
		}
	}
	cp := make(map[uint64]TargetDeliveryStatus, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp, nil
}

func (s *fakeOutboxStore) RecordTargetOutcome(_ context.Context, outboxID uint64, leaseToken string, webhookID uint64, status string, _ *int, _ string, retryDelay time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.events {
		if s.events[i].ID == outboxID {
			if s.events[i].LeaseToken != leaseToken {
				return false, nil
			}
			m := s.targetDeliveries[outboxID]
			st := m[webhookID]
			st.Status = status
			st.Attempts++
			if retryDelay > 0 {
				st.NextAttemptAt = s.now.Add(retryDelay)
			}
			m[webhookID] = st
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeOutboxStore) CompleteWithFence(_ context.Context, id uint64, leaseToken, status string, retryDelay time.Duration, lastErr string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.events {
		if s.events[i].ID == id {
			if s.events[i].LeaseToken != leaseToken {
				return false, nil
			}
			s.events[i].Status = status
			s.events[i].LeaseToken = ""
			s.outcomes[id] = status
			s.retryDelays[id] = retryDelay
			s.lastErr[id] = lastErr
			return true, nil
		}
	}
	return false, nil
}

type fakeTargetResolver struct {
	targets []model.GovernanceWebhookRecord
}

func (r *fakeTargetResolver) ListActiveByEventTypeAndTeam(_ context.Context, _ string, _ *uint64) ([]model.GovernanceWebhookRecord, error) {
	return r.targets, nil
}

type fakeDeliverer struct {
	mu       sync.Mutex
	outcomes map[uint64][]webhook.DeliverOnceOutcome
	calls    map[uint64][]string
}

func (f *fakeDeliverer) DeliverOnce(_ context.Context, target model.GovernanceWebhookRecord, _ model.GovernanceWebhookEvent, deliveryID string, _ *uint64) webhook.DeliverOnceOutcome {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = make(map[uint64][]string)
	}
	f.calls[target.ID] = append(f.calls[target.ID], deliveryID)
	list := f.outcomes[target.ID]
	if len(list) == 0 {
		return webhook.DeliverOnceOutcome{Succeeded: true}
	}
	out := list[0]
	f.outcomes[target.ID] = list[1:]
	return out
}

func TestRetryBackoffSchedule(t *testing.T) {
	want := []time.Duration{
		5 * time.Second,
		15 * time.Second,
		45 * time.Second,
		135 * time.Second,
		405 * time.Second,
		1215 * time.Second,
		time.Hour,
		time.Hour,
	}
	for i, exp := range want {
		if got := RetryBackoff(i + 1); got != exp {
			t.Fatalf("RetryBackoff(%d) = %v, want %v", i+1, got, exp)
		}
	}
}

func TestMarshalSanitizedIncidentPayload_AllowlistOnly(t *testing.T) {
	resID := uint64(42)
	actorID := uint64(9)
	now := time.Date(2026, 12, 11, 1, 2, 3, 0, time.UTC)

	raw, err := MarshalSanitizedIncidentPayload(IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentTriggered,
		OccurredAt:          now,
		ActorUserID:         &actorID,
		IncidentID:          101,
		IncidentKey:         "INC-000101",
		Title:               "OrdersDBDown\x00on orders-mysql-prod",
		Priority:            "p1",
		State:               "triggered",
		StateVersion:        1,
		TeamSlug:            "payments",
		EnvironmentSlug:     "production",
		ResourceID:          &resID,
		ResourceDisplayName: "Orders MySQL Primary",
	})
	if err != nil {
		t.Fatalf("MarshalSanitizedIncidentPayload: %v", err)
	}
	if strings.Contains(raw, "\x00") {
		t.Fatalf("payload retained control character: %q", raw)
	}
	var ev model.GovernanceWebhookEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatalf("unmarshal sanitized payload: %v", err)
	}
	for _, wantKey := range []string{"incidentId", "incidentKey", "title", "priority", "state", "stateVersion", "teamSlug", "environmentSlug", "resourceDisplayName", "consolePath"} {
		if _, ok := ev.Summary[wantKey]; !ok {
			t.Fatalf("missing allowlisted key %q in summary: %+v", wantKey, ev.Summary)
		}
	}
	for _, forbidden := range []string{"annotations", "description", "generatorURL", "email", "integrationKey"} {
		if _, ok := ev.Summary[forbidden]; ok {
			t.Fatalf("forbidden key %q leaked into summary: %+v", forbidden, ev.Summary)
		}
	}
}

func TestWorkerPerTargetRetryStalenessAndNilDeliverer(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	payload, err := MarshalSanitizedIncidentPayload(IncidentPayloadInput{
		EventType:    model.WebhookEventIncidentTriggered,
		OccurredAt:   now,
		IncidentID:   1,
		IncidentKey:  "INC-000001",
		Title:        "DBDown - Orders MySQL",
		Priority:     "p1",
		State:        "triggered",
		StateVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("nil deliverer stays strictly idle without marking delivered", func(t *testing.T) {
		store := newFakeOutboxStore(now, Event{
			ID: 1, EventUUID: NewEventUUID(), EventType: model.WebhookEventIncidentTriggered,
			PayloadJSON: payload, Status: "pending", MaxAttempts: 8, CreatedAt: now,
		})
		w := NewWorker(store, &fakeTargetResolver{}, nil, WorkerOptions{ReplicaID: "rep-1"})
		n, err := w.ProcessOnce(context.Background())
		if err != nil || n != 0 || store.events[0].Status != "pending" {
			t.Fatalf("nil deliverer should stay idle: n=%d err=%v status=%q", n, err, store.events[0].Status)
		}
	})

	t.Run("partial target failure retries ONLY failed target with same deterministic deliveryId", func(t *testing.T) {
		evUUID := NewEventUUID()
		store := newFakeOutboxStore(now, Event{
			ID: 2, EventUUID: evUUID, EventType: model.WebhookEventIncidentTriggered,
			AggregateID: 1, PayloadJSON: payload, Status: "pending", MaxAttempts: 4, CreatedAt: now,
		})
		store.incidentStates[1] = model.IncidentStatusTriggered
		targets := &fakeTargetResolver{targets: []model.GovernanceWebhookRecord{
			{GovernanceWebhook: model.GovernanceWebhook{ID: 10, PayloadFormat: model.WebhookPayloadFormatControlHub}},
			{GovernanceWebhook: model.GovernanceWebhook{ID: 20, PayloadFormat: model.WebhookPayloadFormatWeCom}},
		}}
		del := &fakeDeliverer{outcomes: map[uint64][]webhook.DeliverOnceOutcome{
			10: {{Succeeded: true}},
			20: {{Succeeded: false, Retryable: true, RetryAfter: 5 * time.Second, ErrorCode: "wecom_rate_limited"}, {Succeeded: true}},
		}}
		w := NewWorker(store, targets, del, WorkerOptions{ReplicaID: "rep-1"})

		// Tick 1: target 10 succeeds, target 20 is WeCom rate-limited -> row returns to pending.
		if n, err := w.ProcessOnce(context.Background()); err != nil || n != 1 {
			t.Fatalf("tick 1 = (%d, %v)", n, err)
		}
		if store.outcomes[2] != "pending" || store.retryDelays[2] != 5*time.Second {
			t.Fatalf("after tick 1: outcome=%q delay=%v", store.outcomes[2], store.retryDelays[2])
		}

		// Tick 2 after 6s: target 10 is NOT re-sent; target 20 receives identical deterministic deliveryID and succeeds!
		store.now = now.Add(6 * time.Second)
		if n, err := w.ProcessOnce(context.Background()); err != nil || n != 1 {
			t.Fatalf("tick 2 = (%d, %v)", n, err)
		}
		if store.outcomes[2] != "delivered" {
			t.Fatalf("after tick 2: outcome=%q, want delivered", store.outcomes[2])
		}
		if len(del.calls[10]) != 1 {
			t.Fatalf("target 10 called %d times, want 1 (must not duplicate-page)", len(del.calls[10]))
		}
		if len(del.calls[20]) != 2 || del.calls[20][0] != del.calls[20][1] {
			t.Fatalf("target 20 delivery IDs = %v, want 2 identical deterministic IDs", del.calls[20])
		}
	})

	t.Run("stale incident.triggered for already-resolved incident is marked superseded", func(t *testing.T) {
		store := newFakeOutboxStore(now, Event{
			ID: 3, EventUUID: NewEventUUID(), EventType: model.WebhookEventIncidentTriggered,
			AggregateID: 99, PayloadJSON: payload, Status: "pending", MaxAttempts: 8, CreatedAt: now,
		})
		store.incidentStates[99] = model.IncidentStatusResolved
		del := &fakeDeliverer{}
		w := NewWorker(store, &fakeTargetResolver{targets: []model.GovernanceWebhookRecord{
			{GovernanceWebhook: model.GovernanceWebhook{ID: 10}},
		}}, del, WorkerOptions{ReplicaID: "rep-1"})

		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if store.outcomes[3] != "superseded" || len(del.calls[10]) != 0 {
			t.Fatalf("expected superseded with 0 sends, got outcome=%q calls=%v", store.outcomes[3], del.calls)
		}
	})

	t.Run("poison row hitting max_attempts reaches dead_letter", func(t *testing.T) {
		store := newFakeOutboxStore(now, Event{
			ID: 4, EventUUID: NewEventUUID(), EventType: model.WebhookEventIncidentTriggered,
			AggregateID: 1, PayloadJSON: payload, Status: "pending", Attempts: 1, MaxAttempts: 2, CreatedAt: now,
		})
		store.incidentStates[1] = model.IncidentStatusTriggered
		del := &fakeDeliverer{outcomes: map[uint64][]webhook.DeliverOnceOutcome{
			10: {{Succeeded: false, Retryable: true, ErrorCode: "http_500"}},
		}}
		w := NewWorker(store, &fakeTargetResolver{targets: []model.GovernanceWebhookRecord{
			{GovernanceWebhook: model.GovernanceWebhook{ID: 10}},
		}}, del, WorkerOptions{ReplicaID: "rep-1"})

		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if store.outcomes[4] != "dead_letter" {
			t.Fatalf("outcome = %q, want dead_letter", store.outcomes[4])
		}
	})

	t.Run("permanently rejected target is never re-sent when sibling target retries", func(t *testing.T) {
		evUUID := NewEventUUID()
		store := newFakeOutboxStore(now, Event{
			ID: 5, EventUUID: evUUID, EventType: model.WebhookEventIncidentTriggered,
			AggregateID: 1, PayloadJSON: payload, Status: "pending", MaxAttempts: 4, CreatedAt: now,
		})
		store.incidentStates[1] = model.IncidentStatusTriggered
		targets := &fakeTargetResolver{targets: []model.GovernanceWebhookRecord{
			{GovernanceWebhook: model.GovernanceWebhook{ID: 100}},
			{GovernanceWebhook: model.GovernanceWebhook{ID: 200}},
		}}
		code400 := 400
		del := &fakeDeliverer{outcomes: map[uint64][]webhook.DeliverOnceOutcome{
			100: {{Succeeded: false, Retryable: false, HTTPStatus: &code400, ErrorCode: "http_400"}},
			200: {{Succeeded: false, Retryable: true, RetryAfter: 2 * time.Second, ErrorCode: "http_503"}, {Succeeded: true}},
		}}
		w := NewWorker(store, targets, del, WorkerOptions{ReplicaID: "rep-1"})

		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if store.targetDeliveries[5][100].Status != "rejected" {
			t.Fatalf("target 100 status = %q, want rejected", store.targetDeliveries[5][100].Status)
		}
		if store.outcomes[5] != "pending" {
			t.Fatalf("after tick 1 outcome = %q, want pending", store.outcomes[5])
		}

		store.now = now.Add(5 * time.Second)
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(del.calls[100]) != 1 {
			t.Fatalf("permanently rejected target 100 called %d times, want 1", len(del.calls[100]))
		}
		if len(del.calls[200]) != 2 {
			t.Fatalf("retryable target 200 called %d times, want 2", len(del.calls[200]))
		}
		if store.outcomes[5] != "dead_letter" {
			t.Fatalf("after tick 2 outcome = %q, want dead_letter (partial permanent rejection)", store.outcomes[5])
		}
	})

	t.Run("fenced RecordTargetOutcome aborts stale lease writer", func(t *testing.T) {
		evUUID := NewEventUUID()
		store := newFakeOutboxStore(now, Event{
			ID: 6, EventUUID: evUUID, EventType: model.WebhookEventIncidentTriggered,
			AggregateID: 1, PayloadJSON: payload, Status: "pending", MaxAttempts: 4, CreatedAt: now,
		})
		store.incidentStates[1] = model.IncidentStatusTriggered
		targets := &fakeTargetResolver{targets: []model.GovernanceWebhookRecord{
			{GovernanceWebhook: model.GovernanceWebhook{ID: 300}},
		}}
		staleDeliverer := &leaseStealingDeliverer{
			steal: func() {
				store.mu.Lock()
				store.events[0].LeaseToken = "stolen-by-replica-2"
				store.mu.Unlock()
			},
		}
		w := NewWorker(store, targets, staleDeliverer, WorkerOptions{ReplicaID: "rep-1"})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if store.targetDeliveries[6][300].Status != "pending" {
			t.Fatalf("stolen lease mutated delivery status to %q, want pending", store.targetDeliveries[6][300].Status)
		}
		if store.outcomes[6] != "" {
			t.Fatalf("stolen lease finalized row as %q, want unchanged", store.outcomes[6])
		}
	})
}

type leaseStealingDeliverer struct {
	steal func()
}

func (d *leaseStealingDeliverer) DeliverOnce(_ context.Context, _ model.GovernanceWebhookRecord, _ model.GovernanceWebhookEvent, _ string, _ *uint64) webhook.DeliverOnceOutcome {
	d.steal()
	return webhook.DeliverOnceOutcome{Succeeded: true}
}
