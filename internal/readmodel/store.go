// Package readmodel maintains an immutable, lock-free RCU snapshot of hot
// ControlHub control-plane state (users, machine credentials, dictionaries,
// query target credential metadata, and CMDB search corpus).
//
// Reads traverse an atomic.Pointer[Snapshot] with zero database round-trips.
// Every control-plane write calls BumpAndRefresh (or NotifyDB when a caller
// writes through a repository instance constructed without WithReadModel) to
// atomically increment the durable control_plane_epoch counter and swap in a
// fresh immutable Snapshot synchronously before the write returns (zero local
// staleness). A lightweight background poller observes epoch advances from peer
// replicas.
//
// Per-column result disclosure policies (query_result_disclosure_policies) and
// single-target execution credentials (GetCredential) are intentionally NOT
// cached here: they stay on live indexed SQL so fail-closed policy tightening
// takes effect with 0 ms lag even across replicas or direct DBA SQL updates.
package readmodel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/fan/controlhub/internal/model"
)

const (
	defaultPollInterval     = 250 * time.Millisecond
	defaultMarkUsedDebounce = 30 * time.Second
	defaultRefreshTimeout   = 5 * time.Second
)

var (
	dbRegistryMu sync.Mutex
	dbRegistry   = make(map[*sql.DB][]weak.Pointer[Store])
)

func registerStore(db *sql.DB, s *Store) {
	if db == nil || s == nil {
		return
	}
	dbRegistryMu.Lock()
	defer dbRegistryMu.Unlock()
	prev := dbRegistry[db]
	next := make([]weak.Pointer[Store], 0, len(prev)+1)
	for _, wp := range prev {
		if existing := wp.Value(); existing != nil && existing != s {
			next = append(next, wp)
		}
	}
	next = append(next, weak.Make(s))
	dbRegistry[db] = next
}

func unregisterStore(db *sql.DB, s *Store) {
	if db == nil || s == nil {
		return
	}
	dbRegistryMu.Lock()
	defer dbRegistryMu.Unlock()
	prev := dbRegistry[db]
	if len(prev) == 0 {
		return
	}
	next := prev[:0]
	for _, wp := range prev {
		if existing := wp.Value(); existing != nil && existing != s {
			next = append(next, wp)
		}
	}
	if len(next) == 0 {
		delete(dbRegistry, db)
	} else {
		dbRegistry[db] = next
	}
}

func lookupStoresForDB(db *sql.DB) []*Store {
	if db == nil {
		return nil
	}
	dbRegistryMu.Lock()
	defer dbRegistryMu.Unlock()
	prev := dbRegistry[db]
	if len(prev) == 0 {
		return nil
	}
	live := make([]*Store, 0, len(prev))
	kept := prev[:0]
	for _, wp := range prev {
		if s := wp.Value(); s != nil && !s.closed.Load() {
			live = append(live, s)
			kept = append(kept, wp)
		}
	}
	if len(kept) == 0 {
		delete(dbRegistry, db)
	} else {
		dbRegistry[db] = kept
	}
	return live
}

