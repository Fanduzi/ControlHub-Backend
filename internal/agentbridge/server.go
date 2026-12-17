package agentbridge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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

type Config struct {
	AllowedOrigins       []string
	Workspaces           []string
	Runtimes             []Runtime
	MCPConfig            MCPConfig
	MCPBin               string
	MCPEnvFile           string
	MCPUnavailableReason string
	PairingCode          string
	PairingTTL           time.Duration
	MaxPairingFailures   int
	SessionTTL           time.Duration
	SessionIdleTTL       time.Duration
	PersistentPairing    bool
	StateDir             string
	PersistentIdleTTL    time.Duration
	MaxSessionsPerAuth   int
	EventBufferSize      int
	KeepaliveInterval    time.Duration
	ApprovalTimeout      time.Duration
	Now                  func() time.Time
	Logf                 func(format string, args ...any)
}

type Server struct {
	allowedOrigins     map[string]struct{}
	allowedOriginsList []string
	workspaces         *WorkspaceRegistry
	auth               *AuthManager
	sessions           *SessionManager
	mcpBin             string
	mcpEnvFile         string
	logFn              func(format string, args ...any)
	pairingRedactor    secretRedactor

	mcpMu                sync.RWMutex
	mcpConfig            MCPConfig
	mcpUnavailableReason string
	redactor             secretRedactor
	redactedSecrets      []string
	saveMCPEnvHook       func() error
	removeMCPEnvHook     func() error

	keepaliveInterval time.Duration
	sseWriteDeadline  time.Duration
	handler           http.Handler
	shuttingDown      atomic.Bool
}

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
		PersistentPairing: cfg.PersistentPairing,
		StateDir:          cfg.StateDir,
		PersistentIdleTTL: cfg.PersistentIdleTTL,
		Now:               cfg.Now,
	})
	if err != nil {
		return nil, err
	}
	mcpEnvFile, err := ResolveMCPEnvFilePath(cfg.MCPEnvFile, cfg.PersistentPairing, auth.stateDir)
	if err != nil {
		auth.close()
		return nil, err
	}
	mcpBin := strings.TrimSpace(cfg.MCPBin)
	mcpCfg := cfg.MCPConfig
	mcpUnavailableReason := strings.TrimSpace(cfg.MCPUnavailableReason)
	if !mcpCfg.Configured() && mcpUnavailableReason == "" && mcpEnvFile != "" {
		envVals, loadErr := LoadMCPEnvFile(mcpEnvFile)
		if loadErr != nil {
			auth.close()
			return nil, loadErr
		}
		if envVals.URL != "" || envVals.PersonalToken != "" {
			if resolved, ok, resolveReason := ResolveMCPConfigWithEnv(mcpBin, envVals.URL, envVals.PersonalToken, envVals.AllowInsecureLoopback); ok {
				mcpCfg = resolved
			} else {
				_, binOK := CheckMCPBinaryAvailable(mcpBin)
				mcpUnavailableReason = ClassifyMCPUnavailableReason(envVals.URL, envVals.PersonalToken, binOK, resolveReason)
			}
		}
	}

	logFn := cfg.Logf
	if logFn == nil {
		logFn = log.Printf
	}
	pairingRedactor := newSecretRedactor(auth.PairingCode())
	sessionLogFn := func(format string, args ...any) {
		msg := pairingRedactor.scrubString(fmt.Sprintf(format, args...))
		logFn("%s", sanitizeLogValue(msg, 512))
	}

	sessions, err := NewSessionManager(SessionManagerConfig{
		Runtimes:           cfg.Runtimes,
		Workspaces:         workspaces,
		MCPConfig:          mcpCfg,
		MaxSessionsPerAuth: cfg.MaxSessionsPerAuth,
		EventBufferSize:    cfg.EventBufferSize,
		ApprovalTimeout:    cfg.ApprovalTimeout,
		Now:                cfg.Now,
		Logf:               sessionLogFn,
		isAuthValid:        auth.IsValid,
	})
	if err != nil {
		auth.close()
		return nil, err
	}
	auth.onInvalidate = func(authID, reason string) {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sessions.CloseByAuthSession(closeCtx, authID, reason)
	}

	initialSecrets := appendUniqueSecrets(nil, mcpCfg.PersonalToken, mcpCfg.URL)
	s := &Server{
		allowedOrigins:       originSet,
		allowedOriginsList:   originList,
		workspaces:           workspaces,
		auth:                 auth,
		sessions:             sessions,
		mcpBin:               mcpBin,
		mcpEnvFile:           mcpEnvFile,
		logFn:                logFn,
		pairingRedactor:      pairingRedactor,
		mcpConfig:            mcpCfg,
		mcpUnavailableReason: mcpUnavailableReason,
		redactor:             newSecretRedactor(initialSecrets...),
		redactedSecrets:      initialSecrets,
		keepaliveInterval:    cmp.Or(cfg.KeepaliveInterval, DefaultKeepaliveInterval),
		sseWriteDeadline:     15 * time.Second,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", s.handleHealth)
	mux.HandleFunc("POST /v1/pair", s.handlePair)
	mux.HandleFunc("DELETE /v1/auth/session", s.handleDeleteAuthSession)
	mux.HandleFunc("GET /v1/capabilities", s.requireAuth(s.handleCapabilities))
	mux.HandleFunc("POST /v1/rescan", s.requireAuth(s.handleRescan))
	mux.HandleFunc("POST /v1/mcp/configure", s.requireAuth(s.handleConfigureMCP))
	mux.HandleFunc("DELETE /v1/mcp/configure", s.requireAuth(s.handleDeleteMCP))
	mux.HandleFunc("POST /v1/sessions", s.requireAuth(s.handleCreateSession))
	mux.HandleFunc("POST /v1/sessions/{sessionId}/turns", s.requireAuth(s.handleStartTurn))
	mux.HandleFunc("GET /v1/sessions/{sessionId}/events", s.requireAuth(s.handleSessionEvents))
	mux.HandleFunc("POST /v1/sessions/{sessionId}/cancel", s.requireAuth(s.handleCancelTurn))
	mux.HandleFunc("POST /v1/sessions/{sessionId}/approvals/{approvalId}", s.requireAuth(s.handleResolveApproval))
	mux.HandleFunc("DELETE /v1/sessions/{sessionId}", s.requireAuth(s.handleDeleteSession))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		s.writeError(w, http.StatusNotFound, "not_found", "endpoint not found")
	})

	s.handler = s.securityMiddleware(mux)
	return s, nil
}

