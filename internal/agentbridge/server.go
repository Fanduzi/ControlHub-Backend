package agentbridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config configures the local agentbridge HTTP+SSE server.
type Config struct {
	AllowedOrigins     []string
	Workspaces         []string
	Runtimes           []Runtime
	MCPConfig          MCPConfig
	PairingCode        string // Test-only override; leave empty for random 128-bit code.
	PairingTTL         time.Duration
	MaxPairingFailures int
	SessionTTL         time.Duration
	SessionIdleTTL     time.Duration
	MaxSessionsPerAuth int
	EventBufferSize    int
	KeepaliveInterval  time.Duration
	ApprovalTimeout    time.Duration
	Now                func() time.Time
}

// Server implements the zero-trust loopback HTTP+SSE daemon for ControlHub BYOA.
type Server struct {
	allowedOrigins      map[string]struct{}
	allowedOriginsList  []string
	workspaces          *WorkspaceRegistry
	auth                *AuthManager
	sessions            *SessionManager
	mcpConfigured       bool
	redactor            secretRedactor
	keepaliveInterval   time.Duration
	sseWriteDeadline    time.Duration
	httpShutdownTimeout time.Duration
	postReadDeadline    time.Duration
	handler             http.Handler
	shuttingDown        atomic.Bool
	sseMu               sync.Mutex
	sseClosed           bool
	sseActive           int
	sseDrained          chan struct{}
	authCloseOnce       sync.Once
	wrapListener        func(net.Listener) net.Listener               // Optional test hook wrapping ListenAndServe's TCP listener.
	wrapSSEWriter       func(http.ResponseWriter) http.ResponseWriter // Optional test hook wrapping handleSessionEvents's ResponseWriter.
}

// NewServer validates configuration and wires the HTTP+SSE router and security
// middleware without starting a network listener.
func NewServer(cfg Config) (*Server, error) {
	originSet, originList, err := ParseAllowedOrigins(cfg.AllowedOrigins)
	if err != nil {
		return nil, err
	}
	workspaces, err := NewWorkspaceRegistry(cfg.Workspaces)
	if err != nil {
		return nil, err
	}
	auth, err := NewAuthManager(AuthConfig{
		PairingCode:       cfg.PairingCode,
		PairingTTL:        cfg.PairingTTL,
		MaxFailedAttempts: cfg.MaxPairingFailures,
		SessionTTL:        cfg.SessionTTL,
		SessionIdleTTL:    cfg.SessionIdleTTL,
		Now:               cfg.Now,
	})
	if err != nil {
		return nil, err
	}
	sessions, err := NewSessionManager(SessionManagerConfig{
		Runtimes:           cfg.Runtimes,
		Workspaces:         workspaces,
		MCPConfig:          cfg.MCPConfig,
		MaxSessionsPerAuth: cfg.MaxSessionsPerAuth,
		EventBufferSize:    cfg.EventBufferSize,
		ApprovalTimeout:    cfg.ApprovalTimeout,
		Now:                cfg.Now,
		isAuthValid:        auth.IsValid,
	})
	if err != nil {
		return nil, err
	}
	// Auth lifetime owns the agent sessions it created: expiry, revocation, and
	// shutdown all funnel through one invalidation hook with a bounded join ctx.
	auth.onInvalidate = func(authID, reason string) {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sessions.CloseByAuthSession(closeCtx, authID, reason)
	}

	keepalive := cfg.KeepaliveInterval
	if keepalive <= 0 {
		keepalive = DefaultKeepaliveInterval
	}

	s := &Server{
		allowedOrigins:     originSet,
		allowedOriginsList: originList,
		workspaces:         workspaces,
		auth:               auth,
		sessions:           sessions,
		mcpConfigured:      cfg.MCPConfig.Configured(),
		redactor:           newSecretRedactor(cfg.MCPConfig.PersonalToken, cfg.MCPConfig.URL),
		keepaliveInterval:  keepalive,
		sseWriteDeadline:   15 * time.Second,
		postReadDeadline:   10 * time.Second,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", s.handleHealth)
	mux.HandleFunc("POST /v1/pair", s.handlePair)
	mux.HandleFunc("DELETE /v1/auth/session", s.requireAuth(s.handleDeleteAuthSession))
	mux.HandleFunc("GET /v1/capabilities", s.requireAuth(s.handleCapabilities))
	mux.HandleFunc("POST /v1/sessions", s.requireAuth(s.handleCreateSession))
	mux.HandleFunc("POST /v1/sessions/{sessionId}/turns", s.requireAuth(s.handleStartTurn))
	mux.HandleFunc("GET /v1/sessions/{sessionId}/events", s.requireAuth(s.handleSessionEvents))
	mux.HandleFunc("POST /v1/sessions/{sessionId}/cancel", s.requireAuth(s.handleCancelTurn))
	mux.HandleFunc("POST /v1/sessions/{sessionId}/approvals/{approvalId}", s.requireAuth(s.handleResolveApproval))
	mux.HandleFunc("DELETE /v1/sessions/{sessionId}", s.requireAuth(s.handleDeleteSession))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		markCloseUnreadBody(w, r)
		s.writeError(w, http.StatusNotFound, "not_found", "endpoint not found")
	})

	s.handler = s.securityMiddleware(mux)
	return s, nil
}

