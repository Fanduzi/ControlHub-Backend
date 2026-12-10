package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	activeQueryLeaseTTL          = 30 * time.Second
	activeQueryLeasePruneTTL     = 60 * time.Second
	activeQueryPollInterval      = 200 * time.Millisecond
	activeQueryHeartbeatInterval = 5 * time.Second
	activeQueryPruneInterval     = 30 * time.Second
	activeQueryLeaseOpTimeout    = 2 * time.Second
)

// ActiveQueryLease represents one shared multi-replica in-flight query lease
// stored in MySQL so active-query visibility and kill signals work across replicas.
type ActiveQueryLease struct {
	ActiveID                  string
	ReplicaID                 string
	TargetResourceID          uint64
	TargetDisplayName         string
	Engine                    string
	Database                  string
	Schema                    *string
	ActorType                 model.ActiveQueryActorType
	ActorUserID               *uint64
	ActorEmail                *string
	ActorMachinePrincipalID   *uint64
	ActorMachinePrincipalName *string
	OwnerUserID               *uint64
	StartedAt                 time.Time
	HeartbeatAt               time.Time
	CancelRequestedAt         *time.Time
	KilledByUserID            *uint64
}

// ActiveQueryCancelSignal notifies an owning replica that another replica
// requested cancellation for ActiveID.
type ActiveQueryCancelSignal struct {
	ActiveID          string
	KilledByUserID    uint64
	CancelRequestedAt time.Time
}

// ActiveQueryCancelOutcome reports the atomic result of RequestCancel.
type ActiveQueryCancelOutcome struct {
	Found          bool
	FirstCancel    bool
	KilledByUserID uint64
	KilledAt       time.Time
}

// ActiveQueryLeaseStore is the consumer-owned persistence interface backing
// multi-replica active query visibility, heartbeats, and cross-replica kill.
type ActiveQueryLeaseStore interface {
	UpsertLease(ctx context.Context, lease ActiveQueryLease) error
	DeleteLease(ctx context.Context, activeID string) error
	HeartbeatLeases(ctx context.Context, replicaID string, activeIDs []string, now time.Time) error
	ListLiveLeases(ctx context.Context, cutoff time.Time) ([]ActiveQueryLease, error)
	GetLiveLease(ctx context.Context, activeID string, cutoff time.Time) (*ActiveQueryLease, error)
	RequestCancel(ctx context.Context, activeID string, killedByUserID uint64, now time.Time) (ActiveQueryCancelOutcome, error)
	ListCancelRequestedForReplica(ctx context.Context, replicaID string) ([]ActiveQueryCancelSignal, error)
	PruneExpiredLeases(ctx context.Context, cutoff time.Time) error
}

// WithLeaseStore attaches a shared multi-replica lease store and starts the
// background cancel-poll / heartbeat / prune loop. Passing a nil store keeps
// the registry strictly in-memory with no background goroutine.
func (r *ActiveQueryRegistry) WithLeaseStore(store ActiveQueryLeaseStore, replicaID string) *ActiveQueryRegistry {
	if r == nil || store == nil {
		return r
	}
	repID := strings.TrimSpace(replicaID)
	if repID == "" {
		repID = generateReplicaID()
	}
	if len(repID) > 64 {
		repID = repID[:64]
	}

	r.mu.Lock()
	alreadyRunning := r.loopCancel != nil
	r.leaseStore = store
	r.replicaID = repID
	if r.pollInterval <= 0 {
		r.pollInterval = activeQueryPollInterval
	}
	if r.heartbeatInterval <= 0 {
		r.heartbeatInterval = activeQueryHeartbeatInterval
	}
	if r.pruneInterval <= 0 {
		r.pruneInterval = activeQueryPruneInterval
	}
	if r.clock == nil {
		r.clock = time.Now
	}
	var loopCtx context.Context
	if !alreadyRunning {
		loopCtx, r.loopCancel = context.WithCancel(context.Background())
		r.loopDone = make(chan struct{})
	}
	r.mu.Unlock()

	if !alreadyRunning {
		go r.runLeaseLoop(loopCtx, r.loopDone)
	}
	return r
}

