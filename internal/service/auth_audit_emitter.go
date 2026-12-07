// Package service provides business logic for authentication audit event emission.
package service

import (
	"expvar"
	"sync"
	"time"
)

// AuthAuditEmitter records authentication and authorization outcomes.
// Implementations MUST be fail-open: a persistence failure never changes
// the security decision. Events with no verified actor pass nil for actorUserID.
type AuthAuditEmitter interface {
	// EmitAuthAudit records one authentication/authorization event.
	// actorUserID is nil for unauthenticated outcomes (failed login, rejected
	// Bearer). targetResourceID is nil when the denied boundary has no known
	// target at decision time.
	EmitAuthAudit(eventType, result string, actorUserID *uint64, targetResourceID *uint64) error
}

// NoopEmitter discards every event. Used when no audit store is configured
// or as a safety fallback.
type NoopEmitter struct{}

func (NoopEmitter) EmitAuthAudit(_, _ string, _ *uint64, _ *uint64) error { return nil }

// BoundedBearerRejectedLimit is the fixed per-process persistence budget for
// untrusted Backend Bearer rejection events: at most this many
// auth.bearer/rejected events with no verified actor may pass through per
// window per process. It is deliberately not configurable (ADR 2026-08-15).
const BoundedBearerRejectedLimit = 60

// AuthAuditPersistenceFailures is the fixed-category operational counter for
// auth audit persistence failures. It is published under a stable key so
// operational tooling can scrape it. The counter is fail-open: it never
// blocks or changes a security decision.
var AuthAuditPersistenceFailures = expvar.NewInt("auth_audit_emit_fail")

// QueryEvidencePersistenceFailures is the dimensionless operational counter for
// atomic Execution Evidence Pair persistence failures (Issue #34). It is owned
// by the service package so operational counters are registered without forcing
// the API layer to import internal/repository/mysql.
var QueryEvidencePersistenceFailures = expvar.NewInt("query_evidence_persistence_failures")

// AuthAuditSuppressedRejections is the fixed-category operational counter for
// untrusted Bearer rejection events skipped by the bounded-audit budget. It is
// published under a stable key and exposed only through the administrator-only
// auth-audit metrics surface. It carries no identity or request dimensions.
var AuthAuditSuppressedRejections = expvar.NewInt("auth_audit_suppressed_rejections")

// BearerRejectBudget is the fixed process-local persistence budget for
// untrusted Backend Bearer rejection events: at most limit events per fixed
// window across EVERY emitter wired to it, making the bound per server
// process rather than per emitter instance (Issue #31). It is race-safe and
// anchored to the first event of each window. It has no configuration, IP,
// token, identity, or request-value dimension.
type BearerRejectBudget struct {
	mu          sync.Mutex
	limit       int
	window      time.Duration
	clock       func() time.Time
	windowStart time.Time
	count       int
}

// NewBearerRejectBudget returns a budget. clock is injected for tests and
// defaults to time.Now when nil; it is a test seam, not a configuration knob.
func NewBearerRejectBudget(limit int, window time.Duration, clock func() time.Time) *BearerRejectBudget {
	if clock == nil {
		clock = time.Now
	}
	return &BearerRejectBudget{limit: limit, window: window, clock: clock}
}

// ProcessBearerRejectBudget is the single per-process budget for untrusted
// Bearer rejection persistence. Every router in the process shares it, so the
// 60/min contract holds per server process regardless of router count.
var ProcessBearerRejectBudget = NewBearerRejectBudget(BoundedBearerRejectedLimit, time.Minute, nil)

// Reset clears the current window and count. It is a test seam (and the
// rollover exercised by window-reset tests); production relies on the fixed
// one-minute window and process restart.
func (b *BearerRejectBudget) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.windowStart = time.Time{}
	b.count = 0
}

// allow reports whether one more untrusted rejection fits in the current
// window, rolling the window forward when it has elapsed.
func (b *BearerRejectBudget) allow() bool {
	now := b.clock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Sub(b.windowStart) >= b.window {
		b.windowStart = now
		b.count = 0
	}
	if b.count >= b.limit {
		return false
	}
	b.count++
	return true
}

// BoundedAuthAuditEmitter is a decorator over AuthAuditEmitter that caps
// persistence of untrusted Bearer rejection events (event type auth.bearer,
// result rejected, no verified actor) at the shared budget's fixed limit per
// window. All other events — logins, verified-actor rejections, and role
// denials — pass through unchanged and are never budgeted.
type BoundedAuthAuditEmitter struct {
	inner  AuthAuditEmitter
	budget *BearerRejectBudget
}

// NewBoundedAuthAuditEmitter returns a bounded decorator sharing budget.
// Production wires ProcessBearerRejectBudget so every router in the process
// draws from one budget; tests may pass an isolated budget.
func NewBoundedAuthAuditEmitter(inner AuthAuditEmitter, budget *BearerRejectBudget) *BoundedAuthAuditEmitter {
	return &BoundedAuthAuditEmitter{inner: inner, budget: budget}
}

// EmitAuthAudit applies the untrusted-Bearer budget and passes every other
// event straight through. Budget exhaustion keeps the caller's security
// decision unchanged, writes no per-attempt row or log, and increments only
// the safe suppression counter.
func (b *BoundedAuthAuditEmitter) EmitAuthAudit(eventType, result string, actorUserID *uint64, targetResourceID *uint64) error {
	if eventType == "auth.bearer" && result == "rejected" && actorUserID == nil {
		if !b.budget.allow() {
			AuthAuditSuppressedRejections.Add(1)
			return nil
		}
	}
	return b.inner.EmitAuthAudit(eventType, result, actorUserID, targetResourceID)
}