// Handler returns the root http.Handler wrapped with Host/Origin/CORS/PNA guards.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// PairingCode returns the active one-time pairing code (empty once consumed/locked).
func (s *Server) PairingCode() string {
	return s.auth.PairingCode()
}

// AllowedOrigins returns the canonicalized allowlisted origins in config order.
func (s *Server) AllowedOrigins() []string {
	out := make([]string, len(s.allowedOriginsList))
	copy(out, s.allowedOriginsList)
	return out
}

// Workspaces returns the public {id, label} workspace allowlist.
func (s *Server) Workspaces() []WorkspaceInfo {
	return s.workspaces.List()
}

// Capabilities returns the BridgeCapabilities document.
func (s *Server) Capabilities() BridgeCapabilities {
	return BridgeCapabilities{
		ProtocolVersion: ProtocolVersion,
		BridgeVersion:   BridgeVersion,
		MCPConfigured:   s.mcpConfigured,
		Adapters:        s.sessions.Adapters(),
		Workspaces:      s.workspaces.List(),
	}
}

func (s *Server) enterSSE() bool {
	s.sseMu.Lock()
	if s.sseClosed {
		s.sseMu.Unlock()
		return false
	}
	s.sseActive++
	s.sseMu.Unlock()
	return true
}

func (s *Server) closeSSEAdmission() {
	s.sseMu.Lock()
	s.sseClosed = true
	s.sseMu.Unlock()
}

func (s *Server) leaveSSE() {
	s.sseMu.Lock()
	s.sseActive--
	if s.sseActive == 0 && s.sseDrained != nil {
		close(s.sseDrained)
		s.sseDrained = nil
	}
	s.sseMu.Unlock()
}

func (s *Server) effectiveSSEWriteDeadline() time.Duration {
	if s.sseWriteDeadline > 0 {
		return s.sseWriteDeadline
	}
	return 15 * time.Second
}

// waitSSEDrainedAll blocks until all currently active SSE handlers exit
// (sseActive == 0). Safe without an internal timeout because CloseAll has
// already closed every session EventHub (finite remaining buffered events)
// and every individual SSE write is bounded by sseWriteDeadline.
func (s *Server) waitSSEDrainedAll() {
	for {
		s.sseMu.Lock()
		if s.sseActive == 0 {
			s.sseMu.Unlock()
			return
		}
		ch := s.sseDrained
		if ch == nil {
			ch = make(chan struct{})
			s.sseDrained = ch
		}
		s.sseMu.Unlock()
		<-ch
	}
}

