package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	DefaultQueueCapacity = 256
	DefaultWorkerCount   = 4
	DefaultAttemptTime   = 5 * time.Second
	DefaultDrainTimeout  = 3 * time.Second
	webhookUserAgent     = "ControlHub-Webhook/0.7.0"
)

// TargetStore resolves active webhooks subscribed to an event type and records
// delivery metadata after each dispatch attempt.
type TargetStore interface {
	ListActiveByEventType(ctx context.Context, eventType string) ([]model.GovernanceWebhookRecord, error)
	UpdateDeliveryStatus(ctx context.Context, id uint64, deliveredAt time.Time, status string, httpCode *int) error
}

// DispatcherOptions configures the bounded asynchronous webhook dispatcher.
type DispatcherOptions struct {
	QueueCapacity int
	WorkerCount   int
	AttemptTime   time.Duration
	Backoffs      []time.Duration
	AllowPrivate  bool
	HTTPClient    *http.Client
	Now           func() time.Time
}

type deliveryEnvelope struct {
	DeliveryID       string         `json:"deliveryId"`
	EventType        string         `json:"eventType"`
	OccurredAt       string         `json:"occurredAt"`
	ActorUserID      *uint64        `json:"actorUserId,omitempty"`
	TargetResourceID *uint64        `json:"targetResourceId,omitempty"`
	Summary          map[string]any `json:"summary,omitempty"`
}

// Dispatcher asynchronously fans out governance events to matching active
// webhooks using a fixed worker pool and bounded queue. Emit never blocks.
type Dispatcher struct {
	store        TargetStore
	cipher       *SecretCipher
	httpClient   *http.Client
	allowPrivate bool
	backoffs     []time.Duration
	now          func() time.Time

	queue  chan model.GovernanceWebhookEvent
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closed    atomic.Bool
	dropped   atomic.Int64
	delivered atomic.Int64
	failed    atomic.Int64
}

// NewDispatcher starts a bounded background worker pool for outbound webhooks.
func NewDispatcher(store TargetStore, cipher *SecretCipher, opts DispatcherOptions) *Dispatcher {
	qCap := opts.QueueCapacity
	if qCap <= 0 {
		qCap = DefaultQueueCapacity
	}
	workers := opts.WorkerCount
	if workers <= 0 {
		workers = DefaultWorkerCount
	}
	attemptTime := opts.AttemptTime
	if attemptTime <= 0 {
		attemptTime = DefaultAttemptTime
	}
	backoffs := opts.Backoffs
	if len(backoffs) == 0 {
		backoffs = []time.Duration{500 * time.Millisecond, 2 * time.Second}
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = NewSafeHTTPClient(attemptTime, opts.AllowPrivate)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		store:        store,
		cipher:       cipher,
		httpClient:   httpClient,
		allowPrivate: opts.AllowPrivate,
		backoffs:     backoffs,
		now:          nowFn,
		queue:        make(chan model.GovernanceWebhookEvent, qCap),
		ctx:          ctx,
		cancel:       cancel,
	}
	for range workers {
		d.wg.Add(1)
		go d.worker()
	}
	return d
}

// Emit enqueues one governance event for asynchronous delivery without blocking
// the caller. When the queue is full or the dispatcher is closing, the event is
// dropped and the bounded drop counter is incremented.
func (d *Dispatcher) Emit(ev model.GovernanceWebhookEvent) {
	if d == nil || d.closed.Load() {
		return
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = d.now().UTC()
	}
	select {
	case d.queue <- ev:
	default:
		d.dropped.Add(1)
	}
}

// Close stops accepting new events and waits up to DefaultDrainTimeout for
// active workers to drain queued deliveries.
func (d *Dispatcher) Close() {
	if d == nil || !d.closed.CompareAndSwap(false, true) {
		return
	}
	close(d.queue)

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(DefaultDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		d.cancel()
		<-done
	}
}

// DroppedCount returns the number of events dropped due to queue saturation.
func (d *Dispatcher) DroppedCount() int64 {
	if d == nil {
		return 0
	}
	return d.dropped.Load()
}

// DeliveredCount returns the number of successful webhook deliveries.
func (d *Dispatcher) DeliveredCount() int64 {
	if d == nil {
		return 0
	}
	return d.delivered.Load()
}

// FailedCount returns the number of webhook deliveries that failed after retries.
func (d *Dispatcher) FailedCount() int64 {
	if d == nil {
		return 0
	}
	return d.failed.Load()
}

