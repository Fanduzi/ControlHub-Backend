package agentbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type approvalOutcome struct {
	dec ApprovalDecision
	err error
}

type pendingApproval struct {
	id           string
	turnID       string
	gen          uint64
	deadline     time.Time
	options      []ApprovalOption
	rawOptionIDs map[string]string
	resCh        chan approvalOutcome
}

// turnDisconnectCancelTimeout exceeds Codex's full start+interrupt
// reconciliation window (5s start wait + 5s interrupt) so SessionManager never
// releases turnActive while the adapter is still reconciling a disconnected turn.
var turnDisconnectCancelTimeout = 12 * time.Second

type transportExitNotifier interface {
	OnTransportClosed(fn func())
}

type turnScopedTransportRetirer interface {
	OnTurnTransportRetire(fn func(publicTurnID, reason string))
}

type publicTurnAwareCanceler interface {
	CancelTurnScoped(ctx context.Context, runtimeTurnID, publicTurnID string) error
}

func cancelHandleTurn(ctx context.Context, handle SessionHandle, runtimeTurnID, publicTurnID string) error {
	if scoped, ok := handle.(publicTurnAwareCanceler); ok {
		return scoped.CancelTurnScoped(ctx, runtimeTurnID, publicTurnID)
	}
	target := runtimeTurnID
	if target == "" {
		target = publicTurnID
	}
	return handle.CancelTurn(ctx, target)
}

type ephemeralWorkspacePool struct {
	dir        string
	baseName   string
	parentRoot *os.Root
	dirFD      *os.File
	root       *os.Root
}

type managedSession struct {
	authCtx            context.Context
	id                 string
	ownerAuthSessionID string
	adapterID          string
	action             Action
	workspaceID        string
	workspaceDir       string
	ephemeral          pinnedEphemeralWorkspace
	createdAt          time.Time
	hub                *EventHub
	handle             SessionHandle
	manager            *SessionManager
	streams            *streamRedactor

	mu                  sync.Mutex
	closing             bool // guarded by manager.mu
	suppressReplay      bool // guarded by manager.mu
	closed              bool
	retiring            bool
	turnActive          bool
	turnStarting        bool
	turnGen             uint64
	activeTurnID        string
	lastPublicTurnID    string
	activeRuntimeTurnID string
	turnCancelRequested bool
	turnCancelDelegated bool
	approvals           map[string]*pendingApproval
}