func (s *Server) currentRedactor() secretRedactor {
	s.mcpMu.RLock()
	red := s.redactor
	s.mcpMu.RUnlock()
	return red
}

func (s *Server) logf(format string, args ...any) {
	if s == nil || s.logFn == nil {
		return
	}
	msg := s.currentRedactor().scrubString(fmt.Sprintf(format, args...))
	msg = s.pairingRedactor.scrubString(msg)
	s.logFn("agentbridge: %s", sanitizeLogValue(msg, 512))
}

func (s *Server) resolveEffectiveMCPCommand(cfg MCPConfig) (string, bool) {
	if s.mcpBin != "" {
		return CheckMCPBinaryAvailable(s.mcpBin)
	}
	if cfg.Command != "" {
		if resolved, ok := CheckMCPBinaryAvailable(cfg.Command); ok {
			return resolved, true
		}
	}
	return CheckMCPBinaryAvailable("")
}

func (s *Server) syncEffectiveMCPState() (configured bool, toolCount int, binAvailable bool, unavailableReason string) {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()

	if s.mcpConfig.URL != "" && s.mcpConfig.PersonalToken != "" {
		if resolvedBin, binOK := s.resolveEffectiveMCPCommand(s.mcpConfig); binOK {
			if s.mcpConfig.Command != resolvedBin {
				s.mcpConfig.Command = resolvedBin
			}
			s.sessions.SetMCPConfig(s.mcpConfig)
			return true, ControlHubMCPToolCount, true, ""
		}
		s.sessions.SetMCPConfig(MCPConfig{})
		return false, 0, false, "mcp_binary_not_found"
	}

	_, binOK := CheckMCPBinaryAvailable(s.mcpBin)
	if !binOK {
		return false, 0, false, "mcp_binary_not_found"
	}
	if s.mcpUnavailableReason != "" && s.mcpUnavailableReason != "mcp_binary_not_found" {
		return false, 0, true, s.mcpUnavailableReason
	}
	return false, 0, true, "missing_token"
}

