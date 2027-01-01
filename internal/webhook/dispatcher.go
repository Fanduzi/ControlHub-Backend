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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

const (
	DefaultQueueCapacity = 256
	DefaultWorkerCount   = 4
	DefaultAttemptTime   = 5 * time.Second
	DefaultDrainTimeout  = 3 * time.Second
	wecomBurstCapacity   = 20.0
	wecomRefillPerSecond = 20.0 / 60.0 // 20 messages per minute per WeCom bot
)

var webhookUserAgent = version.UserAgent("ControlHub-Webhook")

// DeliveryRecordInput carries the terminal outcome of one outbound webhook
// delivery attempt (async dispatch, test ping, or manual replay).
type DeliveryRecordInput struct {
	WebhookID      uint64
	DeliveryUUID   string
	EventType      string
	PayloadFormat  string
	Status         string
	HTTPStatus     *int
	Attempts       int
	ErrorSummary   string
	PayloadJSON    string
	ReplayedFromID *uint64
	OutboxEventID  *uint64
	CreatedAt      time.Time
	CompletedAt    time.Time
}

// DeliverOnceOutcome reports the synchronous single-attempt delivery result
// returned to the durable outbox worker for one specific webhook target.
type DeliverOnceOutcome struct {
	Succeeded  bool
	Retryable  bool
	RetryAfter time.Duration
	HTTPStatus *int
	ErrorCode  string
}

// ReplaySendOutcome reports the synchronous HTTP outcome of a manual delivery replay.
type ReplaySendOutcome struct {
	DeliveryUUID string
	Status       string
	HTTPStatus   *int
	ErrorSummary string
	StartedAt    time.Time
	CompletedAt  time.Time
}

// TargetStore resolves active webhooks subscribed to an event type and records
// delivery metadata and durable delivery history after each dispatch attempt.
type TargetStore interface {
	ListActiveByEventType(ctx context.Context, eventType string) ([]model.GovernanceWebhookRecord, error)
	UpdateDeliveryStatus(ctx context.Context, id uint64, deliveredAt time.Time, status string, httpCode *int) error
	RecordDelivery(ctx context.Context, rec DeliveryRecordInput) (model.GovernanceWebhookDelivery, error)
}