// SessionInfo describes a newly created session returned by POST /v1/sessions.
type SessionInfo struct {
	SessionID   string    `json:"sessionId"`
	Adapter     string    `json:"adapter"`
	Action      Action    `json:"action"`
	WorkspaceID string    `json:"workspaceId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// CreateSessionParams holds validated inputs for starting an agent session.
type CreateSessionParams struct {
	AuthSessionID string
	AuthCtx       context.Context
	AdapterID     string
	WorkspaceID   string
	Action        Action
	Context       json.RawMessage
}

// SessionManagerConfig configures SessionManager behavior.
type SessionManagerConfig struct {
	Runtimes           []Runtime
	Workspaces         *WorkspaceRegistry
	MCPConfig          MCPConfig
	MaxSessionsPerAuth int
	EventBufferSize    int
	ApprovalTimeout    time.Duration
	Now                func() time.Time
	isAuthValid        func(authSessionID string) bool
}

const (
	maxClosedReplaysPerAuth = 16
	maxClosedReplaysTotal   = 128
	closedReplayTTL         = 5 * time.Minute
)

type closedSessionReplay struct {
	sessionID          string
	ownerAuthSessionID string
	hub                *EventHub
	closedAt           time.Time
}

// SessionManager coordinates runtime sessions, per-auth concurrency limits,
// single-active-turn enforcement, approval state machines, and SSE hubs.
type SessionManager struct {
	runtimes           map[string]Runtime
	runtimeOrder       []string
	workspaces         *WorkspaceRegistry
	mcpConfig          MCPConfig
	redactor           secretRedactor
	maxSessionsPerAuth int
	eventBufferSize    int
	approvalTimeout    time.Duration
	now                func() time.Time
	isAuthValid        func(authSessionID string) bool
	managerCtx         context.Context
	managerCancel      context.CancelFunc

	mu                         sync.Mutex
	closed                     bool
	sessions                   map[string]*managedSession
	closedReplays              map[string]*closedSessionReplay
	closedReplayOrder          []string
	reservedByAuth             map[string]int
	inFlightTotal              int
	inFlightByAuth             map[string]int
	closingTotal               int
	closingByAuth              map[string]int
	workspaceCleanupErrors     int
	lastWorkspaceCleanupErr    string
	onWorkspaceCleanupError    func(error)
	ephemeralPool              *ephemeralWorkspacePool
	poolCleanupInFlight        bool
	beforeCleanupEphemeralPool func() // Optional test hook invoked right before pool removal starts.
	inFlightCond               *sync.Cond
}

// NewSessionManager constructs a SessionManager for the configured runtimes.
func NewSessionManager(cfg SessionManagerConfig) (*SessionManager, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxSessions := cfg.MaxSessionsPerAuth
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessionsPerAuth
	}
	eventBuf := cfg.EventBufferSize
	if eventBuf <= 0 {
		eventBuf = DefaultEventBufferSize
	}
	approvalTimeout := cfg.ApprovalTimeout
	if approvalTimeout <= 0 {
		approvalTimeout = DefaultApprovalTimeout
	}

	runtimes := make(map[string]Runtime, len(cfg.Runtimes))
	order := make([]string, 0, len(cfg.Runtimes))
	for _, rt := range cfg.Runtimes {
		if rt == nil {
			continue
		}
		id := strings.TrimSpace(rt.ID())
		if id == "" {
			return nil, errors.New("runtime adapter ID must not be empty")
		}
		if _, dup := runtimes[id]; dup {
			return nil, fmt.Errorf("duplicate runtime adapter ID %q", id)
		}
		runtimes[id] = rt
		order = append(order, id)
	}

	managerCtx, managerCancel := context.WithCancel(context.Background())
	m := &SessionManager{
		runtimes:           runtimes,
		runtimeOrder:       order,
		workspaces:         cfg.Workspaces,
		mcpConfig:          cfg.MCPConfig,
		redactor:           newSecretRedactor(cfg.MCPConfig.PersonalToken, cfg.MCPConfig.URL),
		maxSessionsPerAuth: maxSessions,
		eventBufferSize:    eventBuf,
		approvalTimeout:    approvalTimeout,
		now:                nowFn,
		isAuthValid:        cfg.isAuthValid,
		managerCtx:         managerCtx,
		managerCancel:      managerCancel,
		sessions:           make(map[string]*managedSession),
		closedReplays:      make(map[string]*closedSessionReplay),
		reservedByAuth:     make(map[string]int),
		inFlightByAuth:     make(map[string]int),
		closingByAuth:      make(map[string]int),
	}
	m.inFlightCond = sync.NewCond(&m.mu)
	return m, nil
}

// Adapters returns the capability list of all registered runtimes in stable order.
func (m *SessionManager) Adapters() []AdapterInfo {
	out := make([]AdapterInfo, 0, len(m.runtimeOrder))
	for _, id := range m.runtimeOrder {
		rt := m.runtimes[id]
		avail, reason := rt.Available()
		info := AdapterInfo{
			ID:          id,
			DisplayName: rt.DisplayName(),
			Available:   avail,
		}
		if !avail {
			info.UnavailableReason = m.redactor.scrubString(reason)
		}
		out = append(out, info)
	}
	return out
}

// CreateSession validates inputs, enforces per-auth session limits, resolves
// the workspace, launches the runtime session, and emits session.ready.
func (m *SessionManager) CreateSession(ctx context.Context, params CreateSessionParams) (SessionInfo, error) {
	if err := ValidateAction(params.Action); err != nil {
		return SessionInfo{}, err
	}
	if err := ValidateContextEnvelope(params.Action, params.Context); err != nil {
		return SessionInfo{}, err
	}
	rt, ok := m.runtimes[params.AdapterID]
	if !ok {
		return SessionInfo{}, fmt.Errorf("%w: unknown adapter %q", ErrBadRequest, params.AdapterID)
	}
	if avail, reason := rt.Available(); !avail {
		msg := m.redactor.scrubString(strings.TrimSpace(reason))
		if msg == "" {
			msg = "adapter is not available"
		}
		return SessionInfo{}, fmt.Errorf("%w: %s", ErrAdapterUnavailable, msg)
	}
	authCtx := params.AuthCtx
	if authCtx == nil {
		authCtx = context.Background()
	}

	// Atomically verify open/valid auth + manager state, reserve a session slot,
	// and register this CreateSession call as in-flight so CloseByAuthSession and
	// CloseAll can join cleanup deterministically.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionClosed
	}
	if authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(params.AuthSessionID)) {
		m.mu.Unlock()
		return SessionInfo{}, ErrUnauthorized
	}
	activeCount := m.reservedByAuth[params.AuthSessionID]
	if activeCount >= m.maxSessionsPerAuth {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionLimitReached
	}
	m.reservedByAuth[params.AuthSessionID] = activeCount + 1
	m.inFlightTotal++
	m.inFlightByAuth[params.AuthSessionID]++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.inFlightTotal--
		if n := m.inFlightByAuth[params.AuthSessionID]; n <= 1 {
			delete(m.inFlightByAuth, params.AuthSessionID)
		} else {
			m.inFlightByAuth[params.AuthSessionID] = n - 1
		}
		pool := m.takeEphemeralPoolIfDrainedLocked()
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
		m.cleanupEphemeralPool(pool)
	}()

	releaseSlot := func() {
		m.mu.Lock()
		if n := m.reservedByAuth[params.AuthSessionID]; n <= 1 {
			delete(m.reservedByAuth, params.AuthSessionID)
		} else {
			m.reservedByAuth[params.AuthSessionID] = n - 1
		}
		m.mu.Unlock()
	}

	var poolDir string
	var poolRoot *os.Root
	if params.WorkspaceID == "" {
		var poolErr error
		poolDir, poolRoot, poolErr = m.ensureEphemeralPool()
		if poolErr != nil {
			releaseSlot()
			return SessionInfo{}, poolErr
		}
	}
	wsDir, _, pinnedWS, err := m.workspaces.resolveSessionWorkspace(params.WorkspaceID, poolDir, poolRoot)
	if err != nil {
		releaseSlot()
		return SessionInfo{}, err
	}

	sessionID, err := GenerateSessionID("sess_", 12)
	if err != nil {
		_ = m.cleanupPinnedSessionWorkspace(pinnedWS)
		releaseSlot()
		return SessionInfo{}, fmt.Errorf("mint session id: %w", err)
	}

	now := m.now().UTC()
	sess := &managedSession{
		authCtx:            authCtx,
		id:                 sessionID,
		ownerAuthSessionID: params.AuthSessionID,
		adapterID:          params.AdapterID,
		action:             params.Action,
		workspaceID:        params.WorkspaceID,
		workspaceDir:       wsDir,
		ephemeral:          pinnedWS,
		createdAt:          now,
		hub:                NewEventHub(m.eventBufferSize),
		manager:            m,
		streams:            newStreamRedactor(m.redactor),
		approvals:          make(map[string]*pendingApproval),
	}

	mcpConfig := m.mcpConfig.WithAllowedTools(MCPToolsForAction(params.Action))
	callbacks := &sessionCallbacksAdapter{session: sess}
	startReq := SessionStartRequest{
		SessionID:             sessionID,
		WorkspaceDir:          wsDir,
		Action:                params.Action,
		Context:               append(json.RawMessage(nil), params.Context...),
		DeveloperInstructions: DeveloperInstructionsForAction(params.Action, m.mcpConfig.Configured()),
		MCPConfig:             mcpConfig,
	}

	startCtx, cancelStart := context.WithCancel(authCtx)
	stopReqLink := context.AfterFunc(ctx, cancelStart)
	stopMgrLink := context.AfterFunc(m.managerCtx, cancelStart)
	handle, err := rt.StartSession(startCtx, startReq, callbacks)
	stopReqLink()
	stopMgrLink()
	cancelStart()
	if err != nil {
		sess.hub.Close()
		_ = m.cleanupPinnedSessionWorkspace(pinnedWS)
		releaseSlot()
		if authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(params.AuthSessionID)) {
			return SessionInfo{}, ErrUnauthorized
		}
		m.mu.Lock()
		isClosed := m.closed
		m.mu.Unlock()
		if isClosed {
			return SessionInfo{}, ErrSessionClosed
		}
		if errors.Is(err, ErrAdapterUnavailable) || errors.Is(err, ErrBadRequest) {
			return SessionInfo{}, err
		}
		return SessionInfo{}, errors.New("failed to start agent session")
	}
	if handle == nil {
		sess.hub.Close()
		_ = m.cleanupPinnedSessionWorkspace(pinnedWS)
		releaseSlot()
		return SessionInfo{}, errors.New("failed to start agent session")
	}

	// Publish only if auth, manager, and caller request context are still valid;
	// otherwise close immediately with a fresh bounded teardown context so child
	// process and temp dir clean up and quota reservation is released.
	m.mu.Lock()
	wasClosed := m.closed
	authInvalid := authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(params.AuthSessionID))
	reqCanceled := ctx.Err() != nil
	if wasClosed || authInvalid || reqCanceled {
		m.mu.Unlock()
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		m.closeUnpublishedSession(closeCtx, sess, handle, pinnedWS)
		cancelClose()
		releaseSlot()
		if authInvalid {
			return SessionInfo{}, ErrUnauthorized
		}
		if wasClosed {
			return SessionInfo{}, ErrSessionClosed
		}
		return SessionInfo{}, ctx.Err()
	}
	readyPayload, _ := json.Marshal(struct {
		Adapter     string `json:"adapter"`
		WorkspaceID string `json:"workspaceId,omitempty"`
	}{
		Adapter:     sess.adapterID,
		WorkspaceID: sess.workspaceID,
	})
	sess.handle = handle
	// Publish session.ready strictly BEFORE exposing sess in m.sessions or
	// registering OnTransportClosed so an immediate child exit right after
	// handshake can NEVER close sess.hub ahead of session.ready.
	sess.emitInternal(BridgeEvent{
		Timestamp: now,
		SessionID: sess.id,
		Type:      EventSessionReady,
		Payload:   readyPayload,
	})
	m.sessions[sessionID] = sess
	m.mu.Unlock()

	if notifier, ok := handle.(transportExitNotifier); ok {
		notifier.OnTransportClosed(func() {
			go m.closeSession(context.Background(), sess, "runtime_exited")
		})
	}
	if turnRetirer, ok := handle.(turnScopedTransportRetirer); ok {
		turnRetirer.OnTurnTransportRetire(func(publicTurnID, reason string) {
			go m.closeSessionIfPublicTurnOwns(context.Background(), sess, publicTurnID, reason)
		})
	}

	return SessionInfo{
		SessionID:   sess.id,
		Adapter:     sess.adapterID,
		Action:      sess.action,
		WorkspaceID: sess.workspaceID,
		CreatedAt:   sess.createdAt,
	}, nil
}

func (m *SessionManager) closeUnpublishedSession(ctx context.Context, sess *managedSession, handle SessionHandle, ws pinnedEphemeralWorkspace) {
	sess.mu.Lock()
	sess.closed = true
	sess.ephemeral = pinnedEphemeralWorkspace{}
	sess.mu.Unlock()
	sess.hub.Close()
	_ = handle.Close(ctx)
	_ = m.cleanupPinnedSessionWorkspace(ws)
}

func (m *SessionManager) cleanupSessionWorkspace(dir string) error {
	return m.cleanupPinnedSessionWorkspace(pinnedEphemeralWorkspace{dir: dir})
}

func (m *SessionManager) recordWorkspaceCleanupError(err error) {
	if err == nil {
		return
	}
	scrubbed := m.redactor.scrubString(err.Error())
	log.Printf("agentbridge: warning: failed to remove ephemeral workspace: %s", scrubbed)
	m.mu.Lock()
	m.workspaceCleanupErrors++
	m.lastWorkspaceCleanupErr = scrubbed
	hook := m.onWorkspaceCleanupError
	m.mu.Unlock()
	if hook != nil {
		hook(err)
	}
}

func (m *SessionManager) cleanupPinnedSessionWorkspace(ws pinnedEphemeralWorkspace) error {
	err := removePinnedSessionWorkspace(ws)
	if err == nil {
		return nil
	}
	m.recordWorkspaceCleanupError(err)
	return err
}

// clearConfinedWorkspaceRoot iteratively unlocks and removes every entry inside
// an already-unlocked pinned os.Root without any recursion depth limit or
// path-based os.Chmod. Every traversal and unlink uses openat/unlinkat confined
// to wsRoot (O_NOFOLLOW at every component), holding at most two directory FDs
// open at a time. On Unix, readable/searchable restricted directories (0500,
// 0400, 0600) are unlocked via fchmod on an opened verified directory FD, and
// unreadable directories (0000, 0100) fall back to confined curRoot.Chmod after
// Lstat verifies a non-symlink directory; regular files, hard links, symlinks,
// and special files are NEVER chmodded on Unix. On Windows, directories require
// no chmod for listing or removal, and every file, symlink/reparse point, and
// directory is removed strictly via directory-handle-confined NtCreateFile +
// FileDispositionInfoEx (IGNORE_READONLY_ATTRIBUTE) with same-handle
// FileDispositionInfo fallback — never invoking Go's attribute-clearing
// os.Root.Remove or Root.Chmod.
func clearConfinedWorkspaceRoot(wsRoot *os.Root) error {
	if wsRoot == nil {
		return nil
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}

	stack := []string{"."}
	var dirsToRemove []string

	for len(stack) > 0 {
		rel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		curRoot := wsRoot
		var closeCur bool
		if rel != "." {
			sub, openErr := wsRoot.OpenRoot(rel)
			if openErr != nil {
				recordErr(openErr)
				continue
			}
			curRoot = sub
			closeCur = true
		}

		dirFile, openErr := curRoot.Open(".")
		if openErr != nil {
			recordErr(openErr)
			if closeCur {
				_ = curRoot.Close()
			}
			continue
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			recordErr(readErr)
		}

		for _, ent := range entries {
			name := ent.Name()
			if name == "" || name == "." || name == ".." {
				continue
			}
			if ent.Type()&os.ModeSymlink != 0 {
				recordErr(removeConfinedNonDirEntry(curRoot, name))
				continue
			}
			info, lErr := curRoot.Lstat(name)
			if lErr != nil {
				recordErr(lErr)
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				recordErr(removeConfinedNonDirEntry(curRoot, name))
				continue
			}
			if info.IsDir() {
				if runtime.GOOS != "windows" && info.Mode().Perm()&0o700 != 0o700 {
					if df, err := curRoot.Open(name); err == nil {
						if fi, sErr := df.Stat(); sErr == nil && fi.IsDir() {
							_ = df.Chmod(0o700)
						}
						_ = df.Close()
					} else if errors.Is(err, os.ErrPermission) {
						// Unreadable directory (e.g. 0000/0100) cannot be opened O_RDONLY;
						// unlock strictly confined to curRoot after Lstat confirmed a dir.
						_ = curRoot.Chmod(name, 0o700)
					}
				}
				childRel := name
				if rel != "." {
					childRel = rel + "/" + name
				}
				stack = append(stack, childRel)
				dirsToRemove = append(dirsToRemove, childRel)
				continue
			}
			if info.Mode().IsRegular() {
				recordErr(removeConfinedRegularFile(curRoot, name))
			} else {
				recordErr(removeConfinedNonDirEntry(curRoot, name))
			}
		}

		if closeCur {
			_ = curRoot.Close()
		}
	}

	// Remove unlocked subdirectories strictly bottom-up inside wsRoot so every
	// directory is empty before unlinkat(AT_REMOVEDIR) / NT directory unlink
	// with O(1) open FDs.
	for i := len(dirsToRemove) - 1; i >= 0; i-- {
		recordErr(removeConfinedDirEntry(wsRoot, dirsToRemove[i]))
	}
	return firstErr
}

// removeSessionWorkspace cleans up an ephemeral workspace path using confined
// os.OpenRoot traversal with zero path-based os.Chmod.
func removeSessionWorkspace(dir string) error {
	return removePinnedSessionWorkspace(pinnedEphemeralWorkspace{dir: dir})
}

func (m *SessionManager) ensureEphemeralPool() (string, *os.Root, error) {
	m.mu.Lock()
	if m.ephemeralPool != nil && m.ephemeralPool.root != nil {
		dir, root := m.ephemeralPool.dir, m.ephemeralPool.root
		m.mu.Unlock()
		return dir, root, nil
	}
	m.mu.Unlock()

	rawDir, err := os.MkdirTemp("", "controlhub-agent-ws-pool-*")
	if err != nil {
		return "", nil, fmt.Errorf("create ephemeral workspace pool dir: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(rawDir)
	if err != nil {
		_ = removeEmptyDirConfinedOnWindows(rawDir)
		return "", nil, fmt.Errorf("canonicalize ephemeral workspace pool dir: %w", err)
	}
	cleanDir := filepath.Clean(resolved)
	parentRoot, err := os.OpenRoot(filepath.Dir(cleanDir))
	if err != nil {
		_ = removeEmptyDirConfinedOnWindows(cleanDir)
		return "", nil, fmt.Errorf("pin ephemeral workspace pool parent root: %w", err)
	}
	baseName := filepath.Base(cleanDir)
	dirFD, err := parentRoot.Open(baseName)
	if err != nil {
		_ = removeConfinedDirEntry(parentRoot, baseName)
		_ = parentRoot.Close()
		return "", nil, fmt.Errorf("pin ephemeral workspace pool fd: %w", err)
	}
	poolRoot, err := parentRoot.OpenRoot(baseName)
	if err != nil {
		_ = dirFD.Close()
		_ = removeConfinedDirEntry(parentRoot, baseName)
		_ = parentRoot.Close()
		return "", nil, fmt.Errorf("pin ephemeral workspace pool root: %w", err)
	}

	pool := &ephemeralWorkspacePool{
		dir:        cleanDir,
		baseName:   baseName,
		parentRoot: parentRoot,
		dirFD:      dirFD,
		root:       poolRoot,
	}

	m.mu.Lock()
	if m.ephemeralPool != nil && m.ephemeralPool.root != nil {
		existingDir, existingRoot := m.ephemeralPool.dir, m.ephemeralPool.root
		m.mu.Unlock()
		_ = dirFD.Close()
		_ = poolRoot.Close()
		_ = removeConfinedDirEntry(parentRoot, baseName)
		_ = parentRoot.Close()
		return existingDir, existingRoot, nil
	}
	m.ephemeralPool = pool
	m.mu.Unlock()
	return cleanDir, poolRoot, nil
}

func (m *SessionManager) takeEphemeralPoolIfDrainedLocked() *ephemeralWorkspacePool {
	if !m.closed || m.inFlightTotal != 0 || m.closingTotal != 0 || len(m.sessions) != 0 || m.ephemeralPool == nil {
		return nil
	}
	pool := m.ephemeralPool
	m.ephemeralPool = nil
	m.poolCleanupInFlight = true
	return pool
}

func (m *SessionManager) cleanupEphemeralPool(pool *ephemeralWorkspacePool) {
	if pool == nil {
		return
	}
	defer func() {
		m.mu.Lock()
		m.poolCleanupInFlight = false
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
	}()
	m.mu.Lock()
	hook := m.beforeCleanupEphemeralPool
	m.mu.Unlock()
	if hook != nil {
		hook()
	}
	closeAll := func() {
		if pool.dirFD != nil {
			_ = pool.dirFD.Close()
			pool.dirFD = nil
		}
		if pool.root != nil {
			_ = pool.root.Close()
			pool.root = nil
		}
		if pool.parentRoot != nil {
			_ = pool.parentRoot.Close()
			pool.parentRoot = nil
		}
	}
	if pool.parentRoot == nil || pool.dirFD == nil || pool.baseName == "" {
		closeAll()
		return
	}
	pinnedStat, pinErr := pool.dirFD.Stat()
	curStat, curErr := pool.parentRoot.Lstat(pool.baseName)
	if pool.dirFD != nil {
		_ = pool.dirFD.Close()
		pool.dirFD = nil
	}
	if pool.root != nil {
		_ = pool.root.Close()
		pool.root = nil
	}
	if errors.Is(curErr, os.ErrNotExist) {
		closeAll()
		m.recordWorkspaceCleanupError(errors.New("ephemeral workspace pool missing before removal: directory was renamed or moved"))
		return
	}
	if pinErr != nil || curErr != nil || !os.SameFile(pinnedStat, curStat) {
		closeAll()
		m.recordWorkspaceCleanupError(errors.New("ephemeral workspace pool identity changed before removal: refusing to unlink replacement"))
		return
	}
	if rmErr := removeConfinedDirEntry(pool.parentRoot, pool.baseName); rmErr != nil {
		m.recordWorkspaceCleanupError(rmErr)
	}
	closeAll()
}

// removeEmptyDirConfinedOnWindows removes an empty unpinned directory via
// os.OpenRoot + removeConfinedDirEntry on Windows (never invoking Go's
// attribute-clearing os.Remove/Root.Remove) and via os.Remove on non-Windows.
func removeEmptyDirConfinedOnWindows(dir string) error {
	if runtime.GOOS != "windows" {
		return os.Remove(dir)
	}
	clean := filepath.Clean(dir)
	parent := filepath.Dir(clean)
	base := filepath.Base(clean)
	if parent == "" || base == "" || base == "." || base == ".." || parent == clean {
		return errors.New("invalid empty directory path for confined removal")
	}
	parentRoot, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	return removeConfinedDirEntry(parentRoot, base)
}

// removePinnedSessionWorkspace unlocks and empties an ephemeral workspace
// strictly inside its pinned os.Root / directory FD, verifies that the directory
// entry inside the pinned parent os.Root still refers to the exact same inode
// (via os.SameFile) right before removeConfinedDirEntry so a renamed/moved or
// replaced path is never silently ignored or unlinked, closes child directory
// handles, and removes the verified empty workspace directory node.
func removePinnedSessionWorkspace(ws pinnedEphemeralWorkspace) error {
	closeChildHandles := func() {
		if ws.dirFD != nil {
			_ = ws.dirFD.Close()
			ws.dirFD = nil
		}
		if ws.root != nil {
			_ = ws.root.Close()
			ws.root = nil
		}
	}
	closeAllHandles := func() {
		closeChildHandles()
		if ws.ownsParent && ws.parentRoot != nil {
			_ = ws.parentRoot.Close()
		}
		ws.parentRoot = nil
	}
	if ws.dir == "" {
		closeAllHandles()
		return nil
	}

	root := ws.root
	if root != nil {
		if runtime.GOOS != "windows" {
			if ws.dirFD != nil {
				if err := ws.dirFD.Chmod(0o700); err != nil {
					_ = root.Chmod(".", 0o700)
				}
			} else {
				_ = root.Chmod(".", 0o700)
			}
		}
	} else {
		info, statErr := os.Lstat(ws.dir)
		if errors.Is(statErr, os.ErrNotExist) {
			closeAllHandles()
			return nil
		}
		if statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			opened, openErr := os.OpenRoot(ws.dir)
			if openErr == nil {
				root = opened
				ws.root = opened
				if runtime.GOOS != "windows" {
					_ = root.Chmod(".", 0o700)
				}
			}
		}
	}

	var firstErr error
	if root != nil {
		firstErr = clearConfinedWorkspaceRoot(root)
	}

	// Empty-directory removal is confined inside the bridge-owned 0700 pool root
	// with os.SameFile identity verification right before removeConfinedDirEntry.
	if ws.parentRoot != nil && ws.dirFD != nil && ws.baseName != "" {
		pinnedStat, pinErr := ws.dirFD.Stat()
		curStat, curErr := ws.parentRoot.Lstat(ws.baseName)
		if errors.Is(curErr, os.ErrNotExist) {
			closeAllHandles()
			if firstErr != nil {
				return firstErr
			}
			return errors.New("ephemeral workspace entry missing before removal: directory was renamed or moved")
		}
		if pinErr != nil || curErr != nil || !os.SameFile(pinnedStat, curStat) {
			closeAllHandles()
			if firstErr != nil {
				return firstErr
			}
			return errors.New("ephemeral workspace identity changed before removal: refusing to unlink replacement")
		}
		// Close child dirFD and workspace root BEFORE removing baseName
		// (required on Windows where open handles block directory removal).
		closeChildHandles()
		if err := removeConfinedDirEntry(ws.parentRoot, ws.baseName); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
		closeAllHandles()
		return firstErr
	}

	closeAllHandles()
	if err := removeEmptyDirConfinedOnWindows(ws.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// StartTurn starts a single active turn on sessionID, rejecting concurrent turns
// with ErrTurnInProgress (409).
func (m *SessionManager) StartTurn(ctx context.Context, authSessionID, sessionID string, req TurnStartRequest) (string, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return "", fmt.Errorf("%w: prompt is required", ErrBadRequest)
	}

	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return "", err
	}
	if len(req.Context) > 0 && strings.TrimSpace(string(req.Context)) != "null" {
		if err := ValidateContextEnvelope(sess.action, req.Context); err != nil {
			return "", err
		}
	}

	publicTurnID, idErr := GenerateSessionID("turn_", 8)
	if idErr != nil {
		return "", fmt.Errorf("mint turn id: %w", idErr)
	}

	sess.mu.Lock()
	if sess.closed || sess.retiring {
		sess.mu.Unlock()
		return "", ErrSessionNotFound
	}
	if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
		sess.mu.Unlock()
		return "", ErrUnauthorized
	}
	if sess.turnActive {
		sess.mu.Unlock()
		return "", ErrTurnInProgress
	}
	sess.turnActive = true
	sess.turnStarting = true
	sess.turnGen++
	gen := sess.turnGen
	sess.activeTurnID = publicTurnID
	sess.lastPublicTurnID = publicTurnID
	sess.activeRuntimeTurnID = ""
	sess.turnCancelRequested = false
	sess.turnCancelDelegated = false
	sess.streams.Reset()
	sess.mu.Unlock()

	req.TurnID = publicTurnID
	turnCtx, cancelTurnCtx := context.WithCancel(ctx)
	stopAuthLink := context.AfterFunc(sess.authCtx, cancelTurnCtx)
	runtimeTurnID, err := sess.handle.StartTurn(turnCtx, req)
	stopAuthLink()
	cancelTurnCtx()

	if err != nil || runtimeTurnID == "" {
		// Scope ALL state reads and cleanup strictly to this start generation so a
		// stale failure can never read or interrupt a successor turn's runtime ID.
		sess.mu.Lock()
		sameGen := sess.turnGen == gen
		var cancelTarget string
		var cancelRequested bool
		if sameGen {
			cancelTarget = sess.activeRuntimeTurnID
			if cancelTarget == "" {
				cancelTarget = publicTurnID
			}
			cancelRequested = sess.turnCancelRequested
		}
		sess.mu.Unlock()

		if sameGen && errors.Is(err, errSessionRetired) {
			sess.mu.Lock()
			sess.retiring = true
			turnStillActive := sess.turnActive && sess.turnGen == gen && !sess.closed
			sess.mu.Unlock()
			if !turnStillActive {
				// EventTurnFailed already emitted and cleared turnActive; retire the
				// managed session synchronously now (strictly after turn.failed) so
				// an immediate follow-up StartTurn sees ErrSessionNotFound cleanly.
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
				m.closeSession(closeCtx, sess, "runtime_exited")
				closeCancel()
			}
			// Otherwise the runtime adapter has claimed retirement and will emit
			// turn.failed before invoking OnTransportClosed; do NOT close the
			// managed session ahead of in-flight turn.failed.
			if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
				return "", ErrUnauthorized
			}
			return "", errSessionRetired
		}

		ambiguousStart := errors.Is(err, errTurnStartAmbiguous) || errors.Is(err, ErrSessionClosed) || (err == nil && runtimeTurnID == "")
		if sameGen && ambiguousStart {
			// Unusable/ambiguous start reply: retire the session fail-closed ONLY
			// if this start generation still owns the active turn.
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			m.closeSessionIfTurnOwns(closeCtx, sess, gen, "turn_start_ambiguous")
			closeCancel()
			if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
				return "", ErrUnauthorized
			}
			return "", errors.New("failed to start agent turn")
		}

		if sameGen && !errors.Is(err, errTurnStartRejected) && (ctx.Err() != nil || sess.authCtx.Err() != nil || cancelRequested) {
			cancelCtx, cancel := context.WithTimeout(context.Background(), turnDisconnectCancelTimeout)
			cancelErr := cancelHandleTurn(cancelCtx, sess.handle, cancelTarget, publicTurnID)
			cancel()
			if cancelErr != nil && !errors.Is(cancelErr, errNoActiveTurn) {
				if errors.Is(cancelErr, errSessionRetired) {
					if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
						return "", ErrUnauthorized
					}
					return "", errSessionRetired
				}
				// Retire ONLY if this turn generation still owns the session
				// (never closing a session after turn 1 completed and turn 2 started).
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
				m.closeSessionIfTurnOwns(closeCtx, sess, gen, "turn_cancel_failed")
				closeCancel()
				if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
					return "", ErrUnauthorized
				}
				return "", errors.New("failed to start agent turn")
			}
		}

		sess.mu.Lock()
		if sess.turnGen == gen {
			sess.turnActive = false
			sess.turnStarting = false
			sess.activeTurnID = ""
			sess.activeRuntimeTurnID = ""
			sess.turnCancelRequested = false
			sess.turnCancelDelegated = false
			sess.streams.Reset()
			cancelDec := ApprovalDecision{Decision: ApprovalCancel}
			for id, p := range sess.approvals {
				if p.gen == gen {
					delete(sess.approvals, id)
					sess.emitApprovalResolved(p.id, p.turnID, cancelDec)
					p.resCh <- approvalOutcome{dec: cancelDec, err: ErrApprovalCanceled}
				}
			}
		}
		sess.mu.Unlock()
		if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
			return "", ErrUnauthorized
		}
		return "", errors.New("failed to start agent turn")
	}

	var needCancel bool
	sess.mu.Lock()
	if sess.turnGen == gen && sess.turnActive {
		sess.turnStarting = false
		sess.activeRuntimeTurnID = runtimeTurnID
		needCancel = !sess.turnCancelDelegated && (sess.turnCancelRequested || ctx.Err() != nil || sess.authCtx.Err() != nil)
		if needCancel {
			sess.turnCancelRequested = true
			sess.turnCancelDelegated = true
			sess.cancelPendingApprovalsLocked(gen, true)
		}
	}
	sess.mu.Unlock()

	if needCancel {
		cancelCtx, cancel := context.WithTimeout(context.Background(), turnDisconnectCancelTimeout)
		cancelErr := cancelHandleTurn(cancelCtx, sess.handle, runtimeTurnID, publicTurnID)
		cancel()
		if cancelErr != nil && !errors.Is(cancelErr, errNoActiveTurn) && !errors.Is(cancelErr, errSessionRetired) {
			// Retire ONLY if this turn generation still owns the session so a
			// late interrupt error cannot tear down a successor turn.
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			m.closeSessionIfTurnOwns(closeCtx, sess, gen, "turn_cancel_failed")
			closeCancel()
		}
	}

	return publicTurnID, nil
}

// CancelTurn interrupts any active turn and cancels pending approvals fail-closed
// strictly AFTER the runtime adapter accepts cancellation (or reports an
// ambiguous/retired state), so a definite pre-enqueue caller cancel/deadline
// preserves active turn state and pending approvals.
func (m *SessionManager) CancelTurn(ctx context.Context, authSessionID, sessionID string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return false, ErrSessionNotFound
	}
	gen := sess.turnGen
	active := sess.turnActive
	wasStarting := sess.turnStarting
	cancelPublicTurnID := sess.activeTurnID
	cancelRuntimeTurnID := sess.activeRuntimeTurnID
	cancelTarget := cancelRuntimeTurnID
	if cancelTarget == "" {
		cancelTarget = cancelPublicTurnID
	}
	handle := sess.handle
	if !active || cancelTarget == "" {
		canceledApprovals := sess.cancelPendingApprovalsLocked(0, false)
		sess.mu.Unlock()
		return canceledApprovals > 0, nil
	}
	sess.mu.Unlock()

	cancelErr := cancelHandleTurn(ctx, handle, cancelRuntimeTurnID, cancelPublicTurnID)
	if errors.Is(cancelErr, errNoActiveTurn) {
		var retryTarget string
		sess.mu.Lock()
		if !sess.closed && sess.turnGen == gen && sess.turnActive {
			if sess.turnStarting {
				// StartTurn has not yet finished installing/binding this turn in
				// the adapter. Record the cancel request so StartTurn cancels
				// immediately once runtimeTurnID binds.
				sess.turnCancelRequested = true
				sess.turnCancelDelegated = false
				sess.cancelPendingApprovalsLocked(gen, true)
				sess.mu.Unlock()
				return true, nil
			}
			if wasStarting && sess.activeRuntimeTurnID != "" {
				// StartTurn finished binding while our pre-install CancelTurn
				// returned errNoActiveTurn; retry once against the bound ID.
				retryTarget = sess.activeRuntimeTurnID
			}
		}
		if retryTarget == "" {
			canceledApprovals := 0
			if !sess.closed && sess.turnGen == gen {
				canceledApprovals = sess.cancelPendingApprovalsLocked(gen, true)
			}
			sess.mu.Unlock()
			return canceledApprovals > 0, nil
		}
		sess.mu.Unlock()
		cancelErr = cancelHandleTurn(ctx, handle, retryTarget, cancelPublicTurnID)
	}

	if cancelErr != nil {
		if errors.Is(cancelErr, errNoActiveTurn) {
			sess.mu.Lock()
			canceledApprovals := 0
			if !sess.closed && sess.turnGen == gen {
				canceledApprovals = sess.cancelPendingApprovalsLocked(gen, true)
			}
			sess.mu.Unlock()
			return canceledApprovals > 0, nil
		}
		if errors.Is(cancelErr, errSessionRetired) {
			sess.mu.Lock()
			if !sess.closed && sess.turnGen == gen && sess.turnActive {
				sess.turnCancelRequested = true
				sess.cancelPendingApprovalsLocked(gen, true)
			}
			sess.mu.Unlock()
			// Adapter retirement is already in progress (draining turnWG to
			// publish turn.failed before OnTransportClosed). Do NOT close the
			// managed session ahead of turn.failed!
			return false, errSessionRetired
		}
		if errors.Is(cancelErr, errTurnInterruptAmbiguous) {
			sess.mu.Lock()
			if !sess.closed && sess.turnGen == gen && sess.turnActive {
				sess.turnCancelRequested = true
				sess.cancelPendingApprovalsLocked(gen, true)
			}
			sess.mu.Unlock()
			// Ambiguous interrupt outcome: retire cleanly while this generation
			// still owns the session so the session is never stranded busy.
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			m.closeSessionIfTurnOwns(closeCtx, sess, gen, "turn_cancel_ambiguous")
			closeCancel()
			return false, errors.New("failed to cancel active turn")
		}
		if errors.Is(cancelErr, context.Canceled) || errors.Is(cancelErr, context.DeadlineExceeded) {
			// Definite pre-enqueue caller cancellation/deadline: preserve
			// sess.turnCancelRequested and pending approvals on the running turn.
			return false, cancelErr
		}
		return false, errors.New("failed to cancel active turn")
	}

	sess.mu.Lock()
	if !sess.closed && sess.turnGen == gen && sess.turnActive {
		sess.turnCancelRequested = true
		sess.turnCancelDelegated = true
		sess.cancelPendingApprovalsLocked(gen, true)
	}
	sess.mu.Unlock()
	return true, nil
}

func (s *managedSession) cancelPendingApprovalsLocked(gen uint64, filterGen bool) int {
	dec := ApprovalDecision{Decision: ApprovalCancel}
	canceled := 0
	for id, p := range s.approvals {
		if filterGen && p.gen != gen {
			continue
		}
		delete(s.approvals, id)
		s.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{dec: dec, err: ErrApprovalCanceled}
		canceled++
	}
	return canceled
}

// ResolveApproval delivers an operator's explicit decision to a pending
// RequestApproval call and publishes approval.resolved atomically under sess.mu
// BEFORE waking the waiting runtime goroutine.
func (m *SessionManager) ResolveApproval(authSessionID, sessionID, approvalID string, decision ApprovalDecision) (ApprovalDecision, error) {
	switch decision.Decision {
	case ApprovalApprove, ApprovalDecline, ApprovalCancel:
	default:
		return ApprovalDecision{}, fmt.Errorf("%w: unsupported approval decision %q", ErrBadRequest, string(decision.Decision))
	}

	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return ApprovalDecision{}, err
	}

	// Sample now AND check synchronous auth validity INSIDE sess.mu so a queued
	// request can never approve past its deadline or after auth idle/absolute expiry.
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrSessionNotFound
	}
	if sess.authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID)) {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrUnauthorized
	}
	now := m.now().UTC()
	if !sess.turnActive {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	pending, ok := sess.approvals[approvalID]
	if !ok || pending.gen != sess.turnGen || sess.turnCancelRequested {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	if !now.Before(pending.deadline) {
		delete(sess.approvals, approvalID)
		timeoutDec := ApprovalDecision{Decision: ApprovalDecline}
		if len(pending.options) > 0 {
			timeoutDec = ApprovalDecision{Decision: ApprovalCancel}
		}
		// Publish approval.resolved under sess.mu BEFORE waking the runtime and
		// BEFORE closeSession can mark closed/close hub (hub.mu is a strict leaf lock).
		sess.emitApprovalResolved(approvalID, pending.turnID, timeoutDec)
		pending.resCh <- approvalOutcome{dec: timeoutDec, err: ErrApprovalTimeout}
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	effectivePublic, resolveErr := resolveApprovalDecision(pending.options, decision)
	if resolveErr != nil {
		sess.mu.Unlock()
		return ApprovalDecision{}, resolveErr
	}
	delete(sess.approvals, approvalID)
	turnID := pending.turnID
	runtimeDecision := effectivePublic
	if effectivePublic.OptionID != "" {
		if rawID, mapped := pending.rawOptionIDs[effectivePublic.OptionID]; mapped {
			runtimeDecision.OptionID = rawID
		}
	}
	// Publish approval.resolved BEFORE sending on pending.resCh so SSE strictly
	// orders approval.resolved ahead of any subsequent runtime event (e.g. turn.completed).
	sess.emitApprovalResolved(approvalID, turnID, effectivePublic)
	pending.resCh <- approvalOutcome{dec: runtimeDecision, err: nil}
	sess.mu.Unlock()

	return effectivePublic, nil
}

func resolveApprovalDecision(offered []ApprovalOption, decision ApprovalDecision) (ApprovalDecision, error) {
	if decision.Decision == ApprovalCancel {
		return ApprovalDecision{Decision: ApprovalCancel}, nil
	}
	if len(offered) == 0 {
		if decision.OptionID != "" {
			return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
		}
		return ApprovalDecision{Decision: decision.Decision}, nil
	}

	switch decision.Decision {
	case ApprovalApprove:
		if decision.OptionID != "" {
			opt, ok := findApprovalOption(offered, decision.OptionID)
			if !ok {
				return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
			}
			if opt.Kind != "allow_once" && opt.Kind != "allow_always" {
				return ApprovalDecision{}, fmt.Errorf("%w: optionId %q is not an allow option", ErrBadRequest, decision.OptionID)
			}
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: opt.OptionID}, nil
		}
		if opt, ok := firstApprovalOptionByKind(offered, "allow_once"); ok {
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: opt.OptionID}, nil
		}
		return ApprovalDecision{}, fmt.Errorf("%w: no default allow_once option available; specify optionId explicitly", ErrBadRequest)

	case ApprovalDecline:
		if decision.OptionID != "" {
			opt, ok := findApprovalOption(offered, decision.OptionID)
			if !ok {
				return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
			}
			if opt.Kind != "reject_once" && opt.Kind != "reject_always" {
				return ApprovalDecision{}, fmt.Errorf("%w: optionId %q is not a reject option", ErrBadRequest, decision.OptionID)
			}
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: opt.OptionID}, nil
		}
		// Prefer reject_once; NEVER silently escalate to reject_always. When no
		// reject_once option exists, transition to a single effective cancel outcome
		// so HTTP 200, SSE approval.resolved, and ACP wire reply agree 100%.
		if opt, ok := firstApprovalOptionByKind(offered, "reject_once"); ok {
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: opt.OptionID}, nil
		}
		return ApprovalDecision{Decision: ApprovalCancel}, nil

	default:
		return ApprovalDecision{}, fmt.Errorf("%w: unsupported approval decision %q", ErrBadRequest, string(decision.Decision))
	}
}

// SubscribeEvents attaches an SSE client to sessionID's EventHub with replay,
// including bounded replay of recently closed sessions owned by authSessionID.
func (m *SessionManager) SubscribeEvents(authSessionID, sessionID string, afterSeq uint64) ([]BridgeEvent, *eventSubscription, bool, *EventHub, error) {
	var hub *EventHub
	m.mu.Lock()
	if sess, ok := m.sessions[sessionID]; ok {
		if sess.ownerAuthSessionID == authSessionID {
			hub = sess.hub
		}
	} else {
		now := m.now()
		m.pruneClosedReplaysLocked(now)
		if entry, ok := m.closedReplays[sessionID]; ok && entry.ownerAuthSessionID == authSessionID {
			if !m.closed && (m.isAuthValid == nil || m.isAuthValid(authSessionID)) {
				hub = entry.hub
			} else {
				m.purgeClosedReplaysForAuthLocked(authSessionID)
			}
		}
	}
	m.mu.Unlock()
	if hub == nil {
		return nil, nil, false, nil, ErrSessionNotFound
	}
	replay, sub, closed, subErr := hub.Subscribe(afterSeq)
	if subErr != nil {
		return nil, nil, false, nil, subErr
	}
	return replay, sub, closed, hub, nil
}

// DeleteSession closes and removes a single session owned by authSessionID.
func (m *SessionManager) DeleteSession(ctx context.Context, authSessionID, sessionID string) error {
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return err
	}
	m.closeSession(ctx, sess, "deleted")
	return nil
}

// CloseByAuthSession closes every active session owned by authSessionID and
// joins any in-flight CreateSession calls for that auth session (bounded by ctx).
func (m *SessionManager) CloseByAuthSession(ctx context.Context, authSessionID, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	stopWake := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	for {
		m.mu.Lock()
		m.purgeClosedReplaysForAuthLocked(authSessionID)
		var targets []*managedSession
		for _, sess := range m.sessions {
			if sess.ownerAuthSessionID != authSessionID {
				continue
			}
			sess.suppressReplay = true
			if !sess.closing {
				targets = append(targets, sess)
			}
		}
		if len(targets) == 0 {
			if (m.inFlightByAuth[authSessionID] == 0 && m.closingByAuth[authSessionID] == 0) || ctx.Err() != nil {
				m.purgeClosedReplaysForAuthLocked(authSessionID)
				m.mu.Unlock()
				return
			}
			m.inFlightCond.Wait()
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		for _, sess := range targets {
			m.closeSessionWithReplay(ctx, sess, reason, false)
		}
	}
}

// CloseAll closes all active sessions across all auth sessions (used on shutdown),
// marks the SessionManager closed so no concurrent StartSession can publish, and
// joins all in-flight startups and in-progress session closes (bounded by ctx).
func (m *SessionManager) CloseAll(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.closed = true
	m.clearAllClosedReplaysLocked()
	m.managerCancel()
	m.mu.Unlock()

	stopWake := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	for {
		m.mu.Lock()
		m.clearAllClosedReplaysLocked()
		targets := make([]*managedSession, 0, len(m.sessions))
		for _, sess := range m.sessions {
			sess.suppressReplay = true
			if !sess.closing {
				targets = append(targets, sess)
			}
		}
		if len(targets) == 0 {
			if (m.inFlightTotal == 0 && m.closingTotal == 0 && !m.poolCleanupInFlight) || ctx.Err() != nil {
				m.clearAllClosedReplaysLocked()
				pool := m.takeEphemeralPoolIfDrainedLocked()
				m.mu.Unlock()
				m.cleanupEphemeralPool(pool)
				return
			}
			m.inFlightCond.Wait()
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		for _, sess := range targets {
			m.closeSessionWithReplay(ctx, sess, reason, false)
		}
	}
}

func (m *SessionManager) getOwnedSession(authSessionID, sessionID string) (*managedSession, error) {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if ok && (sess.ownerAuthSessionID != authSessionID || sess.closing) {
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return nil, ErrSessionNotFound
	}
	return sess, nil
}

func (m *SessionManager) closeSession(ctx context.Context, sess *managedSession, reason string) {
	m.closeSessionWithReplay(ctx, sess, reason, true)
}

func (m *SessionManager) closeSessionWithReplay(ctx context.Context, sess *managedSession, reason string, retainReplay bool) {
	// Mark sess closing atomically under m.mu -> sess.mu so concurrent mutations
	// fail fast and double-close is idempotent, while keeping sess in m.sessions
	// (holding its active quota slot and allowing SSE subscription) until handle
	// and workspace cleanup complete.
	m.mu.Lock()
	if cur, ok := m.sessions[sess.id]; !ok || cur != sess || sess.closing {
		if ok && cur == sess && !retainReplay {
			sess.suppressReplay = true
		}
		m.mu.Unlock()
		return
	}
	sess.closing = true
	if !retainReplay {
		sess.suppressReplay = true
	}
	m.closingTotal++
	m.closingByAuth[sess.ownerAuthSessionID]++
	dec := ApprovalDecision{Decision: ApprovalCancel}
	sess.mu.Lock()
	sess.closed = true
	sess.turnActive = false
	sess.turnStarting = false
	sess.activeTurnID = ""
	sess.activeRuntimeTurnID = ""
	sess.turnCancelRequested = false
	sess.turnCancelDelegated = false
	sess.streams.Reset()
	// Emit fail-closed approval resolutions while holding sess.mu before waking
	// runtimes and before closing the handle/hub.
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
		sess.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{dec: dec, err: ErrSessionClosed}
	}
	sess.mu.Unlock()
	m.mu.Unlock()

	m.finishCloseSession(ctx, sess, reason, retainReplay)
}

// closeSessionIfTurnOwns atomically verifies under m.mu -> sess.mu that gen
// still owns the active turn on sess before retiring the session, preventing
// late interrupt/reconcile failures from closing a session after the old turn
// completed and a successor turn started.
func (m *SessionManager) closeSessionIfTurnOwns(ctx context.Context, sess *managedSession, gen uint64, reason string) bool {
	m.mu.Lock()
	if cur, ok := m.sessions[sess.id]; !ok || cur != sess || sess.closing {
		m.mu.Unlock()
		return false
	}
	sess.mu.Lock()
	if sess.closed || sess.turnGen != gen || !sess.turnActive {
		sess.mu.Unlock()
		m.mu.Unlock()
		return false
	}
	sess.closing = true
	m.closingTotal++
	m.closingByAuth[sess.ownerAuthSessionID]++
	dec := ApprovalDecision{Decision: ApprovalCancel}
	sess.closed = true
	sess.turnActive = false
	sess.turnStarting = false
	sess.activeTurnID = ""
	sess.activeRuntimeTurnID = ""
	sess.turnCancelRequested = false
	sess.turnCancelDelegated = false
	sess.streams.Reset()
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
		sess.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{dec: dec, err: ErrSessionClosed}
	}
	sess.mu.Unlock()
	m.mu.Unlock()

	m.finishCloseSession(ctx, sess, reason, true)
	return true
}

// closeSessionIfPublicTurnOwns atomically verifies under m.mu -> sess.mu that
// publicTurnID still owns sess (either active OR the most recent turn with no
// successor started yet) before retiring the session, eliminating both
// successor-turn clobbering and detached-retirement vs disconnect-cleanup races.
func (m *SessionManager) closeSessionIfPublicTurnOwns(ctx context.Context, sess *managedSession, publicTurnID, reason string) bool {
	if publicTurnID == "" {
		m.closeSession(ctx, sess, reason)
		return true
	}
	m.mu.Lock()
	if cur, ok := m.sessions[sess.id]; !ok || cur != sess || sess.closing {
		m.mu.Unlock()
		return false
	}
	sess.mu.Lock()
	owns := (sess.turnActive && sess.activeTurnID == publicTurnID) ||
		(!sess.turnActive && sess.lastPublicTurnID == publicTurnID)
	if sess.closed || !owns {
		sess.mu.Unlock()
		m.mu.Unlock()
		return false
	}
	sess.closing = true
	m.closingTotal++
	m.closingByAuth[sess.ownerAuthSessionID]++
	dec := ApprovalDecision{Decision: ApprovalCancel}
	sess.closed = true
	sess.turnActive = false
	sess.turnStarting = false
	sess.activeTurnID = ""
	sess.activeRuntimeTurnID = ""
	sess.turnCancelRequested = false
	sess.turnCancelDelegated = false
	sess.streams.Reset()
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
		sess.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{dec: dec, err: ErrSessionClosed}
	}
	sess.mu.Unlock()
	m.mu.Unlock()

	m.finishCloseSession(ctx, sess, reason, true)
	return true
}

func (m *SessionManager) finishCloseSession(ctx context.Context, sess *managedSession, reason string, retainReplay bool) {
	closedPayload, _ := json.Marshal(struct {
		Reason string `json:"reason"`
	}{
		Reason: reason,
	})

	// Atomically transition out of m.sessions, release reservedByAuth quota,
	// install bounded closedReplays, publish session.closed, and close the hub
	// inside ONE m.mu critical section AFTER handle + workspace cleanup complete
	// so any caller observing session.closed immediately sees the freed quota.
	defer func() {
		m.mu.Lock()
		if cur, ok := m.sessions[sess.id]; ok && cur == sess {
			delete(m.sessions, sess.id)
		}
		if n := m.reservedByAuth[sess.ownerAuthSessionID]; n <= 1 {
			delete(m.reservedByAuth, sess.ownerAuthSessionID)
		} else {
			m.reservedByAuth[sess.ownerAuthSessionID] = n - 1
		}
		if retainReplay && !sess.suppressReplay {
			m.retainClosedReplayLocked(sess, m.now())
		}
		m.closingTotal--
		if n := m.closingByAuth[sess.ownerAuthSessionID]; n <= 1 {
			delete(m.closingByAuth, sess.ownerAuthSessionID)
		} else {
			m.closingByAuth[sess.ownerAuthSessionID] = n - 1
		}
		pool := m.takeEphemeralPoolIfDrainedLocked()
		m.inFlightCond.Broadcast()
		sess.emitInternal(BridgeEvent{
			Timestamp: m.now().UTC(),
			SessionID: sess.id,
			Type:      EventSessionClosed,
			Payload:   closedPayload,
		})
		sess.hub.Close()
		m.mu.Unlock()
		m.cleanupEphemeralPool(pool)
	}()

	if sess.handle != nil {
		_ = sess.handle.Close(ctx)
	}
	sess.mu.Lock()
	ephemeralWS := sess.ephemeral
	sess.ephemeral = pinnedEphemeralWorkspace{}
	sess.mu.Unlock()
	_ = m.cleanupPinnedSessionWorkspace(ephemeralWS)
}

func (m *SessionManager) pruneClosedReplaysLocked(now time.Time) {
	if len(m.closedReplays) == 0 {
		m.closedReplayOrder = nil
		return
	}
	kept := m.closedReplayOrder[:0]
	for _, id := range m.closedReplayOrder {
		entry, ok := m.closedReplays[id]
		if !ok {
			continue
		}
		if now.Sub(entry.closedAt) >= closedReplayTTL {
			delete(m.closedReplays, id)
			continue
		}
		kept = append(kept, id)
	}
	m.closedReplayOrder = kept
}

func (m *SessionManager) retainClosedReplayLocked(sess *managedSession, now time.Time) {
	if m.closed || sess == nil || sess.hub == nil {
		return
	}
	if m.isAuthValid != nil && !m.isAuthValid(sess.ownerAuthSessionID) {
		return
	}
	if sess.authCtx != nil && sess.authCtx.Err() != nil {
		return
	}
	m.pruneClosedReplaysLocked(now)
	if m.closedReplays == nil {
		m.closedReplays = make(map[string]*closedSessionReplay)
	}
	// Bound retained closed replays per owning auth session.
	authCount := 0
	for _, entry := range m.closedReplays {
		if entry.ownerAuthSessionID == sess.ownerAuthSessionID {
			authCount++
		}
	}
	if authCount >= maxClosedReplaysPerAuth {
		kept := m.closedReplayOrder[:0]
		for _, id := range m.closedReplayOrder {
			entry, ok := m.closedReplays[id]
			if !ok {
				continue
			}
			if authCount >= maxClosedReplaysPerAuth && entry.ownerAuthSessionID == sess.ownerAuthSessionID {
				delete(m.closedReplays, id)
				authCount--
				continue
			}
			kept = append(kept, id)
		}
		m.closedReplayOrder = kept
	}
	// Bound total retained closed replays globally.
	if len(m.closedReplays) >= maxClosedReplaysTotal {
		kept := m.closedReplayOrder[:0]
		for _, id := range m.closedReplayOrder {
			if _, ok := m.closedReplays[id]; !ok {
				continue
			}
			if len(m.closedReplays) >= maxClosedReplaysTotal {
				delete(m.closedReplays, id)
				continue
			}
			kept = append(kept, id)
		}
		m.closedReplayOrder = kept
	}
	m.closedReplays[sess.id] = &closedSessionReplay{
		sessionID:          sess.id,
		ownerAuthSessionID: sess.ownerAuthSessionID,
		hub:                sess.hub,
		closedAt:           now,
	}
	m.closedReplayOrder = append(m.closedReplayOrder, sess.id)
}

func (m *SessionManager) purgeClosedReplaysForAuthLocked(authSessionID string) {
	if len(m.closedReplays) == 0 {
		m.closedReplayOrder = nil
		return
	}
	kept := m.closedReplayOrder[:0]
	for _, id := range m.closedReplayOrder {
		entry, ok := m.closedReplays[id]
		if !ok {
			continue
		}
		if entry.ownerAuthSessionID == authSessionID {
			delete(m.closedReplays, id)
			continue
		}
		kept = append(kept, id)
	}
	m.closedReplayOrder = kept
}

func (m *SessionManager) clearAllClosedReplaysLocked() {
	m.closedReplays = make(map[string]*closedSessionReplay)
	m.closedReplayOrder = nil
}

func (s *managedSession) prepareInternalEvent(ev BridgeEvent) BridgeEvent {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.manager.now().UTC()
	}
	ev.SessionID = s.id
	ev.TurnID = s.manager.redactor.scrubString(ev.TurnID)
	ev.StreamSource = ""
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	} else {
		ev.Payload = s.manager.redactor.scrubJSON(ev.Payload)
	}
	return ev
}

func (s *managedSession) emitInternal(ev BridgeEvent) {
	s.hub.Publish(s.prepareInternalEvent(ev))
}

type flushedDelta struct {
	kind  EventType
	delta string
}

func rewritePayloadTurnID(raw json.RawMessage, publicTurnID string) json.RawMessage {
	if len(raw) == 0 || publicTurnID == "" {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	if _, exists := obj["turnId"]; !exists {
		return raw
	}
	encodedID, err := json.Marshal(publicTurnID)
	if err != nil {
		return raw
	}
	obj["turnId"] = encodedID
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return json.RawMessage(out)
}

func (s *managedSession) emitFromRuntime(ev BridgeEvent) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}

	var flushed []flushedDelta
	if ev.Type != EventSessionReady && ev.Type != EventSessionClosed {
		if !s.turnActive || s.activeTurnID == "" {
			s.mu.Unlock()
			return
		}
		if ev.TurnID != "" {
			// NEVER allow an incoming event to claim activeRuntimeTurnID before
			// StartTurn binds it. Events must match the exact minted publicTurnID
			// or the authoritative runtimeTurnID returned by StartTurn.
			matchesPublic := ev.TurnID == s.activeTurnID
			matchesRuntime := s.activeRuntimeTurnID != "" && ev.TurnID == s.activeRuntimeTurnID
			if !matchesPublic && !matchesRuntime {
				s.mu.Unlock()
				return
			}
		}
		publicTurnID := s.activeTurnID
		ev.TurnID = publicTurnID
		ev.Payload = rewritePayloadTurnID(ev.Payload, publicTurnID)

		switch ev.Type {
		case EventMessageDelta, EventReasoningDelta:
			streamKey := publicTurnID + "|message"
			if ev.Type == EventReasoningDelta {
				source := ev.StreamSource
				if source == "" {
					source = "default"
				}
				streamKey = publicTurnID + "|reasoning|" + source
			}
			var p struct {
				Delta string `json:"delta"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil {
				safe := s.streams.Delta(streamKey, p.Delta)
				if safe == "" {
					s.mu.Unlock()
					return
				}
				ev.Payload = mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: safe})
			}

		case EventTurnCompleted, EventTurnFailed:
			for _, entry := range s.streams.FlushPrefix(publicTurnID + "|reasoning|") {
				flushed = append(flushed, flushedDelta{kind: EventReasoningDelta, delta: entry.Text})
			}
			if tail := s.streams.Flush(publicTurnID + "|message"); tail != "" {
				flushed = append(flushed, flushedDelta{kind: EventMessageDelta, delta: tail})
			}
			s.streams.Reset()
			// Fail closed any pending approvals still open for this turn generation,
			// emitting approval.resolved before waking waiters or publishing terminal turn event.
			cancelDec := ApprovalDecision{Decision: ApprovalCancel}
			for id, p := range s.approvals {
				if p.gen == s.turnGen {
					delete(s.approvals, id)
					s.emitApprovalResolved(p.id, p.turnID, cancelDec)
					p.resCh <- approvalOutcome{dec: cancelDec, err: ErrApprovalCanceled}
				}
			}
			s.turnActive = false
			s.turnStarting = false
			s.activeTurnID = ""
			s.activeRuntimeTurnID = ""
			s.turnCancelRequested = false
			s.turnCancelDelegated = false
		}
	}
	for _, item := range flushed {
		s.emitInternal(BridgeEvent{
			Timestamp: s.manager.now().UTC(),
			SessionID: s.id,
			TurnID:    ev.TurnID,
			Type:      item.kind,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: item.delta}),
		})
	}
	s.emitInternal(ev)
	s.mu.Unlock()
}

