// Package outbox delivers transactional operational events from ops_event_outbox
// across multiple HA replicas using a single indexed claimable_at column,
// FOR UPDATE SKIP LOCKED claims, random fencing lease tokens, per-target
// ops_event_deliveries tracking, deterministic delivery IDs, staleness checks,
// and strictly allowlisted incident payloads.
package outbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

const (
	DefaultPollInterval      = 2 * time.Second
	DefaultLeaseTTL          = 30 * time.Second
	DefaultBatchSize         = 5
	DefaultMaxAttempts       = 8
	DefaultMaxEventAge       = 24 * time.Hour
	DefaultDrainTimeout      = 5 * time.Second
	DefaultRateLimitPruneInt = 10 * time.Minute
	DefaultRateLimitTTL      = 15 * time.Minute
	maxRetryBackoff          = time.Hour
	maxOutboxErrorLen        = 500
	maxOutboxTitleRunes      = 160
)

// Event represents one lease-claimed row from ops_event_outbox.
type Event struct {
	ID               uint64
	EventUUID        string
	EventType        string
	AggregateType    string
	AggregateID      uint64
	AggregateVersion uint64
	DedupeKey        string
	TeamID           *uint64
	PayloadJSON      string
	Status           string
	Attempts         int
	MaxAttempts      int
	LeaseToken       string
	CreatedAt        time.Time
	DBNow            time.Time
}

// TargetDeliveryStatus tracks one webhook target's delivery state for an outbox row.
type TargetDeliveryStatus struct {
	WebhookID     uint64
	DeliveryID    string
	Status        string
	Attempts      int
	NextAttemptAt time.Time
}

// Store is the narrow consumer-owned persistence contract for ops_event_outbox
// and per-target ops_event_deliveries. All time comparisons use DB NOW(6).
type Store interface {
	ClaimDue(ctx context.Context, replicaID string, leaseTTL time.Duration, limit int) ([]Event, error)
	GetIncidentState(ctx context.Context, incidentID uint64) (status string, version uint64, exists bool, err error)
	EnsureTargetDeliveries(ctx context.Context, outboxID uint64, eventUUID string, webhookIDs []uint64) (map[uint64]TargetDeliveryStatus, error)
	RecordTargetOutcome(ctx context.Context, outboxID uint64, leaseToken string, webhookID uint64, status string, httpStatus *int, lastErr string, retryDelay time.Duration) (bool, error)
	CompleteWithFence(ctx context.Context, id uint64, leaseToken string, status string, retryDelay time.Duration, lastErr string) (bool, error)
}

// PreferredWebhookResolver is an optional extension implemented by TargetResolver
// stores to include an explicitly configured active escalation/fallback webhook
// scoped to the event's owning team (or global).
type PreferredWebhookResolver interface {
	GetActiveByIDForTeam(ctx context.Context, webhookID uint64, teamID *uint64) (*model.GovernanceWebhookRecord, error)
}

// TargetResolver resolves active subscribed governance webhooks matching an
// event type and optional team scope (ADR-3).
type TargetResolver interface {
	ListActiveByEventTypeAndTeam(ctx context.Context, eventType string, teamID *uint64) ([]model.GovernanceWebhookRecord, error)
}

// Deliverer synchronously sends one single-attempt delivery to a single webhook target.
type Deliverer interface {
	DeliverOnce(ctx context.Context, target model.GovernanceWebhookRecord, ev model.GovernanceWebhookEvent, deliveryID string, outboxEventID *uint64) webhook.DeliverOnceOutcome
}

// WorkerOptions configures the durable outbox background worker.
type WorkerOptions struct {
	ReplicaID       string
	PollInterval    time.Duration
	LeaseTTL        time.Duration
	BatchSize       int
	MaxEventAge     time.Duration
	RateLimitPruner func(ctx context.Context, cutoff time.Time) error
	PruneInterval   time.Duration
	RateLimitMaxAge time.Duration
}