// NotifyDB notifies all active in-process Store instances attached to db after
// a control-plane write performed through a repository that was constructed
// without WithReadModel. When no Store is attached to db (e.g. sqlmock unit
// tests), NotifyDB is a zero-SQL no-op.
func NotifyDB(ctx context.Context, db *sql.DB) error {
	stores := lookupStoresForDB(db)
	if len(stores) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRefreshTimeout)
	defer cancel()

	// Best-effort single bump of control_plane_epoch for peer replicas.
	_, _ = db.ExecContext(refreshCtx, `UPDATE control_plane_epoch SET epoch = epoch + 1 WHERE id = 1`)

	var firstErr error
	for _, st := range stores {
		if err := st.refreshAfterExternalBump(refreshCtx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// MachineCredentialRecord holds the immutable authentication state for one
// machine or personal credential lookup_id.
type MachineCredentialRecord struct {
	Principal  model.MachinePrincipal
	Credential model.MachineCredential
	SecretHash [sha256.Size]byte
}

// ResourceSearchDoc holds pre-lowercased searchable text for one resource,
// matching the exact 10-table LIKE predicate of ResourceRepository.ListResources.
type ResourceSearchDoc struct {
	ID         uint64
	TermsLower []string
}

// Snapshot is an immutable point-in-time view of control-plane read state.
// Callers must never mutate returned maps or slices in place; Store getters
// return defensive copies where callers may modify slices/structs.
type Snapshot struct {
	Epoch                      uint64
	LoadedAt                   time.Time
	UsersByID                  map[uint64]model.UserCredential
	MachineCredsByLookupID     map[string]MachineCredentialRecord
	MachineCredLastUsed        map[uint64]*time.Time
	Environments               []model.Environment
	Owners                     []model.Owner
	Roles                      []model.Role
	CredentialsByResource      map[uint64][]model.QueryCredentialMetadata
	InvalidCredentialResources map[uint64]bool
	SearchDocs                 []ResourceSearchDoc
}

// Option customizes a Store.
type Option func(*Store)

// WithClock overrides the wall clock used for timestamps and MarkUsed debouncing.
func WithClock(clock func() time.Time) Option {
	return func(s *Store) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithPollInterval configures the background multi-replica epoch poll interval.
// A non-positive duration disables background polling (useful in deterministic tests).
func WithPollInterval(d time.Duration) Option {
	return func(s *Store) {
		s.pollInterval = d
	}
}

// WithMarkUsedDebounce sets the minimum interval between persisted last_used_at
// updates for the same machine credential after its first use.
func WithMarkUsedDebounce(d time.Duration) Option {
	return func(s *Store) {
		if d >= 0 {
			s.markUsedDebounce = d
		}
	}
}

// Store owns the atomic RCU Snapshot pointer, synchronous write-through
// refresh, and optional background epoch polling across replicas.
type Store struct {
	db               *sql.DB
	snap             atomic.Pointer[Snapshot]
	localVersion     atomic.Uint64
	refreshMu        sync.Mutex
	clock            func() time.Time
	pollInterval     time.Duration
	markUsedDebounce time.Duration

	markUsedMu   sync.Mutex
	lastMarkUsed map[uint64]time.Time

	startOnce sync.Once
	closeOnce sync.Once
	closed    atomic.Bool
	stopCh    chan struct{}
	doneCh    chan struct{}
}

// NewStore creates a lazy ControlPlane Store backed by db. The first snapshot
// is loaded on first read (not during NewStore) so fixture setup SQL executed
// immediately after bootstrap is always observed cleanly.
func NewStore(db *sql.DB, opts ...Option) *Store {
	s := &Store{
		db:               db,
		clock:            time.Now,
		pollInterval:     defaultPollInterval,
		markUsedDebounce: defaultMarkUsedDebounce,
		lastMarkUsed:     make(map[uint64]time.Time),
		stopCh:           make(chan struct{}),
		doneCh:           make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	registerStore(db, s)
	return s
}

// NewStaticStore constructs an in-memory Store pre-populated with a fixed
// Snapshot (db == nil, no polling). Intended for pure unit tests and benchmarks.
func NewStaticStore(snap *Snapshot, opts ...Option) *Store {
	s := NewStore(nil, append([]Option{WithPollInterval(0)}, opts...)...)
	if snap != nil {
		s.snap.Store(snap)
		s.localVersion.Store(max(snap.Epoch, 1))
	}
	return s
}

// Close stops the background epoch poller (if started) and waits for it to exit.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		unregisterStore(s.db, s)
		close(s.stopCh)
		if s.pollInterval > 0 && s.db != nil {
			// Only wait if poll loop was actually started; if not started,
			// mark startOnce so a late read cannot spawn a leaked goroutine.
			started := true
			s.startOnce.Do(func() {
				started = false
				close(s.doneCh)
			})
			if started {
				<-s.doneCh
			}
		}
	})
}

func (s *Store) ensurePollerStarted() {
	if s.pollInterval <= 0 || s.db == nil || s.closed.Load() {
		return
	}
	s.startOnce.Do(func() {
		if s.closed.Load() {
			close(s.doneCh)
			return
		}
		go s.pollLoop()
	})
}

func (s *Store) pollLoop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), defaultRefreshTimeout)
			_ = s.SyncEpoch(ctx)
			cancel()
		}
	}
}

// Version returns a monotonically increasing process-local generation number
// that advances on every Snapshot reload (local write-through or peer epoch
// change). Downstream derived caches (e.g. OverviewSummary) key on Version().
func (s *Store) Version() uint64 {
	if s == nil {
		return 0
	}
	return s.localVersion.Load()
}

// Snapshot returns the current immutable Snapshot, loading it lazily on first
// access. On the steady-state hot path this is a single atomic pointer load.
func (s *Store) Snapshot(ctx context.Context) (*Snapshot, error) {
	if snap := s.snap.Load(); snap != nil {
		return snap, nil
	}
	return s.Refresh(ctx)
}