func (s *managedSession) requestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	approvalID, err := GenerateSessionID("appr_", 8)
	if err != nil {
		return ApprovalDecision{Decision: ApprovalCancel}, fmt.Errorf("mint approval id: %w", err)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrSessionClosed
	}
	if !s.turnActive || s.turnCancelRequested || ctx.Err() != nil || s.authCtx.Err() != nil || (s.manager.isAuthValid != nil && !s.manager.isAuthValid(s.ownerAuthSessionID)) {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
	}
	if req.TurnID != "" {
		matchesPublic := req.TurnID == s.activeTurnID
		matchesRuntime := s.activeRuntimeTurnID != "" && req.TurnID == s.activeRuntimeTurnID
		if !matchesPublic && !matchesRuntime {
			s.mu.Unlock()
			return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
		}
	}
	turnID := s.activeTurnID
	gen := s.turnGen
	opts := make([]ApprovalOption, len(req.Options))
	rawOptionIDs := make(map[string]string, len(req.Options))
	for i, opt := range req.Options {
		publicOptID := fmt.Sprintf("opt-%d", i+1)
		opts[i] = ApprovalOption{
			OptionID: publicOptID,
			Name:     s.manager.redactor.scrubString(opt.Name),
			Kind:     opt.Kind,
		}
		rawOptionIDs[publicOptID] = opt.OptionID
	}

	now := s.manager.now().UTC()
	payload, marshalErr := json.Marshal(struct {
		ApprovalID string           `json:"approvalId"`
		Kind       ApprovalKind     `json:"kind"`
		Title      string           `json:"title"`
		Detail     string           `json:"detail,omitempty"`
		Command    string           `json:"command,omitempty"`
		Cwd        string           `json:"cwd,omitempty"`
		Options    []ApprovalOption `json:"options,omitempty"`
	}{
		ApprovalID: approvalID,
		Kind:       req.Kind,
		Title:      req.Title,
		Detail:     req.Detail,
		Command:    req.Command,
		Cwd:        req.Cwd,
		Options:    opts,
	})
	if marshalErr != nil {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
	}
	approvalEvent := s.prepareInternalEvent(BridgeEvent{
		Timestamp: now,
		SessionID: s.id,
		TurnID:    turnID,
		Type:      EventApprovalRequested,
		Payload:   payload,
	})
	// Fail closed BEFORE registering in s.approvals or emitting approval.requested
	// if the final scrubbed event would exceed EventHub's single-event limit and
	// get replaced with {"truncated":true} (leaving the approval unresolvable).
	if bridgeEventSize(approvalEvent) > s.hub.MaxEventBytes() {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
	}

	pending := &pendingApproval{
		id:           approvalID,
		turnID:       turnID,
		gen:          gen,
		deadline:     now.Add(s.manager.approvalTimeout),
		options:      opts,
		rawOptionIDs: rawOptionIDs,
		resCh:        make(chan approvalOutcome, 1),
	}
	s.approvals[approvalID] = pending

	// Publish approval.requested BEFORE releasing s.mu (hub.mu is strictly below
	// s.mu in lock order) so approval.requested always precedes approval.resolved.
	s.hub.Publish(approvalEvent)
	s.mu.Unlock()

	timer := time.NewTimer(s.manager.approvalTimeout)
	defer timer.Stop()

	timeoutDec := ApprovalDecision{Decision: ApprovalDecline}
	if len(opts) > 0 {
		timeoutDec = ApprovalDecision{Decision: ApprovalCancel}
	}

	select {
	case out := <-pending.resCh:
		return out.dec, out.err
	case <-timer.C:
		return s.resolvePendingInternal(pending, gen, timeoutDec, ErrApprovalTimeout)
	case <-ctx.Done():
		return s.resolvePendingInternal(pending, gen, ApprovalDecision{Decision: ApprovalCancel}, ctx.Err())
	case <-s.authCtx.Done():
		return s.resolvePendingInternal(pending, gen, ApprovalDecision{Decision: ApprovalCancel}, ErrSessionClosed)
	}
}