// waitSSEDrained waits until all active SSE handlers exit (returning true) or
// ctx expires (returning false). When ctx has no deadline/cancellation channel,
// it waits until sseActive == 0 without imposing a premature internal timeout.
func (s *Server) waitSSEDrained(ctx context.Context) bool {
	if ctx == nil || ctx.Done() == nil {
		s.waitSSEDrainedAll()
		return true
	}
	for {
		s.sseMu.Lock()
		if s.sseActive == 0 {
			s.sseMu.Unlock()
			return true
		}
		ch := s.sseDrained
		if ch == nil {
			ch = make(chan struct{})
			s.sseDrained = ch
		}
		s.sseMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

func (s *Server) finishShutdownAuthClose(ctx context.Context) {
	if s.waitSSEDrained(ctx) {
		s.auth.close()
		return
	}
	// Caller ctx expired while at least one SSE handler is still draining
	// buffered events / session.closed. Defer auth context cancellation to
	// a single finalizer that waits strictly until sseActive == 0 before
	// calling s.auth.close(), so a live draining SSE stream never has its
	// authCtx canceled prematurely.
	s.authCloseOnce.Do(func() {
		go func() {
			s.waitSSEDrainedAll()
			s.auth.close()
		}()
	})
}

// Close rejects new pairing/auth/session/SSE requests immediately, closes all
// active agent sessions (publishing session.closed to live SSE streams), waits
// for active SSE handlers to drain without canceling their auth contexts early,
// and then closes all auth sessions cleanly.
func (s *Server) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.shuttingDown.Store(true)
	s.closeSSEAdmission()
	s.auth.revokeNewAuth()
	s.sessions.CloseAll(ctx, "server_shutdown")
	s.finishShutdownAuthClose(ctx)
	return nil
}

func (s *Server) shutdownSynchronously(httpSrv *http.Server) error {
	s.shuttingDown.Store(true)
	s.closeSSEAdmission()
	s.auth.revokeNewAuth()

	// 1. Close active sessions FIRST using a dedicated budget (publishing
	//    session.closed and closing every EventHub) so slow subprocess
	//    teardown never starves SSE flushing or HTTP shutdown.
	sessionCloseCtx, cancelSessionClose := context.WithTimeout(context.Background(), 10*time.Second)
	s.sessions.CloseAll(sessionCloseCtx, "server_shutdown")
	cancelSessionClose()

	// 2. Wait synchronously until all already-admitted SSE streams finish
	//    flushing their finite buffered events through session.closed
	//    (each write bounded by sseWriteDeadline) BEFORE closing auth
	//    contexts or shutting down httpSrv. Because SSE admission is
	//    closed, sseActive == 0 is permanently final and ListenAndServe
	//    never returns early while SSE streams are lawfully draining.
	s.waitSSEDrainedAll()
	s.auth.close()

	// 3. Shut down the HTTP server cleanly for remaining non-SSE connections.
	httpDrainTimeout := s.httpShutdownTimeout
	if httpDrainTimeout <= 0 {
		httpDrainTimeout = max(20*time.Second, s.effectiveSSEWriteDeadline()+5*time.Second)
	}
	httpShutdownCtx, cancelHTTPShutdown := context.WithTimeout(context.Background(), httpDrainTimeout)
	shutdownErr := httpSrv.Shutdown(httpShutdownCtx)
	cancelHTTPShutdown()
	return shutdownErr
}

// ListenAndServe binds strictly to a loopback listenAddr, optionally enables TLS,
// invokes onReady with the bound address, and serves until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context, listenAddr, tlsCert, tlsKey string, onReady func(boundAddr string)) error {
	if err := ValidateLoopbackAddr(listenAddr); err != nil {
		return err
	}
	if (tlsCert == "") != (tlsKey == "") {
		return errors.New("both --tls-cert and --tls-key must be set together")
	}
	var tlsCfg *tls.Config
	if tlsCert != "" {
		cert, err := tls.LoadX509KeyPair(tlsCert, tlsKey)
		if err != nil {
			return fmt.Errorf("load tls certificate/key: %w", err)
		}
		tlsCfg = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	if err := ValidateBoundListenerAddr(ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	if s.wrapListener != nil {
		ln = s.wrapListener(ln)
	}
	if ctx.Err() != nil {
		_ = ln.Close()
		return ctx.Err()
	}

	httpSrv := &http.Server{
		Handler:                      s.handler,
		TLSConfig:                    tlsCfg,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            10 * time.Second,
		IdleTimeout:                  120 * time.Second,
		// WriteTimeout MUST stay 0 so long-lived SSE streams are not killed.
	}

	if onReady != nil {
		onReady(ln.Addr().String())
	}

	errCh := make(chan error, 1)
	go func() {
		var serveErr error
		if tlsCfg != nil {
			serveErr = httpSrv.ServeTLS(ln, "", "")
		} else {
			serveErr = httpSrv.Serve(ln)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case serveErr := <-errCh:
		_ = s.shutdownSynchronously(httpSrv)
		return serveErr
	case <-ctx.Done():
		shutdownErr := s.shutdownSynchronously(httpSrv)
		serveErr := <-errCh
		if shutdownErr != nil && !errors.Is(shutdownErr, context.Canceled) {
			return shutdownErr
		}
		return serveErr
	}
}

type authedHandler func(w http.ResponseWriter, r *http.Request, authSessionID string)

func (s *Server) requireAuth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.shuttingDown.Load() {
			markCloseUnreadBody(w, r)
			s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
			return
		}
		authCtx, authSessionID, ok := s.auth.authenticateRequest(r.Header.Get("Authorization"))
		if !ok {
			markCloseUnreadBody(w, r)
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "missing, expired, or invalid session token")
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(authCtx, cancel)
		defer func() {
			stop()
			cancel()
		}()
		next(w, r.WithContext(ctx), authSessionID)
	}
}

func (a *AuthManager) authenticateRequest(header string) (context.Context, string, bool) {
	sess := a.authenticate(header)
	if sess == nil {
		return nil, "", false
	}
	return sess.ctx, sess.id, true
}

// sessionContext returns the auth session's lifetime context (canceled on expiry,
// revocation, or shutdown). Unknown ids yield an already-canceled context.
func (a *AuthManager) sessionContext(authSessionID string) context.Context {
	a.mu.Lock()
	sess := a.sessions[authSessionID]
	a.mu.Unlock()
	if sess == nil {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	return sess.ctx
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, struct {
		OK               bool   `json:"ok"`
		ProtocolVersion  string `json:"protocolVersion"`
		BridgeVersion    string `json:"bridgeVersion"`
		PairingAvailable bool   `json:"pairingAvailable"`
	}{
		OK:               true,
		ProtocolVersion:  ProtocolVersion,
		BridgeVersion:    BridgeVersion,
		PairingAvailable: !s.shuttingDown.Load() && s.auth.PairingAvailable(),
	})
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if s.shuttingDown.Load() {
		markCloseUnreadBody(w, r)
		s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
		return
	}
	if s.auth.IsPairingLocked() {
		markCloseUnreadBody(w, r)
		s.writeError(w, http.StatusTooManyRequests, "rate_limited", ErrPairingRateLimited.Error())
		return
	}

	var req struct {
		PairingCode string `json:"pairingCode"`
	}
	if status, code, msg := decodeStrictJSONObject(w, r, MaxPairBodyBytes, &req, "pairingCode"); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}
	if strings.TrimSpace(req.PairingCode) == "" {
		s.writeError(w, http.StatusBadRequest, "bad_request", "pairingCode is required")
		return
	}

	token, expiresAt, _, err := s.auth.Pair(req.PairingCode)
	if err != nil {
		if errors.Is(err, ErrPairingRateLimited) {
			s.writeError(w, http.StatusTooManyRequests, "rate_limited", ErrPairingRateLimited.Error())
			return
		}
		if errors.Is(err, ErrUnauthorized) {
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired, or already-used pairing code")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "internal_error", "failed to complete pairing")
		return
	}

	s.writeJSON(w, http.StatusOK, struct {
		SessionToken string             `json:"sessionToken"`
		ExpiresAt    string             `json:"expiresAt"`
		Capabilities BridgeCapabilities `json:"capabilities"`
	}{
		SessionToken: token,
		ExpiresAt:    expiresAt.UTC().Format(time.RFC3339),
		Capabilities: s.Capabilities(),
	})
}

func (s *Server) handleDeleteAuthSession(w http.ResponseWriter, r *http.Request, authSessionID string) {
	s.auth.Revoke(authSessionID)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request, _ string) {
	s.writeJSON(w, http.StatusOK, s.Capabilities())
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request, authSessionID string) {
	if s.shuttingDown.Load() {
		markCloseUnreadBody(w, r)
		s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
		return
	}
	var req struct {
		Adapter     string          `json:"adapter"`
		WorkspaceID string          `json:"workspaceId"`
		Action      Action          `json:"action"`
		Context     json.RawMessage `json:"context"`
	}
	if status, code, msg := decodeStrictJSONObject(w, r, MaxSessionBodyBytes, &req, "adapter", "workspaceId", "action", "context"); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}
	if strings.TrimSpace(req.Adapter) == "" {
		s.writeError(w, http.StatusBadRequest, "bad_request", "adapter is required")
		return
	}

	info, err := s.sessions.CreateSession(r.Context(), CreateSessionParams{
		AuthSessionID: authSessionID,
		AuthCtx:       s.auth.sessionContext(authSessionID),
		AdapterID:     req.Adapter,
		WorkspaceID:   req.WorkspaceID,
		Action:        req.Action,
		Context:       req.Context,
	})
	if err != nil {
		s.writeDomainError(w, err)
		return
	}

	s.writeJSON(w, http.StatusCreated, struct {
		SessionID   string `json:"sessionId"`
		Adapter     string `json:"adapter"`
		Action      Action `json:"action"`
		WorkspaceID string `json:"workspaceId,omitempty"`
		CreatedAt   string `json:"createdAt"`
	}{
		SessionID:   info.SessionID,
		Adapter:     info.Adapter,
		Action:      info.Action,
		WorkspaceID: info.WorkspaceID,
		CreatedAt:   info.CreatedAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleStartTurn(w http.ResponseWriter, r *http.Request, authSessionID string) {
	sessionID := r.PathValue("sessionId")
	var req struct {
		Prompt  string          `json:"prompt"`
		Context json.RawMessage `json:"context"`
	}
	if status, code, msg := decodeStrictJSONObject(w, r, MaxSessionBodyBytes, &req, "prompt", "context"); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}

	turnID, err := s.sessions.StartTurn(r.Context(), authSessionID, sessionID, TurnStartRequest{
		Prompt:  req.Prompt,
		Context: req.Context,
	})
	if err != nil {
		if r.Context().Err() != nil {
			// StartTurn already performed bounded CancelTurn cleanup before
			// releasing the active-turn guard; avoid writing to a closed socket.
			return
		}
		s.writeDomainError(w, err)
		return
	}

	s.writeJSON(w, http.StatusAccepted, struct {
		TurnID string `json:"turnId"`
	}{
		TurnID: turnID,
	})
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request, authSessionID string) {
	if !s.enterSSE() {
		markCloseUnreadBody(w, r)
		s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
		return
	}
	defer s.leaveSSE()

	sessionID := r.PathValue("sessionId")

	queryVals, qErr := url.ParseQuery(r.URL.RawQuery)
	if qErr != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", "malformed query string")
		return
	}
	rawAfter := queryVals["afterSeq"]
	if len(rawAfter) > 1 {
		s.writeError(w, http.StatusBadRequest, "bad_request", "afterSeq must be specified at most once")
		return
	}
	var afterSeq uint64
	if len(rawAfter) == 1 {
		if rawAfter[0] == "" {
			s.writeError(w, http.StatusBadRequest, "bad_request", "afterSeq must be a non-negative integer")
			return
		}
		parsed, err := strconv.ParseUint(rawAfter[0], 10, 64)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "bad_request", "afterSeq must be a non-negative integer")
			return
		}
		afterSeq = parsed
	}

	if _, ok := w.(http.Flusher); !ok {
		s.writeError(w, http.StatusInternalServerError, "internal_error", "streaming unsupported")
		return
	}
	if s.wrapSSEWriter != nil {
		w = s.wrapSSEWriter(w)
	}
	rc := http.NewResponseController(w)
	writeDeadline := s.effectiveSSEWriteDeadline()

	replay, sub, closed, hub, err := s.sessions.SubscribeEvents(authSessionID, sessionID, afterSeq)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if sub != nil {
		defer hub.Unsubscribe(sub)
	}

	writeWithDeadline := func(fn func() error) error {
		_ = rc.SetWriteDeadline(time.Now().Add(writeDeadline))
		err := fn()
		if err == nil {
			err = rc.Flush()
		}
		// Always clear write deadline after flushing so idle TLS/HTTP2 streams
		// never trip the previous write's deadline before the next keepalive.
		_ = rc.SetWriteDeadline(time.Time{})
		return err
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	_ = rc.SetWriteDeadline(time.Now().Add(writeDeadline))
	w.WriteHeader(http.StatusOK)
	flushErr := rc.Flush()
	_ = rc.SetWriteDeadline(time.Time{})
	if flushErr != nil {
		return
	}

	revoked := func() bool { return r.Context().Err() != nil }
	evicted := func() bool { return sub != nil && sub.evicted.Load() }
	lastSeq := afterSeq
	for _, ev := range replay {
		if revoked() || evicted() {
			return
		}
		if ev.Seq <= lastSeq {
			continue
		}
		if err := writeWithDeadline(func() error { return writeSSEEvent(w, ev) }); err != nil {
			return
		}
		lastSeq = ev.Seq
		if ev.Type == EventSessionClosed {
			return
		}
	}

	if closed || sub == nil {
		return
	}

	ticker := time.NewTicker(s.keepaliveInterval)
	defer ticker.Stop()

	for {
		if evicted() || revoked() {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-sub.stopCh:
			return
		case ev, open := <-sub.ch:
			if !open || evicted() || revoked() {
				return
			}
			hub.AckRead(sub, ev)
			if ev.Seq <= lastSeq {
				continue
			}
			if err := writeWithDeadline(func() error { return writeSSEEvent(w, ev) }); err != nil {
				return
			}
			lastSeq = ev.Seq
			if ev.Type == EventSessionClosed {
				return
			}
		case <-ticker.C:
			if evicted() || revoked() {
				return
			}
			if err := writeWithDeadline(func() error {
				_, err := io.WriteString(w, ": keepalive\n\n")
				return err
			}); err != nil {
				return
			}
		}
	}
}