// DispatcherOptions configures the bounded asynchronous webhook dispatcher.
type DispatcherOptions struct {
	QueueCapacity int
	WorkerCount   int
	AttemptTime   time.Duration
	Backoffs      []time.Duration
	AllowPrivate  bool
	ConsoleOrigin string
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

type wecomTokenBucket struct {
	tokens     float64
	lastRefill time.Time
}

// Dispatcher asynchronously fans out governance events to matching active
// webhooks using a fixed worker pool and bounded queue. Emit never blocks.
type Dispatcher struct {
	store         TargetStore
	cipher        *SecretCipher
	httpClient    *http.Client
	allowPrivate  bool
	consoleOrigin string
	backoffs      []time.Duration
	now           func() time.Time

	wecomMu      sync.Mutex
	wecomBuckets map[uint64]*wecomTokenBucket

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
		store:         store,
		cipher:        cipher,
		httpClient:    httpClient,
		allowPrivate:  opts.AllowPrivate,
		consoleOrigin: normalizeConsoleOrigin(opts.ConsoleOrigin),
		backoffs:      backoffs,
		now:           nowFn,
		wecomBuckets:  make(map[uint64]*wecomTokenBucket),
		queue:         make(chan model.GovernanceWebhookEvent, qCap),
		ctx:           ctx,
		cancel:        cancel,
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

// DeliverTest sends a single synchronous test delivery (default webhook.test,
// or synthetic non-actionable data_export.submitted / db.health_digest preview)
// using payloadFormat, persists the delivery outcome, and reports the
// structured result without exposing secret material.
func (d *Dispatcher) DeliverTest(ctx context.Context, webhookID uint64, targetURL, signingSecret, payloadFormat string, actorUserID uint64, eventType string) model.GovernanceWebhookTestResult {
	deliveryID := newDeliveryID()
	start := d.now().UTC()
	format := normalizePayloadFormat(payloadFormat)
	ev := buildSyntheticTestWebhookEvent(eventType, webhookID, actorUserID, start)

	body, err := FormatPayloadWithOptions(format, deliveryID, ev, FormatOptions{ConsoleOrigin: d.consoleOrigin})
	var statusCode *int
	var errCode string
	if err != nil {
		errCode = "encode_failed"
	} else {
		statusCode, errCode = d.sendRawOnce(ctx, targetURL, signingSecret, format, deliveryID, ev.EventType, body)
	}
	completedAt := d.now().UTC()
	latencyMs := completedAt.Sub(start).Milliseconds()
	if latencyMs < 0 {
		latencyMs = 0
	}
	delivered := errCode == ""
	statusLabel := "failed"
	if delivered {
		statusLabel = "succeeded"
	}
	if d.store != nil {
		_ = d.store.UpdateDeliveryStatus(ctx, webhookID, completedAt, statusLabel, statusCode)
		if len(body) > 0 {
			_, _ = d.store.RecordDelivery(ctx, DeliveryRecordInput{
				WebhookID:     webhookID,
				DeliveryUUID:  deliveryID,
				EventType:     ev.EventType,
				PayloadFormat: format,
				Status:        statusLabel,
				HTTPStatus:    statusCode,
				Attempts:      1,
				ErrorSummary:  truncateErrorSummary(errCode),
				PayloadJSON:   string(body),
				CreatedAt:     start,
				CompletedAt:   completedAt,
			})
		}
	}
	return model.GovernanceWebhookTestResult{
		Delivered:  delivered,
		HTTPStatus: statusCode,
		LatencyMs:  latencyMs,
		ErrorCode:  errCode,
		DeliveryID: deliveryID,
	}
}

// SendReplay transmits a previously persisted sanitized JSON payload through
// the SSRF-guarded HTTP client with a fresh delivery UUID and fresh HMAC
// signature, updating in-process delivery counters.
func (d *Dispatcher) SendReplay(ctx context.Context, targetURL, signingSecret, payloadFormat, eventType string, payloadJSON []byte) ReplaySendOutcome {
	deliveryID := newDeliveryID()
	startedAt := d.now().UTC()
	format := normalizePayloadFormat(payloadFormat)
	code, errCode := d.sendRawOnce(ctx, targetURL, signingSecret, format, deliveryID, eventType, payloadJSON)
	completedAt := d.now().UTC()
	statusLabel := "failed"
	if errCode == "" {
		statusLabel = "succeeded"
		d.delivered.Add(1)
	} else {
		d.failed.Add(1)
	}
	return ReplaySendOutcome{
		DeliveryUUID: deliveryID,
		Status:       statusLabel,
		HTTPStatus:   code,
		ErrorSummary: truncateErrorSummary(errCode),
		StartedAt:    startedAt,
		CompletedAt:  completedAt,
	}
}

// DeliverOnce synchronously performs ONE HTTP delivery attempt to target using
// the caller-supplied deterministic deliveryID (no internal retries). WeCom
// rate limiting (wecom_rate_limited and errcode 45009) is surfaced as Retryable
// with a refill delay so the durable outbox retries instead of dropping.
func (d *Dispatcher) DeliverOnce(
	ctx context.Context,
	target model.GovernanceWebhookRecord,
	ev model.GovernanceWebhookEvent,
	deliveryID string,
	outboxEventID *uint64,
) DeliverOnceOutcome {
	if d == nil || d.cipher == nil {
		return DeliverOnceOutcome{Retryable: true, ErrorCode: "dispatcher_unavailable"}
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = d.now().UTC()
	}
	if strings.TrimSpace(deliveryID) == "" {
		deliveryID = newDeliveryID()
	}
	format := normalizePayloadFormat(target.PayloadFormat)
	startedAt := d.now().UTC()

	secret, decErr := d.cipher.DecryptSigningSecret(target.ID, target.SigningSecretCiphertext)
	if decErr != nil {
		d.failed.Add(1)
		return DeliverOnceOutcome{Retryable: false, ErrorCode: "secret_decrypt_failed"}
	}
	targetURL := target.URL
	if target.URLCiphertext != "" {
		decryptedURL, urlErr := d.cipher.DecryptURL(target.ID, target.URLCiphertext)
		if urlErr != nil {
			d.failed.Add(1)
			return DeliverOnceOutcome{Retryable: false, ErrorCode: "url_decrypt_failed"}
		}
		targetURL = decryptedURL
	}
	body, fmtErr := FormatPayloadWithOptions(format, deliveryID, ev, FormatOptions{ConsoleOrigin: d.consoleOrigin})
	if fmtErr != nil {
		d.failed.Add(1)
		return DeliverOnceOutcome{Retryable: false, ErrorCode: "encode_failed"}
	}

	var statusCode *int
	var errCode string
	var retryAfter time.Duration

	if format == model.WebhookPayloadFormatWeCom {
		allowed, wait := d.allowWeComSendWithWait(target.ID)
		if !allowed {
			errCode = "wecom_rate_limited"
			retryAfter = wait
		}
	}
	if errCode == "" {
		statusCode, errCode = d.sendRawOnce(ctx, targetURL, secret, format, deliveryID, ev.EventType, body)
	}

	completedAt := d.now().UTC()
	succeeded := errCode == ""
	statusLabel := "failed"
	if succeeded {
		statusLabel = "succeeded"
		d.delivered.Add(1)
	} else {
		d.failed.Add(1)
	}

	if d.store != nil {
		updateCtx, updateCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_ = d.store.UpdateDeliveryStatus(updateCtx, target.ID, completedAt, statusLabel, statusCode)
		_, _ = d.store.RecordDelivery(updateCtx, DeliveryRecordInput{
			WebhookID:     target.ID,
			DeliveryUUID:  deliveryID,
			EventType:     ev.EventType,
			PayloadFormat: format,
			Status:        statusLabel,
			HTTPStatus:    statusCode,
			Attempts:      1,
			ErrorSummary:  truncateErrorSummary(errCode),
			PayloadJSON:   string(body),
			OutboxEventID: outboxEventID,
			CreatedAt:     startedAt,
			CompletedAt:   completedAt,
		})
		updateCancel()
	}

	if succeeded {
		return DeliverOnceOutcome{Succeeded: true, HTTPStatus: statusCode}
	}
	retryable := isOutboxDeliveryRetryable(errCode, statusCode)
	if errCode == "wecom_errcode_45009" && retryAfter <= 0 {
		retryAfter = 15 * time.Second
	}
	return DeliverOnceOutcome{
		Succeeded:  false,
		Retryable:  retryable,
		RetryAfter: retryAfter,
		HTTPStatus: statusCode,
		ErrorCode:  errCode,
	}
}

func isOutboxDeliveryRetryable(errCode string, statusCode *int) bool {
	switch errCode {
	case "wecom_rate_limited", "wecom_errcode_45009", "delivery_timeout", "delivery_network_error":
		return true
	case "webhook_url_forbidden", "wecom_errcode_93000", "validation_failed", "request_build_failed", "redirect_blocked":
		return false
	}
	if statusCode != nil && *statusCode >= 400 && *statusCode < 500 && *statusCode != http.StatusRequestTimeout && *statusCode != http.StatusTooManyRequests {
		return false
	}
	return true
}

func (d *Dispatcher) allowWeComSendWithWait(webhookID uint64) (bool, time.Duration) {
	if webhookID == 0 {
		return true, 0
	}
	now := d.now().UTC()
	d.wecomMu.Lock()
	defer d.wecomMu.Unlock()
	if d.wecomBuckets == nil {
		d.wecomBuckets = make(map[uint64]*wecomTokenBucket)
	}
	b, ok := d.wecomBuckets[webhookID]
	if !ok {
		b = &wecomTokenBucket{tokens: wecomBurstCapacity, lastRefill: now}
		d.wecomBuckets[webhookID] = b
	}
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * wecomRefillPerSecond
		if b.tokens > wecomBurstCapacity {
			b.tokens = wecomBurstCapacity
		}
		b.lastRefill = now
	}
	if b.tokens < 1.0 {
		needed := 1.0 - b.tokens
		waitSec := needed / wecomRefillPerSecond
		wait := time.Duration(waitSec*float64(time.Second)) + 100*time.Millisecond
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	b.tokens -= 1.0
	return true, 0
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
		deliveryID := newDeliveryID()
		format := normalizePayloadFormat(target.PayloadFormat)
		startedAt := d.now().UTC()

		secret, err := d.cipher.DecryptSigningSecret(target.ID, target.SigningSecretCiphertext)
		if err != nil {
			d.failed.Add(1)
			continue
		}
		targetURL := target.URL
		if target.URLCiphertext != "" {
			decryptedURL, decErr := d.cipher.DecryptURL(target.ID, target.URLCiphertext)
			if decErr != nil {
				d.failed.Add(1)
				continue
			}
			targetURL = decryptedURL
		}
		body, err := FormatPayloadWithOptions(format, deliveryID, ev, FormatOptions{ConsoleOrigin: d.consoleOrigin})
		if err != nil {
			d.failed.Add(1)
			continue
		}

		var lastCode *int
		var lastErrCode string
		var delivered bool
		attempts := 0

		if format == model.WebhookPayloadFormatWeCom && !d.allowWeComSend(target.ID) {
			lastErrCode = "wecom_rate_limited"
		} else {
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
				attempts++
				code, errCode := d.sendRawOnce(d.ctx, targetURL, secret, format, deliveryID, ev.EventType, body)
				lastCode = code
				lastErrCode = errCode
				if errCode == "" {
					delivered = true
					break
				}
				// Never retry SSRF blocks, permanent WeCom invalid-key codes, or permanent 4xx rejections.
				if errCode == "webhook_url_forbidden" || errCode == "wecom_errcode_93000" {
					break
				}
				if code != nil && *code >= 400 && *code < 500 && *code != http.StatusRequestTimeout && *code != http.StatusTooManyRequests {
					break
				}
			}
		}

		completedAt := d.now().UTC()
		statusLabel := "failed"
		if delivered {
			statusLabel = "succeeded"
			d.delivered.Add(1)
		} else {
			d.failed.Add(1)
		}
		updateCtx, updateCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = d.store.UpdateDeliveryStatus(updateCtx, target.ID, completedAt, statusLabel, lastCode)
		_, _ = d.store.RecordDelivery(updateCtx, DeliveryRecordInput{
			WebhookID:     target.ID,
			DeliveryUUID:  deliveryID,
			EventType:     ev.EventType,
			PayloadFormat: format,
			Status:        statusLabel,
			HTTPStatus:    lastCode,
			Attempts:      attempts,
			ErrorSummary:  truncateErrorSummary(lastErrCode),
			PayloadJSON:   string(body),
			CreatedAt:     startedAt,
			CompletedAt:   completedAt,
		})
		updateCancel()
	}
}