// DeliverTest sends a single synchronous webhook.test ping and reports the
// structured result without exposing secret material.
func (d *Dispatcher) DeliverTest(ctx context.Context, webhookID uint64, targetURL, signingSecret string, actorUserID uint64) model.GovernanceWebhookTestResult {
	deliveryID := newDeliveryID()
	start := d.now()
	ev := model.GovernanceWebhookEvent{
		EventType:   model.WebhookEventTestPing,
		OccurredAt:  start.UTC(),
		ActorUserID: &actorUserID,
		Summary: map[string]any{
			"webhookId": webhookID,
			"test":      true,
		},
	}

	statusCode, errCode := d.sendOnce(ctx, targetURL, signingSecret, deliveryID, ev)
	latencyMs := d.now().Sub(start).Milliseconds()
	if latencyMs < 0 {
		latencyMs = 0
	}
	delivered := errCode == ""
	statusLabel := "failed"
	if delivered {
		statusLabel = "succeeded"
	}
	if d.store != nil {
		_ = d.store.UpdateDeliveryStatus(ctx, webhookID, d.now().UTC(), statusLabel, statusCode)
	}
	return model.GovernanceWebhookTestResult{
		Delivered:  delivered,
		HTTPStatus: statusCode,
		LatencyMs:  latencyMs,
		ErrorCode:  errCode,
		DeliveryID: deliveryID,
	}
}

func (d *Dispatcher) worker() {
	defer d.wg.Done()
	for ev := range d.queue {
		d.processEvent(ev)
	}
}

func (d *Dispatcher) processEvent(ev model.GovernanceWebhookEvent) {
	if d.store == nil || d.cipher == nil {
		return
	}
	lookupCtx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	targets, err := d.store.ListActiveByEventType(lookupCtx, ev.EventType)
	cancel()
	if err != nil || len(targets) == 0 {
		return
	}

	for _, target := range targets {
		secret, err := d.cipher.Decrypt(target.SigningSecretCiphertext)
		if err != nil {
			d.failed.Add(1)
			continue
		}
		deliveryID := newDeliveryID()
		var lastCode *int
		var delivered bool

		maxAttempts := 1 + len(d.backoffs)
		for attempt := 0; attempt < maxAttempts; attempt++ {
			if attempt > 0 {
				wait := d.backoffs[attempt-1]
				timer := time.NewTimer(wait)
				select {
				case <-d.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			code, errCode := d.sendOnce(d.ctx, target.URL, secret, deliveryID, ev)
			lastCode = code
			if errCode == "" {
				delivered = true
				break
			}
			// Never retry SSRF blocks or permanent 4xx client rejections (except 408/429).
			if errCode == "webhook_url_forbidden" {
				break
			}
			if code != nil && *code >= 400 && *code < 500 && *code != http.StatusRequestTimeout && *code != http.StatusTooManyRequests {
				break
			}
		}

		statusLabel := "failed"
		if delivered {
			statusLabel = "succeeded"
			d.delivered.Add(1)
		} else {
			d.failed.Add(1)
		}
		updateCtx, updateCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = d.store.UpdateDeliveryStatus(updateCtx, target.ID, d.now().UTC(), statusLabel, lastCode)
		updateCancel()
	}
}

func (d *Dispatcher) sendOnce(ctx context.Context, targetURL, signingSecret, deliveryID string, ev model.GovernanceWebhookEvent) (*int, string) {
	if _, err := ValidateURL(targetURL, d.allowPrivate); err != nil {
		if errors.Is(err, ErrURLForbidden) {
			return nil, "webhook_url_forbidden"
		}
		return nil, "validation_failed"
	}

	body, err := json.Marshal(deliveryEnvelope{
		DeliveryID:       deliveryID,
		EventType:        ev.EventType,
		OccurredAt:       ev.OccurredAt.UTC().Format(time.RFC3339),
		ActorUserID:      ev.ActorUserID,
		TargetResourceID: ev.TargetResourceID,
		Summary:          ev.Summary,
	})
	if err != nil {
		return nil, "encode_failed"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, "request_build_failed"
	}
	timestamp := strconv.FormatInt(d.now().UTC().Unix(), 10)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", webhookUserAgent)
	req.Header.Set("X-ControlHub-Event", ev.EventType)
	req.Header.Set("X-ControlHub-Delivery-Id", deliveryID)
	req.Header.Set("X-ControlHub-Timestamp", timestamp)
	req.Header.Set("X-ControlHub-Signature-256", SignPayload(signingSecret, timestamp, body))

	resp, err := d.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, ErrURLForbidden) {
			return nil, "webhook_url_forbidden"
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, "delivery_timeout"
		}
		return nil, "delivery_network_error"
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	code := resp.StatusCode
	if code >= 200 && code < 300 {
		return &code, ""
	}
	if code >= 300 && code < 400 {
		return &code, "redirect_blocked"
	}
	return &code, fmt.Sprintf("http_%d", code)
}

// SignPayload computes "sha256=<hex>" HMAC-SHA256 over "<timestamp>.<body>".
func SignPayload(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func newDeliveryID() string {
	var raw [16]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return "whd_" + hex.EncodeToString(raw[:])
}