func (s *Server) handleCancelTurn(w http.ResponseWriter, r *http.Request, authSessionID string) {
	if r.Body != nil && r.Body != http.NoBody {
		limited := http.MaxBytesReader(w, r.Body, MaxPairBodyBytes)
		if _, err := io.Copy(io.Discard, limited); err != nil {
			markCloseUnreadBody(w, r)
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
				return
			}
			s.writeError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
			return
		}
	}
	sessionID := r.PathValue("sessionId")
	canceled, err := s.sessions.CancelTurn(r.Context(), authSessionID, sessionID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, struct {
		Canceled bool `json:"canceled"`
	}{
		Canceled: canceled,
	})
}

func (s *Server) handleResolveApproval(w http.ResponseWriter, r *http.Request, authSessionID string) {
	sessionID := r.PathValue("sessionId")
	approvalID := r.PathValue("approvalId")

	var req struct {
		Decision ApprovalDecisionKind `json:"decision"`
		OptionID string               `json:"optionId"`
	}
	if status, code, msg := decodeStrictJSONObject(w, r, MaxSessionBodyBytes, &req, "decision", "optionId"); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}

	resolved, err := s.sessions.ResolveApproval(authSessionID, sessionID, approvalID, ApprovalDecision{
		Decision: req.Decision,
		OptionID: req.OptionID,
	})
	if err != nil {
		s.writeDomainError(w, err)
		return
	}

	s.writeJSON(w, http.StatusOK, struct {
		ApprovalID string               `json:"approvalId"`
		Decision   ApprovalDecisionKind `json:"decision"`
		OptionID   string               `json:"optionId,omitempty"`
	}{
		ApprovalID: approvalID,
		Decision:   resolved.Decision,
		OptionID:   resolved.OptionID,
	})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request, authSessionID string) {
	sessionID := r.PathValue("sessionId")
	if err := s.sessions.DeleteSession(r.Context(), authSessionID, sessionID); err != nil {
		s.writeDomainError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func writeSSEEvent(w io.Writer, ev BridgeEvent) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, data)
	return err
}