func (s *Server) Handler() http.Handler       { return s.handler }
func (s *Server) PairingCode() string         { return s.auth.PairingCode() }
func (s *Server) Workspaces() []WorkspaceInfo { return s.workspaces.List() }
func (s *Server) AllowedOrigins() []string    { return append([]string(nil), s.allowedOriginsList...) }
func (s *Server) Capabilities() BridgeCapabilities {
	mcpConfigured, mcpToolCount, mcpBinAvail, mcpReason := s.syncEffectiveMCPState()
	return BridgeCapabilities{
		ProtocolVersion:      ProtocolVersion,
		BridgeVersion:        BridgeVersion,
		MCPConfigured:        mcpConfigured,
		MCPToolCount:         mcpToolCount,
		MCPBinaryAvailable:   mcpBinAvail,
		MCPUnavailableReason: mcpReason,
		Adapters:             s.sessions.Adapters(),
		Workspaces:           s.workspaces.List(),
	}
}

func (s *Server) Rescan(ctx context.Context) BridgeCapabilities {
	adapters := s.sessions.RescanAdapters(ctx)
	mcpConfigured, mcpToolCount, mcpBinAvail, mcpReason := s.syncEffectiveMCPState()
	return BridgeCapabilities{
		ProtocolVersion:      ProtocolVersion,
		BridgeVersion:        BridgeVersion,
		MCPConfigured:        mcpConfigured,
		MCPToolCount:         mcpToolCount,
		MCPBinaryAvailable:   mcpBinAvail,
		MCPUnavailableReason: mcpReason,
		Adapters:             adapters,
		Workspaces:           s.workspaces.List(),
	}
}

func (s *Server) PersistentPairing() bool { return s.auth.PersistentPairing() }

func (s *Server) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.shuttingDown.Store(true)
	s.sessions.CloseAll(ctx, "server_shutdown")
	s.auth.close()
	return nil
}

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
		tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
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

	shutdown := func() error {
		s.shuttingDown.Store(true)
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
		s.sessions.CloseAll(closeCtx, "server_shutdown")
		cancelClose()

		httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 10*time.Second)
		shutdownErr := httpSrv.Shutdown(httpCtx)
		cancelHTTP()

		s.auth.close()
		return shutdownErr
	}

	select {
	case serveErr := <-errCh:
		_ = shutdown()
		return serveErr
	case <-ctx.Done():
		shutdownErr := shutdown()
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
			s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
			return
		}
		authCtx, authSessionID, ok := s.auth.authenticateRequest(r.Header.Get("Authorization"), r.Header.Get("Origin"))
		if !ok {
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

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, HealthResponse{
		OK:                true,
		ProtocolVersion:   ProtocolVersion,
		BridgeVersion:     BridgeVersion,
		PairingAvailable:  !s.shuttingDown.Load() && s.auth.PairingAvailable(),
		PersistentPairing: s.auth.PersistentPairing(),
		Adapters:          s.sessions.Adapters(),
	})
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if s.shuttingDown.Load() {
		s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
		return
	}
	if s.auth.IsPairingLocked() {
		s.writeError(w, http.StatusTooManyRequests, "rate_limited", ErrPairingRateLimited.Error())
		return
	}
	var req struct {
		PairingCode string `json:"pairingCode"`
	}
	if status, code, msg := decodeJSONBody(w, r, MaxPairBodyBytes, &req); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}
	if strings.TrimSpace(req.PairingCode) == "" {
		s.writeError(w, http.StatusBadRequest, "bad_request", "pairingCode is required")
		return
	}
	token, expiresAt, _, persistent, err := s.auth.PairWithOrigin(req.PairingCode, r.Header.Get("Origin"))
	if err != nil {
		if errors.Is(err, ErrPairingRateLimited) {
			s.writeError(w, http.StatusTooManyRequests, "rate_limited", ErrPairingRateLimited.Error())
		} else if errors.Is(err, ErrUnauthorized) {
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired, or already-used pairing code")
		} else if errors.Is(err, ErrBadRequest) {
			s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		} else {
			s.writeError(w, http.StatusInternalServerError, "internal_error", "failed to complete pairing")
		}
		return
	}
	s.writeJSON(w, http.StatusOK, struct {
		SessionToken       string             `json:"sessionToken"`
		ExpiresAt          string             `json:"expiresAt"`
		IdleTimeoutSeconds int64              `json:"idleTimeoutSeconds"`
		Persistent         bool               `json:"persistent"`
		Capabilities       BridgeCapabilities `json:"capabilities"`
	}{
		SessionToken:       token,
		ExpiresAt:          expiresAt.UTC().Format(time.RFC3339),
		IdleTimeoutSeconds: int64(s.auth.EffectiveIdleTTL() / time.Second),
		Persistent:         persistent,
		Capabilities:       s.Capabilities(),
	})
}