// Close stops the background lease heartbeat/cancel-poll goroutine cleanly.
// It is idempotent and safe when no lease store is configured.
func (r *ActiveQueryRegistry) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		cancel := r.loopCancel
		done := r.loopDone
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
	})
}

func (r *ActiveQueryRegistry) runLeaseLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	r.mu.Lock()
	pollInt := r.pollInterval
	hbInt := r.heartbeatInterval
	pruneInt := r.pruneInterval
	r.mu.Unlock()

	pollTicker := time.NewTicker(pollInt)
	defer pollTicker.Stop()
	hbTicker := time.NewTicker(hbInt)
	defer hbTicker.Stop()
	pruneTicker := time.NewTicker(pruneInt)
	defer pruneTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			if r.pollRemoteCancels(ctx) {
				return
			}
		case <-hbTicker.C:
			if r.refreshHeartbeats(ctx) {
				return
			}
		case <-pruneTicker.C:
			if r.pruneExpired(ctx) {
				return
			}
		}
	}
}

func isClosedLeaseDBError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sql.ErrConnDone) || strings.Contains(err.Error(), "database is closed")
}

func (r *ActiveQueryRegistry) pollRemoteCancels(parentCtx context.Context) bool {
	r.mu.Lock()
	store := r.leaseStore
	repID := r.replicaID
	hasLocal := len(r.entries) > 0
	r.mu.Unlock()
	if store == nil || !hasLocal {
		return false
	}

	opCtx, cancel := context.WithTimeout(parentCtx, activeQueryLeaseOpTimeout)
	defer cancel()
	signals, err := store.ListCancelRequestedForReplica(opCtx, repID)
	if err != nil {
		if isClosedLeaseDBError(err) {
			return true
		}
		if parentCtx.Err() == nil {
			log.Printf("active query lease cancel poll failed: %v", err)
		}
		return false
	}
	if len(signals) == 0 {
		return false
	}

	var toCancel []context.CancelFunc
	r.mu.Lock()
	for _, sig := range signals {
		entry, ok := r.entries[sig.ActiveID]
		if !ok {
			continue
		}
		if !entry.cancelRequested {
			entry.cancelRequested = true
			entry.killedByUserID = sig.KilledByUserID
			entry.killedAt = sig.CancelRequestedAt.UTC()
		}
		if !entry.localCanceled && entry.cancel != nil {
			entry.localCanceled = true
			toCancel = append(toCancel, entry.cancel)
		}
	}
	r.mu.Unlock()

	for _, fn := range toCancel {
		fn()
	}
	return false
}

func (r *ActiveQueryRegistry) refreshHeartbeats(parentCtx context.Context) bool {
	r.mu.Lock()
	store := r.leaseStore
	repID := r.replicaID
	if store == nil || len(r.entries) == 0 {
		r.mu.Unlock()
		return false
	}
	activeIDs := make([]string, 0, len(r.entries))
	for id := range r.entries {
		activeIDs = append(activeIDs, id)
	}
	r.mu.Unlock()

	opCtx, cancel := context.WithTimeout(parentCtx, activeQueryLeaseOpTimeout)
	defer cancel()
	if err := store.HeartbeatLeases(opCtx, repID, activeIDs, r.nowUTC()); err != nil {
		if isClosedLeaseDBError(err) {
			return true
		}
		if parentCtx.Err() == nil {
			log.Printf("active query lease heartbeat failed: %v", err)
		}
	}
	return false
}

func (r *ActiveQueryRegistry) pruneExpired(parentCtx context.Context) bool {
	r.mu.Lock()
	store := r.leaseStore
	r.mu.Unlock()
	if store == nil {
		return false
	}
	opCtx, cancel := context.WithTimeout(parentCtx, activeQueryLeaseOpTimeout)
	defer cancel()
	if err := store.PruneExpiredLeases(opCtx, r.nowUTC().Add(-activeQueryLeasePruneTTL)); err != nil {
		if isClosedLeaseDBError(err) {
			return true
		}
		if parentCtx.Err() == nil {
			log.Printf("active query lease prune failed: %v", err)
		}
	}
	return false
}