func (s *Server) writeDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrBadRequest):
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, ErrUnauthorized):
		s.writeError(w, http.StatusUnauthorized, "unauthorized", err.Error())
	case errors.Is(err, ErrSessionNotFound), errors.Is(err, ErrApprovalNotFound):
		s.writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrTurnInProgress):
		s.writeError(w, http.StatusConflict, "turn_in_progress", err.Error())
	case errors.Is(err, ErrSessionLimitReached):
		s.writeError(w, http.StatusTooManyRequests, "session_limit_reached", err.Error())
	case errors.Is(err, ErrRateLimited), errors.Is(err, ErrPairingRateLimited):
		s.writeError(w, http.StatusTooManyRequests, "rate_limited", err.Error())
	case errors.Is(err, ErrReplayGap):
		s.writeError(w, http.StatusGone, "replay_gap", "requested afterSeq predates the retained event buffer; reconnect without afterSeq")
	case errors.Is(err, ErrAdapterUnavailable):
		s.writeError(w, http.StatusServiceUnavailable, "adapter_unavailable", err.Error())
	default:
		s.writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) writeError(w http.ResponseWriter, status int, code, msg string) {
	s.writeJSON(w, status, ErrorResponse{
		Error:   code,
		Message: s.redactor.scrubString(msg),
	})
}