func (d *Dispatcher) allowWeComSend(webhookID uint64) bool {
	if webhookID == 0 {
		return true
	}
	now := d.now().UTC()
	d.wecomMu.Lock()
	defer d.wecomMu.Unlock()
	if d.wecomBuckets == nil {
		d.wecomBuckets = make(map[uint64]*wecomTokenBucket)
	}
	b, ok := d.wecomBuckets[webhookID]
	if !ok {
		b = &wecomTokenBucket{tokens: wecomBurstCapacity, lastRefill: now}
		d.wecomBuckets[webhookID] = b
	}
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * wecomRefillPerSecond
		if b.tokens > wecomBurstCapacity {
			b.tokens = wecomBurstCapacity
		}
		b.lastRefill = now
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

func (d *Dispatcher) sendRawOnce(ctx context.Context, targetURL, signingSecret, payloadFormat, deliveryID, eventType string, body []byte) (*int, string) {
	if _, err := ValidateURLForFormat(targetURL, payloadFormat, d.allowPrivate); err != nil {
		if errors.Is(err, ErrURLForbidden) {
			return nil, "webhook_url_forbidden"
		}
		return nil, "validation_failed"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, "request_build_failed"
	}
	timestamp := strconv.FormatInt(d.now().UTC().Unix(), 10)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", webhookUserAgent)
	req.Header.Set("X-ControlHub-Event", eventType)
	req.Header.Set("X-ControlHub-Delivery-Id", deliveryID)
	req.Header.Set("X-ControlHub-Delivery", deliveryID)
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
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	code := resp.StatusCode
	if code >= 200 && code < 300 {
		if bizErr := checkProviderBusinessError(payloadFormat, respBody); bizErr != "" {
			return &code, bizErr
		}
		return &code, ""
	}
	if code >= 300 && code < 400 {
		return &code, "redirect_blocked"
	}
	return &code, fmt.Sprintf("http_%d", code)
}

// checkProviderBusinessError inspects up to 4 KiB of HTTP 2xx JSON responses
// from WeCom, DingTalk, and Feishu webhooks, where business errors (invalid
// bot key, rate limiting, malformed payload) are returned with HTTP 200 and a
// non-zero errcode / code field.
func checkProviderBusinessError(payloadFormat string, respBody []byte) string {
	format := strings.TrimSpace(strings.ToLower(payloadFormat))
	if format != model.WebhookPayloadFormatWeCom &&
		format != model.WebhookPayloadFormatDingTalk &&
		format != model.WebhookPayloadFormatFeishu {
		return ""
	}
	trimmed := bytes.TrimSpace(respBody)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var env struct {
		ErrCode    *int `json:"errcode"`
		Code       *int `json:"code"`
		StatusCode *int `json:"StatusCode"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return ""
	}
	switch format {
	case model.WebhookPayloadFormatWeCom:
		if env.ErrCode != nil && *env.ErrCode != 0 {
			return fmt.Sprintf("wecom_errcode_%d", *env.ErrCode)
		}
	case model.WebhookPayloadFormatDingTalk:
		if env.ErrCode != nil && *env.ErrCode != 0 {
			return fmt.Sprintf("dingtalk_errcode_%d", *env.ErrCode)
		}
	case model.WebhookPayloadFormatFeishu:
		if env.Code != nil && *env.Code != 0 {
			return fmt.Sprintf("feishu_errcode_%d", *env.Code)
		}
		if env.StatusCode != nil && *env.StatusCode != 0 {
			return fmt.Sprintf("feishu_errcode_%d", *env.StatusCode)
		}
	}
	return ""
}

func normalizePayloadFormat(raw string) string {
	if model.IsSupportedGovernanceWebhookPayloadFormat(raw) {
		return raw
	}
	return model.WebhookPayloadFormatControlHub
}

func truncateErrorSummary(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

// SignPayload computes "sha256=<hex>" HMAC-SHA256 over "<timestamp>.<body>".
func SignPayload(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func buildSyntheticTestWebhookEvent(eventType string, webhookID, actorUserID uint64, now time.Time) model.GovernanceWebhookEvent {
	norm, err := model.NormalizeGovernanceWebhookTestEventType(eventType)
	if err != nil {
		norm = model.WebhookEventTestPing
	}
	switch norm {
	case model.WebhookEventDataExportSubmitted:
		return model.GovernanceWebhookEvent{
			EventType:   model.WebhookEventDataExportSubmitted,
			OccurredAt:  now,
			ActorUserID: &actorUserID,
			Summary: map[string]any{
				"webhookId":          webhookID,
				"test":               true,
				"entityType":         model.IMCallbackEntityDataExportTicket,
				"entityId":           uint64(0),
				"entityKey":          "EXP-TEST",
				"requester":          "test-operator",
				"targetName":         "sample-staging-db",
				"databaseName":       "sample_db",
				"maxRows":            uint64(1000),
				"maskingMode":        "masked",
				"reason":             "Review justification in ControlHub Console",
				"environmentTier":    model.EnvironmentTierStaging,
				"imApprovalEligible": false,
				"consolePath":        "/query/exports",
			},
		}
	case model.WebhookEventDBHealthDigest:
		return model.GovernanceWebhookEvent{
			EventType:   model.WebhookEventDBHealthDigest,
			OccurredAt:  now,
			ActorUserID: &actorUserID,
			Summary: map[string]any{
				"webhookId":          webhookID,
				"test":               true,
				"jobName":            "Test DB Health Digest",
				"generatedAt":        now.UTC().Format(time.RFC3339),
				"lookbackHours":      24,
				"openIncidentsCount": 1,
				"consolePath":        "/db-diagnostics",
				"fleetHealth": map[string]any{
					"totalTargets":     3,
					"healthyCount":     1,
					"warningCount":     1,
					"criticalCount":    0,
					"unreachableCount": 1,
				},
				"topDegradedTargets": []any{
					map[string]any{
						"resourceId":       0,
						"displayName":      "sample-replica-db",
						"engine":           "mysql",
						"environmentName":  "staging",
						"status":           "warning",
						"replicationLagMs": 1200,
					},
				},
				"topSlowQueries": []any{
					map[string]any{
						"resourceId":          0,
						"displayName":         "sample-replica-db",
						"schemaName":          "sample_db",
						"digest":              "sample_digest_01",
						"totalLatencyMs":      12400.0,
						"deltaTotalLatencyMs": 420.5,
						"avgLatencyMs":        42.0,
						"countStar":           10,
					},
				},
				"pendingApprovals": map[string]any{
					"pendingChanges":             1,
					"pendingDataExports":         1,
					"pendingQueryAccessRequests": 1,
					"pendingDisclosureReveals":   0,
					"totalPending":               3,
				},
				"markdownPreview": "### ControlHub Daily Database Health Digest (Test Preview)\n- **Fleet Health:** 1 healthy / 1 warning / 0 critical / 1 unreachable (total 3)\n- **Open DB Incidents:** 1",
			},
		}
	default:
		return model.GovernanceWebhookEvent{
			EventType:   model.WebhookEventTestPing,
			OccurredAt:  now,
			ActorUserID: &actorUserID,
			Summary: map[string]any{
				"webhookId": webhookID,
				"test":      true,
			},
		}
	}
}

func newDeliveryID() string {
	var raw [16]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return "whd_" + hex.EncodeToString(raw[:])
}