func (s *Server) handleDeleteAuthSession(w http.ResponseWriter, r *http.Request) {
	if s.shuttingDown.Load() {
		s.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge server is shutting down")
		return
	}
	authSessionID, ok := s.auth.authenticateForRevoke(r.Header.Get("Authorization"), r.Header.Get("Origin"))
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "unauthorized", "missing, expired, or invalid session token")
		return
	}
	if err := s.auth.Revoke(authSessionID); err != nil {
		s.writeError(w, http.StatusInternalServerError, "internal_error", "session revoked in memory, but failed to persist revocation; retry DELETE /v1/auth/session")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request, _ string) {
	s.writeJSON(w, http.StatusOK, s.Capabilities())
}

func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Body != nil && r.Body != http.NoBody {
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, MaxPairBodyBytes)); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
				return
			}
			s.writeError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
			return
		}
	}
	s.writeJSON(w, http.StatusOK, s.Rescan(r.Context()))
}

func (s *Server) handleConfigureMCP(w http.ResponseWriter, r *http.Request, _ string) {
	var req struct {
		MCPURL                string `json:"mcpUrl"`
		PersonalToken         string `json:"personalToken"`
		AllowInsecureLoopback bool   `json:"allowInsecureLoopback"`
	}
	if status, code, msg := decodeJSONBody(w, r, MaxPairBodyBytes, &req); status != 0 {
		s.logf("mcp configure rejected: status=%d code=%s", status, code)
		s.writeError(w, status, code, msg)
		return
	}
	reqRedactor := newSecretRedactor(req.PersonalToken, req.MCPURL)
	resolved, ok, reason := ResolveMCPConfigWithEnv(s.mcpBin, req.MCPURL, req.PersonalToken, req.AllowInsecureLoopback)
	if !ok {
		safeReason := sanitizeLogValue(reqRedactor.scrubString(reason), 160)
		s.logf("mcp configure rejected: code=bad_request reason=%s", safeReason)
		s.writeError(w, http.StatusBadRequest, "bad_request", reqRedactor.scrubString(reason))
		return
	}

	s.mcpMu.Lock()
	if s.saveMCPEnvHook != nil {
		if err := s.saveMCPEnvHook(); err != nil {
			s.mcpMu.Unlock()
			s.logf("mcp configure persistence failed: code=internal_error err=%s", sanitizeLogValue(reqRedactor.scrubString(err.Error()), 160))
			s.writeError(w, http.StatusInternalServerError, "internal_error", "failed to persist MCP configuration")
			return
		}
	}
	if s.mcpEnvFile != "" {
		if err := SaveMCPEnvFile(s.mcpEnvFile, resolved); err != nil {
			s.mcpMu.Unlock()
			s.logf("mcp configure persistence failed: code=internal_error err=%s", sanitizeLogValue(reqRedactor.scrubString(err.Error()), 160))
			s.writeError(w, http.StatusInternalServerError, "internal_error", "failed to persist MCP configuration")
			return
		}
	}
	s.mcpConfig = resolved
	s.mcpUnavailableReason = ""
	s.redactedSecrets = appendUniqueSecrets(s.redactedSecrets, resolved.PersonalToken, resolved.URL)
	s.redactor = newSecretRedactor(s.redactedSecrets...)
	s.sessions.SetMCPConfig(resolved)
	s.mcpMu.Unlock()

	s.logf("mcp configured: tools=%d persisted=%t insecureLoopback=%t", ControlHubMCPToolCount, s.mcpEnvFile != "", resolved.AllowInsecureLoopback)
	s.writeJSON(w, http.StatusOK, s.Capabilities())
}