func decodeStrictJSONObject(w http.ResponseWriter, r *http.Request, maxBytes int64, target any, allowedTopKeys ...string) (int, string, string) {
	if r.Body == nil {
		markCloseUnreadBody(w, r)
		return http.StatusBadRequest, "bad_request", "request body is required"
	}
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil || mediaType != "application/json" {
		markCloseUnreadBody(w, r)
		return http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json"
	}

	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		markCloseUnreadBody(w, r)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size"
		}
		return http.StatusBadRequest, "bad_request", "failed to read request body"
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return http.StatusBadRequest, "bad_request", "request body must be a JSON object"
	}
	if err := validateStrictJSONUTF8(trimmed); err != nil {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	if err := rejectDuplicateJSONKeys(trimmed); err != nil {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	if len(allowedTopKeys) > 0 {
		if err := requireExactTopLevelJSONKeys(trimmed, allowedTopKeys); err != nil {
			return http.StatusBadRequest, "bad_request", err.Error()
		}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid JSON body: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return http.StatusBadRequest, "bad_request", "request body must contain a single JSON object"
	}
	return 0, "", ""
}

// requireExactTopLevelJSONKeys rejects unknown or case-variant top-level JSON
// field names (Go's encoding/json matches struct tags case-insensitively).
func requireExactTopLevelJSONKeys(raw []byte, allowed []string) error {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = struct{}{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return errors.New("invalid JSON body")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return errors.New("request body must be a JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return errors.New("invalid JSON body")
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("invalid JSON body")
		}
		if _, ok := allowedSet[key]; !ok {
			return fmt.Errorf("unknown or incorrectly cased JSON field %q", key)
		}
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			return errors.New("invalid JSON body")
		}
	}
	return nil
}