// Worker polls ops_event_outbox and delivers due or lease-expired events.
// When deliverer or targets is nil, the worker stays strictly idle so rows
// accumulate visibly rather than being silently marked delivered.
type Worker struct {
	store           Store
	targets         TargetResolver
	deliverer       Deliverer
	replicaID       string
	pollInterval    time.Duration
	leaseTTL        time.Duration
	batchSize       int
	maxEventAge     time.Duration
	rateLimitPruner func(ctx context.Context, cutoff time.Time) error
	pruneInterval   time.Duration
	rateLimitMaxAge time.Duration

	mu      sync.Mutex
	started bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	closed  atomic.Bool
}

// NewWorker constructs a durable outbox worker. Call Start to run its
// background polling loop, or call ProcessOnce directly in deterministic tests.
func NewWorker(store Store, targets TargetResolver, deliverer Deliverer, opts WorkerOptions) *Worker {
	replicaID := strings.TrimSpace(opts.ReplicaID)
	if replicaID == "" {
		replicaID = "outbox-worker"
	}
	if len(replicaID) > 128 {
		replicaID = replicaID[:128]
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	leaseTTL := opts.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 || batchSize > 100 {
		batchSize = DefaultBatchSize
	}
	maxAge := opts.MaxEventAge
	if maxAge <= 0 {
		maxAge = DefaultMaxEventAge
	}
	pruneInterval := opts.PruneInterval
	if pruneInterval <= 0 {
		pruneInterval = DefaultRateLimitPruneInt
	}
	rlMaxAge := opts.RateLimitMaxAge
	if rlMaxAge <= 0 {
		rlMaxAge = DefaultRateLimitTTL
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Worker{
		store:           store,
		targets:         targets,
		deliverer:       deliverer,
		replicaID:       replicaID,
		pollInterval:    pollInterval,
		leaseTTL:        leaseTTL,
		batchSize:       batchSize,
		maxEventAge:     maxAge,
		rateLimitPruner: opts.RateLimitPruner,
		pruneInterval:   pruneInterval,
		rateLimitMaxAge: rlMaxAge,
		ctx:             ctx,
		cancel:          cancel,
	}
}

// Start launches the background poll loop once. Safe to call multiple times.
func (w *Worker) Start() {
	if w == nil || w.closed.Load() {
		return
	}
	w.mu.Lock()
	if w.started || w.closed.Load() {
		w.mu.Unlock()
		return
	}
	w.started = true
	w.wg.Add(1)
	w.mu.Unlock()

	go w.loop()
}

// Close stops the background poll loop and waits cleanly for in-flight ticks.
// serverboot.Parts.Close MUST call this BEFORE closing WebhookDispatcher or DB.
func (w *Worker) Close() {
	if w == nil || !w.closed.CompareAndSwap(false, true) {
		return
	}
	w.cancel()

	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(DefaultDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (w *Worker) loop() {
	defer w.wg.Done()
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	var pruneCh <-chan time.Time
	var pruneTicker *time.Ticker
	if w.rateLimitPruner != nil {
		pruneTicker = time.NewTicker(w.pruneInterval)
		defer pruneTicker.Stop()
		pruneCh = pruneTicker.C
	}

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			tickCtx, cancel := context.WithTimeout(w.ctx, w.leaseTTL)
			_, _ = w.ProcessOnce(tickCtx)
			cancel()
		case <-pruneCh:
			pruneCtx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
			_ = w.rateLimitPruner(pruneCtx, time.Now().UTC().Add(-w.rateLimitMaxAge))
			cancel()
		}
	}
}

// ProcessOnce claims one bounded batch of due or lease-expired outbox events,
// checks staleness/TTL, fans out per target with deterministic delivery IDs,
// and finalizes each row using its fencing lease_token.
// Stays strictly idle if deliverer or targets is nil ([W1-P0-19]).
func (w *Worker) ProcessOnce(ctx context.Context) (int, error) {
	if w == nil || w.store == nil || w.deliverer == nil || w.targets == nil {
		return 0, nil
	}
	claimed, err := w.store.ClaimDue(ctx, w.replicaID, w.leaseTTL, w.batchSize)
	if err != nil {
		return 0, err
	}
	if len(claimed) == 0 {
		return 0, nil
	}

	// Process claimed rows with bounded concurrency so every claimed row finishes
	// well within the 30s lease without starving later rows into burning attempts.
	// Rows sharing the same non-zero aggregate_id stay serialized (ClaimDue already
	// selects at most one due row per aggregate).
	if len(claimed) == 1 {
		if ctx.Err() != nil {
			return 0, nil
		}
		w.processClaimedEvent(ctx, claimed[0])
		return 1, nil
	}

	var (
		processed atomic.Int64
		wg        sync.WaitGroup
	)
	sem := make(chan struct{}, min(len(claimed), DefaultBatchSize))
	for _, row := range claimed {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		processed.Add(1)
		go func(ev Event) {
			defer wg.Done()
			defer func() { <-sem }()
			w.processClaimedEvent(ctx, ev)
		}(row)
	}
	wg.Wait()
	return int(processed.Load()), nil
}

func (w *Worker) processClaimedEvent(ctx context.Context, row Event) {
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()

	// Dead-letter rows older than MaxEventAge (24h) or exceeding max attempts on poison recovery.
	nowRef := row.DBNow
	if nowRef.IsZero() {
		nowRef = time.Now().UTC()
	}
	if !row.CreatedAt.IsZero() && nowRef.Sub(row.CreatedAt) > w.maxEventAge {
		_, _ = w.store.CompleteWithFence(finishCtx, row.ID, row.LeaseToken, "dead_letter", 0, "outbox_event_expired_24h")
		return
	}

	ev, parseErr := decodeOutboxWebhookEvent(row)
	if parseErr != nil {
		_, _ = w.store.CompleteWithFence(finishCtx, row.ID, row.LeaseToken, "dead_letter", 0, truncateOutboxError("invalid_payload: "+parseErr.Error()))
		return
	}

	// Send-time incident staleness check ([W1-P0-16], [W1-P0-11]): avoid paging stale
	// triggered/escalated incident events, strictly gated by aggregate_type == incident.
	if (row.AggregateType == "" || row.AggregateType == "incident") && row.AggregateID > 0 && strings.HasPrefix(row.EventType, "incident.") {
		curStatus, _, exists, stErr := w.store.GetIncidentState(ctx, row.AggregateID)
		if stErr == nil && (!exists || isSupersededIncidentEvent(row.EventType, curStatus)) {
			_, _ = w.store.CompleteWithFence(finishCtx, row.ID, row.LeaseToken, "superseded", 0, "")
			return
		}
	}

	targets, err := w.targets.ListActiveByEventTypeAndTeam(ctx, ev.EventType, row.TeamID)
	if err != nil {
		w.scheduleRetryOrDeadLetter(finishCtx, row, RetryBackoff(row.Attempts), "target_lookup_failed: "+err.Error())
		return
	}
	if prefID := extractPreferredWebhookID(ev.Summary); prefID > 0 {
		if lookup, ok := w.targets.(PreferredWebhookResolver); ok {
			already := false
			for _, t := range targets {
				if t.ID == prefID {
					already = true
					break
				}
			}
			if !already {
				if extra, lookupErr := lookup.GetActiveByIDForTeam(ctx, prefID, row.TeamID); lookupErr == nil && extra != nil {
					targets = append(targets, *extra)
				}
			}
		}
	}
	if len(targets) == 0 {
		_, _ = w.store.CompleteWithFence(finishCtx, row.ID, row.LeaseToken, "delivered", 0, "")
		return
	}

	webhookIDs := make([]uint64, len(targets))
	for i, t := range targets {
		webhookIDs[i] = t.ID
	}
	deliveryStates, err := w.store.EnsureTargetDeliveries(ctx, row.ID, row.EventUUID, webhookIDs)
	if err != nil {
		w.scheduleRetryOrDeadLetter(finishCtx, row, RetryBackoff(row.Attempts), "delivery_track_failed: "+err.Error())
		return
	}

	outboxID := row.ID
	var (
		pendingRetryable int
		permanentFailed  int
		minRetryDelay    time.Duration
		lastErrCode      string
	)

	for _, target := range targets {
		st, hasState := deliveryStates[target.ID]
		if hasState && (st.Status == "succeeded" || st.Status == "superseded") {
			continue
		}
		if hasState && st.Status == "rejected" {
			// Permanently rejected target: never re-send on retries of other targets.
			permanentFailed++
			continue
		}
		if hasState && st.Status == "failed" && !st.NextAttemptAt.IsZero() && st.NextAttemptAt.After(nowRef) {
			wait := st.NextAttemptAt.Sub(nowRef)
			pendingRetryable++
			if minRetryDelay == 0 || wait < minRetryDelay {
				minRetryDelay = wait
			}
			continue
		}

		deliveryID := DeterministicDeliveryID(row.EventUUID, target.ID)
		if hasState && st.DeliveryID != "" {
			deliveryID = st.DeliveryID
		}

		sendCtx, sendCancel := context.WithTimeout(ctx, 8*time.Second)
		outcome := w.deliverer.DeliverOnce(sendCtx, target, ev, deliveryID, &outboxID)
		sendCancel()

		if outcome.Succeeded {
			applied, _ := w.store.RecordTargetOutcome(finishCtx, row.ID, row.LeaseToken, target.ID, "succeeded", outcome.HTTPStatus, "", 0)
			if !applied {
				// Lease stolen by another replica; abort finalizing this row.
				return
			}
			continue
		}

		lastErrCode = outcome.ErrorCode
		if outcome.Retryable {
			delay := outcome.RetryAfter
			if delay <= 0 {
				delay = RetryBackoff(row.Attempts)
			}
			applied, _ := w.store.RecordTargetOutcome(finishCtx, row.ID, row.LeaseToken, target.ID, "failed", outcome.HTTPStatus, outcome.ErrorCode, delay)
			if !applied {
				return
			}
			pendingRetryable++
			if minRetryDelay == 0 || delay < minRetryDelay {
				minRetryDelay = delay
			}
		} else {
			applied, _ := w.store.RecordTargetOutcome(finishCtx, row.ID, row.LeaseToken, target.ID, "rejected", outcome.HTTPStatus, outcome.ErrorCode, 0)
			if !applied {
				return
			}
			permanentFailed++
		}
	}

	switch {
	case pendingRetryable == 0 && permanentFailed == 0:
		_, _ = w.store.CompleteWithFence(finishCtx, row.ID, row.LeaseToken, "delivered", 0, "")
	case pendingRetryable > 0:
		delay := minRetryDelay
		if delay <= 0 {
			delay = RetryBackoff(row.Attempts)
		}
		w.scheduleRetryOrDeadLetter(finishCtx, row, delay, lastErrCode)
	default:
		_, _ = w.store.CompleteWithFence(finishCtx, row.ID, row.LeaseToken, "dead_letter", 0, truncateOutboxError(lastErrCode))
	}
}

func (w *Worker) scheduleRetryOrDeadLetter(ctx context.Context, row Event, delay time.Duration, errMsg string) {
	maxAttempts := row.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if row.Attempts >= maxAttempts {
		_, _ = w.store.CompleteWithFence(ctx, row.ID, row.LeaseToken, "dead_letter", 0, truncateOutboxError(errMsg))
		return
	}
	if delay < time.Second {
		delay = time.Second
	}
	_, _ = w.store.CompleteWithFence(ctx, row.ID, row.LeaseToken, "pending", delay, truncateOutboxError(errMsg))
}

func isSupersededIncidentEvent(eventType, currentStatus string) bool {
	switch eventType {
	case model.WebhookEventIncidentTriggered:
		return currentStatus == model.IncidentStatusResolved
	case model.WebhookEventIncidentEscalated:
		return currentStatus == model.IncidentStatusAcknowledged ||
			currentStatus == model.IncidentStatusMitigated ||
			currentStatus == model.IncidentStatusResolved
	default:
		return false
	}
}

// DeterministicDeliveryID computes the stable idempotent X-ControlHub-Delivery-Id
// across retries for one (eventUUID, webhookID) pair: "whd_" + hex(sha256(eventUUID || ":" || webhookID))[:60].
func DeterministicDeliveryID(eventUUID string, webhookID uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", eventUUID, webhookID)))
	return "whd_" + hex.EncodeToString(sum[:])[:60]
}

// NewEventUUID generates a random RFC 4122 UUIDv4 string for ops_event_outbox.event_uuid.
func NewEventUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewLeaseToken generates a 32-char lowercase hex random fencing token.
func NewLeaseToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// RetryBackoff returns the deterministic exponential retry delay after attempts
// failed claims: 5s, 15s, 45s, 135s, 405s, 1215s, capped at 1h ([W1-P0-16]).
func RetryBackoff(attempts int) time.Duration {
	if attempts <= 1 {
		return 5 * time.Second
	}
	delay := 5 * time.Second
	for i := 1; i < attempts; i++ {
		if delay >= maxRetryBackoff/3 {
			return maxRetryBackoff
		}
		delay *= 3
	}
	if delay > maxRetryBackoff {
		return maxRetryBackoff
	}
	return delay
}

// IncidentPayloadInput supplies strictly allowlisted non-secret fields serialized
// into ops_event_outbox.payload_json ([W1-P0-18]).
// NEVER include raw alert annotations, descriptions, raw label values,
// generatorURL, actor emails, or integration IDs/keys.
type IncidentPayloadInput struct {
	EventType           string
	OccurredAt          time.Time
	ActorUserID         *uint64
	IncidentID          uint64
	IncidentKey         string
	Title               string
	Priority            string
	State               string
	StateVersion        uint64
	TeamSlug            string
	EnvironmentSlug     string
	ResourceID          *uint64
	ResourceDisplayName string
	// Optional allowlisted escalation fields (never emails or alert annotations).
	StepOrder          uint32
	RepeatIteration    uint32
	TargetUserIDs      []uint64
	TargetUsernames    []string
	FallbackUsed       bool
	PreferredWebhookID *uint64
}

// MarshalSanitizedIncidentPayload builds an allowlist-only JSON payload for
// ops_event_outbox.payload_json carrying only incident ID/key, truncated title,
// priority, state, stateVersion, teamSlug, environmentSlug, resourceDisplayName,
// consolePath (/incidents/<id>), and optional escalation step/target IDs/names.
func MarshalSanitizedIncidentPayload(in IncidentPayloadInput) (string, error) {
	if !model.IsSupportedGovernanceWebhookEvent(in.EventType) {
		return "", fmt.Errorf("unsupported outbox event type %q", in.EventType)
	}
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}

	summary := map[string]any{
		"incidentId":   in.IncidentID,
		"incidentKey":  sanitizeBoundedText(in.IncidentKey, 32),
		"title":        sanitizeBoundedText(in.Title, maxOutboxTitleRunes),
		"priority":     strings.ToUpper(sanitizeBoundedText(in.Priority, 8)),
		"state":        sanitizeBoundedText(in.State, 32),
		"stateVersion": in.StateVersion,
		"consolePath":  fmt.Sprintf("/incidents/%d", in.IncidentID),
	}
	if in.TeamSlug != "" {
		summary["teamSlug"] = sanitizeBoundedText(in.TeamSlug, 64)
	}
	if in.EnvironmentSlug != "" {
		summary["environmentSlug"] = sanitizeBoundedText(in.EnvironmentSlug, 64)
	}
	if in.ResourceDisplayName != "" {
		summary["resourceDisplayName"] = sanitizeBoundedText(in.ResourceDisplayName, 120)
	}
	if in.StepOrder > 0 {
		summary["stepOrder"] = in.StepOrder
		summary["repeatIteration"] = in.RepeatIteration
	}
	if len(in.TargetUserIDs) > 0 {
		summary["targetUserIds"] = in.TargetUserIDs
	}
	if len(in.TargetUsernames) > 0 {
		cleanNames := make([]string, 0, len(in.TargetUsernames))
		for _, n := range in.TargetUsernames {
			// Strip anything resembling an email address just in case a display name holds one.
			if strings.Contains(n, "@") {
				continue
			}
			if cleaned := sanitizeBoundedText(n, 80); cleaned != "" {
				cleanNames = append(cleanNames, cleaned)
			}
		}
		if len(cleanNames) > 0 {
			summary["targetUsernames"] = cleanNames
		}
	}
	if in.FallbackUsed {
		summary["fallbackUsed"] = true
	}
	if in.PreferredWebhookID != nil && *in.PreferredWebhookID > 0 {
		summary["preferredWebhookId"] = *in.PreferredWebhookID
	}

	ev := model.GovernanceWebhookEvent{
		EventType:        in.EventType,
		OccurredAt:       occurredAt,
		ActorUserID:      in.ActorUserID,
		TargetResourceID: in.ResourceID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized outbox payload: %w", err)
	}
	return string(raw), nil
}

// GovernancePayloadInput supplies strictly allowlisted non-secret metadata for
// change_request, runbook_execution, and governance_window outbox events.
// NEVER place raw request payloads, runbook params, secrets, or emails in Summary.
type GovernancePayloadInput struct {
	EventType        string
	OccurredAt       time.Time
	ActorUserID      *uint64
	TargetResourceID *uint64
	EntityType       string
	EntityID         uint64
	EntityKey        string
	Title            string
	Status           string
	RiskLevel        string
	WindowKind       string
	FreezeOverride   bool
	ConsolePath      string
}

// MarshalSanitizedGovernancePayload builds an allowlist-only JSON payload for
// change.*, runbook.*, and governance_window.* outbox events.
func MarshalSanitizedGovernancePayload(in GovernancePayloadInput) (string, error) {
	if !model.IsSupportedGovernanceWebhookEvent(in.EventType) {
		return "", fmt.Errorf("unsupported outbox event type %q", in.EventType)
	}
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	summary := map[string]any{
		"entityType": sanitizeBoundedText(in.EntityType, 32),
		"entityId":   in.EntityID,
	}
	if in.EntityKey != "" {
		summary["entityKey"] = sanitizeBoundedText(in.EntityKey, 64)
	}
	if in.Title != "" {
		summary["title"] = sanitizeBoundedText(in.Title, maxOutboxTitleRunes)
	}
	if in.Status != "" {
		summary["status"] = sanitizeBoundedText(in.Status, 32)
	}
	if in.RiskLevel != "" {
		summary["riskLevel"] = sanitizeBoundedText(in.RiskLevel, 16)
	}
	if in.WindowKind != "" {
		summary["windowKind"] = sanitizeBoundedText(in.WindowKind, 32)
	}
	if in.FreezeOverride {
		summary["freezeOverride"] = true
	}
	if in.ConsolePath != "" {
		summary["consolePath"] = sanitizeBoundedText(in.ConsolePath, 128)
	}
	ev := model.GovernanceWebhookEvent{
		EventType:        in.EventType,
		OccurredAt:       occurredAt,
		ActorUserID:      in.ActorUserID,
		TargetResourceID: in.TargetResourceID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized governance outbox payload: %w", err)
	}
	return string(raw), nil
}

func extractPreferredWebhookID(summary map[string]any) uint64 {
	if len(summary) == 0 {
		return 0
	}
	raw, ok := summary["preferredWebhookId"]
	if !ok {
		return 0
	}
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return uint64(v)
		}
	case uint64:
		return v
	case int64:
		if v > 0 {
			return uint64(v)
		}
	case int:
		if v > 0 {
			return uint64(v)
		}
	}
	return 0
}

func decodeOutboxWebhookEvent(row Event) (model.GovernanceWebhookEvent, error) {
	var ev model.GovernanceWebhookEvent
	if err := json.Unmarshal([]byte(row.PayloadJSON), &ev); err != nil {
		return model.GovernanceWebhookEvent{}, err
	}
	if ev.EventType == "" {
		ev.EventType = row.EventType
	}
	if !model.IsSupportedGovernanceWebhookEvent(ev.EventType) {
		return model.GovernanceWebhookEvent{}, errors.New("unsupported outbox event type")
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = row.CreatedAt.UTC()
	}
	return ev, nil
}

func sanitizeBoundedText(raw string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func truncateOutboxError(s string) string {
	s = sanitizeBoundedText(s, maxOutboxErrorLen)
	if len(s) <= maxOutboxErrorLen {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxOutboxErrorLen {
			break
		}
		cut = i
	}
	if !utf8.ValidString(s[:cut]) {
		return s[:maxOutboxErrorLen]
	}
	return s[:cut]
}