func (s *Server) handleDeleteMCP(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Body != nil && r.Body != http.NoBody {
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, MaxPairBodyBytes)); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.logf("mcp delete rejected: status=%d code=payload_too_large", http.StatusRequestEntityTooLarge)
				s.writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
				return
			}
			s.logf("mcp delete rejected: status=%d code=bad_request", http.StatusBadRequest)
			s.writeError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
			return
		}
	}

	s.mcpMu.Lock()
	s.mcpConfig = MCPConfig{}
	s.mcpUnavailableReason = ""
	s.sessions.SetMCPConfig(MCPConfig{})
	var removeErr error
	if s.removeMCPEnvHook != nil {
		removeErr = s.removeMCPEnvHook()
	} else if s.mcpEnvFile != "" {
		removeErr = RemoveMCPEnvFile(s.mcpEnvFile)
	}
	s.mcpMu.Unlock()

	if removeErr != nil {
		s.logf("mcp cleared in memory; failed to remove persisted mcp.env: err=%s", sanitizeLogValue(s.currentRedactor().scrubString(removeErr.Error()), 160))
		s.writeError(w, http.StatusInternalServerError, "internal_error", "cleared MCP configuration in memory, but failed to remove persisted mcp.env; retry DELETE /v1/mcp/configure")
		return
	}
	s.logf("mcp cleared: persistedRemoved=%t", s.mcpEnvFile != "")
	s.writeJSON(w, http.StatusOK, s.Capabilities())
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request, authSessionID string) {
	var req struct {
		Adapter     string          `json:"adapter"`
		WorkspaceID string          `json:"workspaceId"`
		Action      Action          `json:"action"`
		Context     json.RawMessage `json:"context"`
		Model       string          `json:"model"`
		Effort      string          `json:"effort"`
		Ephemeral   *bool           `json:"ephemeral"`
	}
	if status, code, msg := decodeJSONBody(w, r, MaxSessionBodyBytes, &req); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}
	if strings.TrimSpace(req.Adapter) == "" {
		s.writeError(w, http.StatusBadRequest, "bad_request", "adapter is required")
		return
	}
	s.syncEffectiveMCPState()
	info, err := s.sessions.CreateSession(r.Context(), CreateSessionParams{
		AuthSessionID: authSessionID,
		AuthCtx:       s.auth.sessionContext(authSessionID),
		AdapterID:     req.Adapter,
		WorkspaceID:   req.WorkspaceID,
		Action:        req.Action,
		Context:       req.Context,
		Model:         req.Model,
		Effort:        req.Effort,
		Ephemeral:     req.Ephemeral,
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
	}{info.SessionID, info.Adapter, info.Action, info.WorkspaceID, info.CreatedAt.UTC().Format(time.RFC3339)})
}