// Refresh reloads a complete Snapshot from MySQL under refreshMu and swaps it
// atomically into s.snap.
func (s *Store) Refresh(ctx context.Context) (*Snapshot, error) {
	if s == nil || s.db == nil {
		return s.snap.Load(), nil
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	loadCtx := ctx
	if loadCtx == nil {
		loadCtx = context.Background()
	}
	next, err := s.loadFromDB(loadCtx)
	if err != nil {
		return nil, err
	}
	s.snap.Store(next)
	s.localVersion.Add(1)
	s.ensurePollerStarted()
	return next, nil
}

// BumpAndRefresh increments the durable control_plane_epoch counter (so peer
// replicas observe the mutation) and synchronously reloads the local Snapshot
// BEFORE returning so the caller's next read is 100% linearizable.
func (s *Store) BumpAndRefresh(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	// Detach from caller cancellation with a bounded window so a committed
	// control-plane mutation never leaves the local snapshot stale even if the
	// HTTP client disconnected right as Commit finished.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRefreshTimeout)
	defer cancel()

	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	// Best-effort bump of control_plane_epoch (tolerates pre-migration test DBs
	// that haven't created control_plane_epoch yet by falling through to reload).
	_, _ = s.db.ExecContext(refreshCtx, `UPDATE control_plane_epoch SET epoch = epoch + 1 WHERE id = 1`)

	// If no snapshot has been loaded yet, keep lazy initialization so pre-first-read
	// fixture SQL still takes effect on first read; only advance localVersion.
	if s.snap.Load() == nil {
		s.localVersion.Add(1)
		return nil
	}
	next, err := s.loadFromDB(refreshCtx)
	if err != nil {
		// Fail closed on refresh error: drop the stale snapshot so the next
		// read forces a fresh reload rather than serving obsolete state.
		s.snap.Store(nil)
		s.localVersion.Add(1)
		return err
	}
	s.snap.Store(next)
	s.localVersion.Add(1)
	return nil
}

func (s *Store) refreshAfterExternalBump(refreshCtx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	if s.snap.Load() == nil {
		s.localVersion.Add(1)
		return nil
	}
	next, err := s.loadFromDB(refreshCtx)
	if err != nil {
		s.snap.Store(nil)
		s.localVersion.Add(1)
		return err
	}
	s.snap.Store(next)
	s.localVersion.Add(1)
	return nil
}

// SyncEpoch checks the durable control_plane_epoch counter and reloads the
// Snapshot if another replica (or external writer) has bumped it.
func (s *Store) SyncEpoch(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	cur := s.snap.Load()
	if cur == nil {
		return nil
	}
	dbEpoch, err := s.readEpoch(ctx)
	if err != nil || dbEpoch == 0 || dbEpoch == cur.Epoch {
		return err
	}
	_, err = s.Refresh(ctx)
	return err
}

// GetUserByID returns a copy of the cached user credential state for id.
func (s *Store) GetUserByID(ctx context.Context, id uint64) (*model.UserCredential, bool, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return nil, false, err
	}
	u, ok := snap.UsersByID[id]
	if !ok {
		return nil, false, nil
	}
	cp := u
	return &cp, true, nil
}

// GetMachineCredential returns a copy of the cached machine/personal credential
// state together with LIVE owner active & authorization_version fields resolved
// from the same immutable Snapshot's UsersByID table.
func (s *Store) GetMachineCredential(ctx context.Context, lookupID string) (MachineCredentialRecord, bool, uint64, bool, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return MachineCredentialRecord{}, false, 0, false, err
	}
	rec, ok := snap.MachineCredsByLookupID[lookupID]
	if !ok {
		return MachineCredentialRecord{}, false, 0, false, nil
	}
	cp := cloneMachineCredentialRecord(rec)
	var ownerActive bool
	var ownerCurrentVersion uint64
	if cp.Principal.OwnerUserID != nil {
		if owner, exists := snap.UsersByID[*cp.Principal.OwnerUserID]; exists {
			ownerActive = owner.IsActive
			ownerCurrentVersion = owner.AuthorizationVersion
		}
	}
	return cp, ownerActive, ownerCurrentVersion, true, nil
}