func (s *managedSession) resolvePendingInternal(pending *pendingApproval, gen uint64, dec ApprovalDecision, resolveErr error) (ApprovalDecision, error) {
	s.mu.Lock()
	cur, ok := s.approvals[pending.id]
	if !ok || cur != pending || s.turnGen != gen || !s.turnActive {
		s.mu.Unlock()
		// Another resolver (ResolveApproval, CancelTurn, or closeSession) won the
		// mutex first and already delivered the single winning outcome to resCh.
		select {
		case out := <-pending.resCh:
			return out.dec, out.err
		default:
			return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
		}
	}
	delete(s.approvals, pending.id)
	turnID := pending.turnID
	s.emitApprovalResolved(pending.id, turnID, dec)
	s.mu.Unlock()

	return dec, resolveErr
}

func (s *managedSession) emitApprovalResolved(approvalID, turnID string, dec ApprovalDecision) {
	payload, _ := json.Marshal(struct {
		ApprovalID string               `json:"approvalId"`
		Decision   ApprovalDecisionKind `json:"decision"`
		OptionID   string               `json:"optionId,omitempty"`
	}{
		ApprovalID: approvalID,
		Decision:   dec.Decision,
		OptionID:   dec.OptionID,
	})
	s.emitInternal(BridgeEvent{
		Timestamp: s.manager.now().UTC(),
		SessionID: s.id,
		TurnID:    turnID,
		Type:      EventApprovalResolved,
		Payload:   payload,
	})
}

type sessionCallbacksAdapter struct {
	session *managedSession
}

func (a *sessionCallbacksAdapter) Emit(event BridgeEvent) {
	a.session.emitFromRuntime(event)
}

func (a *sessionCallbacksAdapter) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return a.session.requestApproval(ctx, req)
}