func (s *Server) handleStartTurn(w http.ResponseWriter, r *http.Request, authSessionID string) {
	var req struct {
		Prompt  string          `json:"prompt"`
		Context json.RawMessage `json:"context"`
	}
	if status, code, msg := decodeJSONBody(w, r, MaxSessionBodyBytes, &req); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}
	turnID, err := s.sessions.StartTurn(r.Context(), authSessionID, r.PathValue("sessionId"), TurnStartRequest{
		Prompt: req.Prompt, Context: req.Context,
	})
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, struct {
		TurnID string `json:"turnId"`
	}{turnID})
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request, authSessionID string) {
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
		parsed, err := strconv.ParseUint(rawAfter[0], 10, 64)
		if rawAfter[0] == "" || err != nil {
			s.writeError(w, http.StatusBadRequest, "bad_request", "afterSeq must be a non-negative integer")
			return
		}
		afterSeq = parsed
	}
	if _, ok := w.(http.Flusher); !ok {
		s.writeError(w, http.StatusInternalServerError, "internal_error", "streaming unsupported")
		return
	}

	replay, sub, closed, hub, err := s.sessions.SubscribeEvents(authSessionID, r.PathValue("sessionId"), afterSeq)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if sub != nil {
		defer hub.Unsubscribe(sub)
	}

	rc := http.NewResponseController(w)
	writeDeadline := cmp.Or(s.sseWriteDeadline, 15*time.Second)
	writeFlush := func(fn func() error) error {
		_ = rc.SetWriteDeadline(time.Now().Add(writeDeadline))
		err := fn()
		if err == nil {
			err = rc.Flush()
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return err
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	if err := writeFlush(func() error { w.WriteHeader(http.StatusOK); return nil }); err != nil {
		return
	}

	lastSeq := afterSeq
	for _, ev := range replay {
		if r.Context().Err() != nil || (sub != nil && sub.evicted.Load()) {
			return
		}
		if ev.Seq <= lastSeq {
			continue
		}
		if err := writeFlush(func() error { return writeSSEEvent(w, ev) }); err != nil {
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
		if r.Context().Err() != nil || sub.evicted.Load() {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-sub.stopCh:
			return
		case ev, open := <-sub.ch:
			if !open || sub.evicted.Load() || r.Context().Err() != nil {
				return
			}
			if ev.Seq <= lastSeq {
				continue
			}
			if err := writeFlush(func() error { return writeSSEEvent(w, ev) }); err != nil {
				return
			}
			lastSeq = ev.Seq
			if ev.Type == EventSessionClosed {
				return
			}
		case <-ticker.C:
			if err := writeFlush(func() error { _, err := io.WriteString(w, ": keepalive\n\n"); return err }); err != nil {
				return
			}
		}
	}
}

func (s *Server) handleCancelTurn(w http.ResponseWriter, r *http.Request, authSessionID string) {
	if r.Body != nil && r.Body != http.NoBody {
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, MaxPairBodyBytes)); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
				return
			}
			s.writeError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
			return
		}
	}
	canceled, err := s.sessions.CancelTurn(r.Context(), authSessionID, r.PathValue("sessionId"))
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, struct {
		Canceled bool `json:"canceled"`
	}{canceled})
}

func (s *Server) handleResolveApproval(w http.ResponseWriter, r *http.Request, authSessionID string) {
	approvalID := r.PathValue("approvalId")
	var req struct {
		Decision ApprovalDecisionKind `json:"decision"`
		OptionID string               `json:"optionId"`
	}
	if status, code, msg := decodeJSONBody(w, r, MaxSessionBodyBytes, &req); status != 0 {
		s.writeError(w, status, code, msg)
		return
	}
	resolved, err := s.sessions.ResolveApproval(authSessionID, r.PathValue("sessionId"), approvalID, ApprovalDecision{
		Decision: req.Decision, OptionID: req.OptionID,
	})
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, struct {
		ApprovalID string               `json:"approvalId"`
		Decision   ApprovalDecisionKind `json:"decision"`
		OptionID   string               `json:"optionId,omitempty"`
	}{approvalID, resolved.Decision, resolved.OptionID})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request, authSessionID string) {
	if err := s.sessions.DeleteSession(r.Context(), authSessionID, r.PathValue("sessionId")); err != nil {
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
	s.writeJSON(w, status, ErrorResponse{Error: code, Message: s.currentRedactor().scrubString(msg)})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, target any) (int, string, string) {
	if r.Body == nil {
		return http.StatusBadRequest, "bad_request", "request body is required"
	}
	if mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type"))); err != nil || mediaType != "application/json" {
		return http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json"
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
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