func buildActiveQueryLease(entry *activeQueryEntry, replicaID string, heartbeatAt time.Time) ActiveQueryLease {
	return ActiveQueryLease{
		ActiveID:                  entry.activeID,
		ReplicaID:                 replicaID,
		TargetResourceID:          entry.targetResourceID,
		TargetDisplayName:         entry.targetDisplayName,
		Engine:                    entry.engine,
		Database:                  entry.database,
		Schema:                    cloneStringPtr(entry.schema),
		ActorType:                 entry.actorType,
		ActorUserID:               cloneUint64Ptr(entry.actorUserID),
		ActorEmail:                cloneStringPtr(entry.actorEmail),
		ActorMachinePrincipalID:   cloneUint64Ptr(entry.actorMachinePrincipalID),
		ActorMachinePrincipalName: cloneStringPtr(entry.actorMachinePrincipalName),
		OwnerUserID:               cloneUint64Ptr(entry.ownerUserID),
		StartedAt:                 entry.startedAt,
		HeartbeatAt:               heartbeatAt,
	}
}

func upsertActiveQueryLease(store ActiveQueryLeaseStore, lease ActiveQueryLease) {
	opCtx, opCancel := context.WithTimeout(context.Background(), activeQueryLeaseOpTimeout)
	if err := store.UpsertLease(opCtx, lease); err != nil {
		log.Printf("active query lease upsert failed: %v", err)
	}
	opCancel()
}

func deleteActiveQueryLease(store ActiveQueryLeaseStore, activeID string) {
	opCtx, opCancel := context.WithTimeout(context.Background(), activeQueryLeaseOpTimeout)
	if err := store.DeleteLease(opCtx, activeID); err != nil {
		log.Printf("active query lease delete failed: %v", err)
	}
	opCancel()
}

func mergeRemoteActiveQueryLeases(
	ctx context.Context,
	store ActiveQueryLeaseStore,
	caller AuthenticatedUser,
	nowUTC time.Time,
	byID map[string]model.ActiveQueryItem,
) {
	opCtx, opCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
	leases, err := store.ListLiveLeases(opCtx, nowUTC.Add(-activeQueryLeaseTTL))
	opCancel()
	if err != nil {
		log.Printf("active query lease list failed: %v", err)
		return
	}
	for _, lease := range leases {
		if !canAccessActiveQueryLease(caller, lease) {
			continue
		}
		if existing, dup := byID[lease.ActiveID]; dup {
			if lease.CancelRequestedAt != nil {
				existing.CancelRequested = true
				byID[lease.ActiveID] = existing
			}
			continue
		}
		elapsedMs := nowUTC.Sub(lease.StartedAt).Milliseconds()
		if elapsedMs < 0 {
			elapsedMs = 0
		}
		byID[lease.ActiveID] = model.ActiveQueryItem{
			ActiveID:                  lease.ActiveID,
			TargetResourceID:          lease.TargetResourceID,
			TargetDisplayName:         lease.TargetDisplayName,
			Engine:                    lease.Engine,
			Database:                  lease.Database,
			Schema:                    cloneStringPtr(lease.Schema),
			ActorType:                 lease.ActorType,
			ActorUserID:               cloneUint64Ptr(lease.ActorUserID),
			ActorEmail:                cloneStringPtr(lease.ActorEmail),
			ActorMachinePrincipalID:   cloneUint64Ptr(lease.ActorMachinePrincipalID),
			ActorMachinePrincipalName: cloneStringPtr(lease.ActorMachinePrincipalName),
			OwnerUserID:               cloneUint64Ptr(lease.OwnerUserID),
			StartedAt:                 lease.StartedAt,
			ElapsedMs:                 elapsedMs,
			CancelRequested:           lease.CancelRequestedAt != nil,
			CanKill:                   true,
		}
	}
}