const maxJSONNestingDepth = 64

// rejectDuplicateJSONKeys fails closed on exact, case-folded, or Unicode-folded
// duplicate member names at any object depth (up to maxJSONNestingDepth).
func rejectDuplicateJSONKeys(raw []byte) error {
	return rejectDuplicateJSONKeysWithOpts(raw, true, maxJSONNestingDepth)
}

// rejectDuplicateExactJSONKeys fails closed on exact-case duplicate object keys
// at any nesting depth (up to maxDepth) without conflating distinct exact-case
// keys such as {"path": ..., "PATH": ...}.
func rejectDuplicateExactJSONKeys(raw []byte, maxDepth int) error {
	return rejectDuplicateJSONKeysWithOpts(raw, false, maxDepth)
}

func rejectDuplicateJSONKeysWithOpts(raw []byte, caseFold bool, maxDepth int) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		isObject  bool
		expectKey bool
		keys      map[string]struct{}
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.New("invalid JSON body")
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if maxDepth > 0 && len(stack) >= maxDepth {
					return errors.New("JSON nesting depth exceeds maximum allowed limit")
				}
				stack = append(stack, frame{isObject: true, expectKey: true, keys: make(map[string]struct{})})
			case '[':
				if maxDepth > 0 && len(stack) >= maxDepth {
					return errors.New("JSON nesting depth exceeds maximum allowed limit")
				}
				stack = append(stack, frame{})
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
				}
			}
			continue
		}
		if len(stack) == 0 {
			continue
		}
		top := &stack[len(stack)-1]
		if top.isObject && top.expectKey {
			key, ok := tok.(string)
			if !ok {
				continue
			}
			lookup := key
			if caseFold {
				lookup = canonicalFoldKey(key)
			}
			if _, dup := top.keys[lookup]; dup {
				return fmt.Errorf("duplicate JSON field %q", key)
			}
			top.keys[lookup] = struct{}{}
			top.expectKey = false
			continue
		}
		if top.isObject {
			top.expectKey = true
		}
	}
}