// ShouldPersistMarkUsed returns true when last_used_at should be persisted to
// MySQL for credentialID: always true on the first observed use (when
// last_used_at is nil in both process memory and the loaded Snapshot) or once
// markUsedDebounce has elapsed since the previous persisted timestamp.
func (s *Store) ShouldPersistMarkUsed(credentialID uint64, now time.Time) bool {
	if s == nil {
		return true
	}
	s.markUsedMu.Lock()
	defer s.markUsedMu.Unlock()
	last, seen := s.lastMarkUsed[credentialID]
	if !seen {
		snap := s.snap.Load()
		if snap == nil || snap.MachineCredLastUsed[credentialID] == nil {
			return true
		}
		last = *snap.MachineCredLastUsed[credentialID]
		s.lastMarkUsed[credentialID] = last
	}
	return now.Sub(last) >= s.markUsedDebounce
}

// RecordMarkUsed records that last_used_at was durably persisted for credentialID.
func (s *Store) RecordMarkUsed(credentialID uint64, usedAt time.Time) {
	if s == nil {
		return
	}
	s.markUsedMu.Lock()
	s.lastMarkUsed[credentialID] = usedAt
	s.markUsedMu.Unlock()
}

// ListEnvironments returns a defensive copy of all cached environments.
func (s *Store) ListEnvironments(ctx context.Context) ([]model.Environment, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return nil, err
	}
	out := make([]model.Environment, len(snap.Environments))
	copy(out, snap.Environments)
	return out, nil
}

// ListOwners returns a defensive copy of all cached owners.
func (s *Store) ListOwners(ctx context.Context) ([]model.Owner, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return nil, err
	}
	out := make([]model.Owner, len(snap.Owners))
	copy(out, snap.Owners)
	return out, nil
}

// ListRoles returns a defensive copy of all cached roles.
func (s *Store) ListRoles(ctx context.Context) ([]model.Role, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return nil, err
	}
	out := make([]model.Role, len(snap.Roles))
	copy(out, snap.Roles)
	return out, nil
}

// ListCredentialsByResourceIDs returns cached credential metadata rows and
// invalid-metadata markers for resourceIDs, preserving exact per-resource
// fail-closed classification semantics.
func (s *Store) ListCredentialsByResourceIDs(ctx context.Context, resourceIDs []uint64) (map[uint64][]model.QueryCredentialMetadata, map[uint64]bool, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return nil, nil, err
	}
	out := make(map[uint64][]model.QueryCredentialMetadata, len(resourceIDs))
	invalid := make(map[uint64]bool)
	for _, id := range resourceIDs {
		if id == 0 {
			continue
		}
		if snap.InvalidCredentialResources[id] {
			invalid[id] = true
		}
		if rows := snap.CredentialsByResource[id]; len(rows) > 0 {
			cp := make([]model.QueryCredentialMetadata, len(rows))
			copy(cp, rows)
			out[id] = cp
		}
	}
	return out, invalid, nil
}

// SearchResourceIDs performs case-insensitive substring matching across the
// pre-indexed 10-table CMDB search corpus in pure memory, eliminating MySQL's
// 12-way correlated EXISTS (... LIKE '%q%') full-table scan.
func (s *Store) SearchResourceIDs(ctx context.Context, query string) ([]uint64, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return nil, err
	}
	needle := strings.ToLower(query)
	if needle == "" {
		return nil, nil
	}
	matched := make([]uint64, 0, 16)
	for _, doc := range snap.SearchDocs {
		for _, term := range doc.TermsLower {
			if strings.Contains(term, needle) {
				matched = append(matched, doc.ID)
				break
			}
		}
	}
	return matched, nil
}

func cloneMachineCredentialRecord(rec MachineCredentialRecord) MachineCredentialRecord {
	cp := rec
	if rec.Principal.OwnerUserID != nil {
		v := *rec.Principal.OwnerUserID
		cp.Principal.OwnerUserID = &v
	}
	if rec.Principal.OwnerAuthorizationVersion != nil {
		v := *rec.Principal.OwnerAuthorizationVersion
		cp.Principal.OwnerAuthorizationVersion = &v
	}
	if rec.Credential.Scopes != nil {
		cp.Credential.Scopes = append([]model.MachineScope(nil), rec.Credential.Scopes...)
	}
	if rec.Credential.LastUsedAt != nil {
		t := *rec.Credential.LastUsedAt
		cp.Credential.LastUsedAt = &t
	}
	if rec.Credential.RevokedAt != nil {
		t := *rec.Credential.RevokedAt
		cp.Credential.RevokedAt = &t
	}
	if rec.Credential.RotatedFromCredentialID != nil {
		v := *rec.Credential.RotatedFromCredentialID
		cp.Credential.RotatedFromCredentialID = &v
	}
	return cp
}