func (r *ActiveQueryRegistry) killLocalWithLeaseStore(
	ctx context.Context,
	store ActiveQueryLeaseStore,
	caller AuthenticatedUser,
	activeID string,
	nowUTC time.Time,
) (ActiveQuerySnapshot, bool, bool) {
	// Record cancellation in DB first (best-effort fail-open), then trigger local cancel immediately.
	opCtx, opCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
	outcome, err := store.RequestCancel(opCtx, activeID, caller.ID, nowUTC)
	opCancel()

	r.mu.Lock()
	entry, stillLocal := r.entries[activeID]
	if !stillLocal {
		r.mu.Unlock()
		return ActiveQuerySnapshot{}, false, false
	}
	var firstCancel bool
	if err == nil && outcome.Found {
		firstCancel = outcome.FirstCancel
		entry.cancelRequested = true
		entry.killedByUserID = outcome.KilledByUserID
		entry.killedAt = outcome.KilledAt.UTC()
	} else {
		if err != nil {
			log.Printf("active query lease request-cancel failed: %v", err)
		}
		firstCancel = !entry.cancelRequested
		if firstCancel {
			entry.cancelRequested = true
			entry.killedByUserID = caller.ID
			entry.killedAt = nowUTC
		}
	}
	var cancel context.CancelFunc
	if !entry.localCanceled && entry.cancel != nil {
		entry.localCanceled = true
		cancel = entry.cancel
	}
	snap := entry.snapshot()
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return snap, firstCancel, true
}

func killRemoteActiveQueryLease(
	ctx context.Context,
	store ActiveQueryLeaseStore,
	caller AuthenticatedUser,
	activeID string,
	nowUTC time.Time,
) (ActiveQuerySnapshot, bool, bool) {
	// Remote replica path: look up live lease, enforce visibility, and request cancel in DB.
	lookupCtx, lookupCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
	lease, err := store.GetLiveLease(lookupCtx, activeID, nowUTC.Add(-activeQueryLeaseTTL))
	lookupCancel()
	if err != nil {
		log.Printf("active query lease lookup failed: %v", err)
		return ActiveQuerySnapshot{}, false, false
	}
	if lease == nil || !canAccessActiveQueryLease(caller, *lease) {
		return ActiveQuerySnapshot{}, false, false
	}

	reqCtx, reqCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
	outcome, err := store.RequestCancel(reqCtx, activeID, caller.ID, nowUTC)
	reqCancel()
	if err != nil {
		log.Printf("active query lease remote request-cancel failed: %v", err)
		return ActiveQuerySnapshot{}, false, false
	}
	if !outcome.Found {
		return ActiveQuerySnapshot{}, false, false
	}

	snap := ActiveQuerySnapshot{
		ActiveID:                  lease.ActiveID,
		TargetResourceID:          lease.TargetResourceID,
		TargetDisplayName:         lease.TargetDisplayName,
		Engine:                    lease.Engine,
		Database:                  lease.Database,
		Schema:                    cloneStringPtr(lease.Schema),
		ActorType:                 lease.ActorType,
		ActorUserID:               cloneUint64Ptr(lease.ActorUserID),
		ActorEmail:                cloneStringPtr(lease.ActorEmail),
		ActorMachinePrincipalID:   cloneUint64Ptr(lease.ActorMachinePrincipalID),
		ActorMachinePrincipalName: cloneStringPtr(lease.ActorMachinePrincipalName),
		OwnerUserID:               cloneUint64Ptr(lease.OwnerUserID),
		StartedAt:                 lease.StartedAt,
		CancelRequested:           true,
		KilledByUserID:            outcome.KilledByUserID,
		KilledAt:                  outcome.KilledAt.UTC(),
	}
	return snap, outcome.FirstCancel, true
}

func canAccessActiveQueryLease(caller AuthenticatedUser, lease ActiveQueryLease) bool {
	return canAccessActiveQueryOwner(caller, lease.ActorUserID, lease.OwnerUserID)
}

func generateReplicaID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return "rep_" + hex.EncodeToString(raw[:])
}
