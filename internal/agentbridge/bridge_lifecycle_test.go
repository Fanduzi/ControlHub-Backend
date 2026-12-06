package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return filepath.Clean(resolved)
}

func pinnedTestMCPConfig(t *testing.T, rawURL, token string, args ...string) MCPConfig {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "controlhub-mcp")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho '{\"supportsAllowedTools\":true,\"supportsEnvVarFlags\":true}'\n"), 0o755); err != nil {
		t.Fatalf("write fake controlhub-mcp: %v", err)
	}
	digest, err := hashFileSHA256(binPath)
	if err != nil {
		t.Fatalf("hashFileSHA256: %v", err)
	}
	return MCPConfig{
		Command:       binPath,
		BinarySHA256:  digest,
		Args:          append([]string(nil), args...),
		URL:           rawURL,
		PersonalToken: token,
	}
}

type fakeRuntime struct {
	id          string
	displayName string
	available   bool
	unavailMsg  string

	mu            sync.Mutex
	startRequests []SessionStartRequest
	handles       []*fakeSessionHandle
	onStart       func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error)
	onStartCtx    func(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error)
}

func (r *fakeRuntime) ID() string          { return r.id }
func (r *fakeRuntime) DisplayName() string { return r.displayName }
func (r *fakeRuntime) Available() (bool, string) {
	return r.available, r.unavailMsg
}

func (r *fakeRuntime) StartSession(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
	r.mu.Lock()
	r.startRequests = append(r.startRequests, req)
	hookCtx := r.onStartCtx
	hook := r.onStart
	r.mu.Unlock()

	if hookCtx != nil {
		h, err := hookCtx(ctx, req, cb)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.handles = append(r.handles, h)
		r.mu.Unlock()
		return h, nil
	}
	if hook != nil {
		h, err := hook(req, cb)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.handles = append(r.handles, h)
		r.mu.Unlock()
		return h, nil
	}

	h := &fakeSessionHandle{
		sessionID: req.SessionID,
		cb:        cb,
	}
	r.mu.Lock()
	r.handles = append(r.handles, h)
	r.mu.Unlock()
	return h, nil
}

func (r *fakeRuntime) closedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, h := range r.handles {
		if h.isClosed() {
			n++
		}
	}
	return n
}

type fakeSessionHandle struct {
	sessionID string
	cb        SessionCallbacks

	onStartTurn  func(ctx context.Context, req TurnStartRequest, cb SessionCallbacks) (string, error)
	onCancelTurn func(ctx context.Context, turnID string, cb SessionCallbacks) error
	onClose      func(ctx context.Context) error

	mu              sync.Mutex
	closed          bool
	turnSeq         int
	canceledTurns   []string
	onTransportGone func()
}

func (h *fakeSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	h.onTransportGone = fn
	h.mu.Unlock()
}

func (h *fakeSessionHandle) triggerTransportClosed() {
	h.mu.Lock()
	fn := h.onTransportGone
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (h *fakeSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	if h.onStartTurn != nil {
		return h.onStartTurn(ctx, req, h.cb)
	}
	turnID := strings.TrimSpace(req.TurnID)
	if turnID == "" {
		h.mu.Lock()
		h.turnSeq++
		turnID = fmt.Sprintf("turn_default_%d", h.turnSeq)
		h.mu.Unlock()
	}
	h.cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: turnID, Payload: json.RawMessage(`{"turnId":"` + turnID + `"}`)})
	h.cb.Emit(BridgeEvent{Type: EventMessageDelta, TurnID: turnID, Payload: json.RawMessage(`{"delta":"ok"}`)})
	h.cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: turnID, Payload: json.RawMessage(`{"turnId":"` + turnID + `","stopReason":"end_turn"}`)})
	return turnID, nil
}

func (h *fakeSessionHandle) CancelTurn(ctx context.Context, turnID string) error {
	h.mu.Lock()
	h.canceledTurns = append(h.canceledTurns, turnID)
	h.mu.Unlock()
	if h.onCancelTurn != nil {
		return h.onCancelTurn(ctx, turnID, h.cb)
	}
	return nil
}

func (h *fakeSessionHandle) Close(ctx context.Context) error {
	if h.onClose != nil {
		if err := h.onClose(ctx); err != nil {
			h.mu.Lock()
			h.closed = true
			h.mu.Unlock()
			return err
		}
	}
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	return nil
}

func (h *fakeSessionHandle) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

func readSSEFrames(t *testing.T, body io.Reader, wantCount int) ([]sseFrame, []string) {
	t.Helper()
	scanner := bufio.NewScanner(body)
	var frames []sseFrame
	var comments []string
	var cur sseFrame
	hasField := false

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasField {
				frames = append(frames, cur)
				cur = sseFrame{}
				hasField = false
				if wantCount > 0 && len(frames) >= wantCount {
					break
				}
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			comments = append(comments, line)
			continue
		}
		if v, ok := strings.CutPrefix(line, "id: "); ok {
			cur.ID = v
			hasField = true
		} else if v, ok := strings.CutPrefix(line, "event: "); ok {
			cur.Event = v
			hasField = true
		} else if v, ok := strings.CutPrefix(line, "data: "); ok {
			cur.Data = v
			hasField = true
		}
	}
	return frames, comments
}

func readSSEFramesUntilEvent(t *testing.T, body io.Reader, stopEvent string) []sseFrame {
	t.Helper()
	scanner := bufio.NewScanner(body)
	var frames []sseFrame
	var cur sseFrame
	hasField := false

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasField {
				frames = append(frames, cur)
				done := cur.Event == stopEvent
				cur = sseFrame{}
				hasField = false
				if done {
					break
				}
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "id: "); ok {
			cur.ID = v
			hasField = true
		} else if v, ok := strings.CutPrefix(line, "event: "); ok {
			cur.Event = v
			hasField = true
		} else if v, ok := strings.CutPrefix(line, "data: "); ok {
			cur.Data = v
			hasField = true
		}
	}
	return frames
}

func doBridgeRequest(t *testing.T, client *http.Client, method, url, origin, token string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	return resp
}

func TestPairingRateLimitExpiryAndIdleTTL(t *testing.T) {
	t.Run("lockout after 10 failed attempts returns 429 even for valid code", func(t *testing.T) {
		srv, err := NewServer(Config{
			AllowedOrigins: []string{"http://localhost:3000"},
		})
		if err != nil {
			t.Fatal(err)
		}
		validCode := srv.PairingCode()
		if !strings.HasPrefix(validCode, "CHB-") || len(validCode) < 28 {
			t.Fatalf("unexpected generated pairing code format: %q", validCode)
		}

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		for i := 1; i <= 10; i++ {
			resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", "http://localhost:3000", "", map[string]string{
				"pairingCode": fmt.Sprintf("CHB-WRONG-%02d", i),
			})
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("failed attempt %d status = %d, want 401", i, resp.StatusCode)
			}
		}

		// Health now reports pairingAvailable: false.
		hResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/health", "", "", nil)
		var health struct {
			PairingAvailable bool `json:"pairingAvailable"`
		}
		if err := json.NewDecoder(hResp.Body).Decode(&health); err != nil {
			t.Fatal(err)
		}
		hResp.Body.Close()
		if health.PairingAvailable {
			t.Fatal("expected pairingAvailable=false after lockout")
		}

		// 11th attempt with the VALID code must fail closed with 429 rate_limited.
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", "http://localhost:3000", "", map[string]string{
			"pairingCode": validCode,
		})
		var errBody ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || errBody.Error != "rate_limited" {
			t.Fatalf("locked pair response = %d %+v, want 429 rate_limited", resp.StatusCode, errBody)
		}
	})

	t.Run("pairing expiry, single-use reuse rejection, idle TTL, and absolute TTL", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}

		// Sub-case A: pairing expires after PairingTTL.
		srvExpired, err := NewServer(Config{
			AllowedOrigins: []string{"http://localhost:3000"},
			PairingCode:    "CHB-EXPIRINGTESTCODE1234567",
			PairingTTL:     10 * time.Minute,
			Now:            clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		advance(11 * time.Minute)
		if srvExpired.auth.PairingAvailable() {
			t.Fatal("expected expired pairing code to report unavailable")
		}
		if _, _, _, err := srvExpired.auth.Pair("CHB-EXPIRINGTESTCODE1234567"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized on expired pairing code, got %v", err)
		}

		// Sub-case B: single-use consumption + idle TTL + absolute TTL.
		srv, err := NewServer(Config{
			AllowedOrigins: []string{"http://localhost:3000"},
			PairingTTL:     10 * time.Minute,
			SessionTTL:     8 * time.Hour,
			SessionIdleTTL: 2 * time.Hour,
			Now:            clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		code := srv.PairingCode()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", "http://localhost:3000", "", map[string]string{
			"pairingCode": code,
		})
		var pairResp struct {
			SessionToken string `json:"sessionToken"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&pairResp); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || pairResp.SessionToken == "" {
			t.Fatalf("pair failed: status=%d token=%q", resp.StatusCode, pairResp.SessionToken)
		}

		// Reuse of the same pairing code returns 401.
		reuseResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", "http://localhost:3000", "", map[string]string{
			"pairingCode": code,
		})
		reuseResp.Body.Close()
		if reuseResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("reused pairing code status = %d, want 401", reuseResp.StatusCode)
		}

		// Active token works before idle timeout (1h).
		advance(1 * time.Hour)
		capResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", "http://localhost:3000", pairResp.SessionToken, nil)
		capResp.Body.Close()
		if capResp.StatusCode != http.StatusOK {
			t.Fatalf("capabilities after 1h status = %d, want 200", capResp.StatusCode)
		}

		// Idle timeout (> 2h without activity) invalidates session.
		advance(2*time.Hour + time.Second)
		capResp = doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", "http://localhost:3000", pairResp.SessionToken, nil)
		capResp.Body.Close()
		if capResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("capabilities after idle timeout status = %d, want 401", capResp.StatusCode)
		}

		// Sub-case C: absolute TTL (8h) expires even with continuous activity inside idle TTL.
		srvAbs, err := NewServer(Config{
			AllowedOrigins: []string{"http://localhost:3000"},
			PairingTTL:     10 * time.Minute,
			SessionTTL:     8 * time.Hour,
			SessionIdleTTL: 2 * time.Hour,
			Now:            clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		absToken, _, _, err := srvAbs.auth.Pair(srvAbs.PairingCode())
		if err != nil {
			t.Fatalf("Pair for absolute TTL: %v", err)
		}
		for i := 0; i < 7; i++ {
			advance(1 * time.Hour)
			if _, ok := srvAbs.auth.Authenticate("Bearer " + absToken); !ok {
				t.Fatalf("expected token valid at hour %d", i+1)
			}
		}
		advance(1*time.Hour + time.Second)
		if _, ok := srvAbs.auth.Authenticate("Bearer " + absToken); ok {
			t.Fatal("expected token expired after absolute 8h TTL")
		}
	})
}

func TestBridgeFullLifecycleStreamingApprovalsAndRevoke(t *testing.T) {
	wsDir := t.TempDir()
	repoDir := filepath.Join(wsDir, "payments-api")
	if err := os.Mkdir(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedRepo, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}

	const personalToken = "chmp_super_secret_token_do_not_leak_999"

	var (
		turnBlockMu sync.Mutex
		turnRelease chan struct{}
		approvalRes chan struct {
			dec ApprovalDecision
			err error
		}
	)

	rt := &fakeRuntime{
		id:          "fake",
		displayName: "Fake Local Agent",
		available:   true,
	}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{
			sessionID: req.SessionID,
			cb:        cb,
		}
		h.onStartTurn = func(ctx context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			switch turnReq.Prompt {
			case "blocking-turn":
				turnBlockMu.Lock()
				rel := make(chan struct{})
				turnRelease = rel
				turnBlockMu.Unlock()

				turnID := turnReq.TurnID
				cb.Emit(BridgeEvent{
					Type:    EventTurnStarted,
					TurnID:  turnID,
					Payload: json.RawMessage(`{"turnId":"` + turnID + `"}`),
				})
				go func() {
					// Emit delta containing personalToken to prove redaction.
					cb.Emit(BridgeEvent{
						Type:    EventMessageDelta,
						TurnID:  turnID,
						Payload: json.RawMessage(`{"delta":"token=` + personalToken + ` ok"}`),
					})
					<-rel
					cb.Emit(BridgeEvent{
						Type:    EventTurnCompleted,
						TurnID:  turnID,
						Payload: json.RawMessage(`{"turnId":"` + turnID + `","stopReason":"end_turn"}`),
					})
				}()
				return "turn_blocking", nil

			case "approval-turn":
				turnID := turnReq.TurnID
				h.mu.Lock()
				h.turnSeq++
				rtTurnID := fmt.Sprintf("turn_approval_%d", h.turnSeq)
				h.mu.Unlock()
				resCh := make(chan struct {
					dec ApprovalDecision
					err error
				}, 1)
				turnBlockMu.Lock()
				approvalRes = resCh
				turnBlockMu.Unlock()

				cb.Emit(BridgeEvent{
					Type:    EventTurnStarted,
					TurnID:  turnID,
					Payload: json.RawMessage(`{"turnId":"` + turnID + `"}`),
				})
				go func() {
					dec, reqErr := cb.RequestApproval(context.Background(), ApprovalRequest{
						TurnID:  turnID,
						Kind:    ApprovalKindCommand,
						Title:   "Run unit tests",
						Command: "go test ./...",
						Cwd:     req.WorkspaceDir,
						Options: []ApprovalOption{
							{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
							{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
						},
					})
					resCh <- struct {
						dec ApprovalDecision
						err error
					}{dec: dec, err: reqErr}
					cb.Emit(BridgeEvent{
						Type:    EventTurnCompleted,
						TurnID:  turnID,
						Payload: json.RawMessage(`{"turnId":"` + turnID + `","stopReason":"end_turn"}`),
					})
				}()
				return rtTurnID, nil

			case "cancel-turn":
				turnID := turnReq.TurnID
				resCh := make(chan struct {
					dec ApprovalDecision
					err error
				}, 1)
				turnBlockMu.Lock()
				approvalRes = resCh
				turnBlockMu.Unlock()

				cb.Emit(BridgeEvent{
					Type:    EventTurnStarted,
					TurnID:  turnID,
					Payload: json.RawMessage(`{"turnId":"` + turnID + `"}`),
				})
				go func() {
					dec, reqErr := cb.RequestApproval(context.Background(), ApprovalRequest{
						TurnID:  turnID,
						Kind:    ApprovalKindPermission,
						Title:   "Escalate tool permission",
						Command: "echo hi",
					})
					resCh <- struct {
						dec ApprovalDecision
						err error
					}{dec: dec, err: reqErr}
					cb.Emit(BridgeEvent{
						Type:    EventTurnCompleted,
						TurnID:  turnID,
						Payload: json.RawMessage(`{"turnId":"` + turnID + `","stopReason":"cancelled"}`),
					})
				}()
				return "turn_cancel", nil

			case "leak-error":
				return "", errors.New("upstream failed with " + personalToken)

			default:
				turnID := turnReq.TurnID
				cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: turnID, Payload: json.RawMessage(`{"turnId":"` + turnID + `"}`)})
				cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: turnID, Payload: json.RawMessage(`{"turnId":"` + turnID + `","stopReason":"end_turn"}`)})
				return "turn_quick", nil
			}
		}
		return h, nil
	}

	unavailRT := &fakeRuntime{
		id:          "acp",
		displayName: "ACP agent",
		available:   false,
		unavailMsg:  "not configured",
	}

	srv, err := NewServer(Config{
		AllowedOrigins:     []string{"http://localhost:3000"},
		Workspaces:         []string{repoDir},
		Runtimes:           []Runtime{rt, unavailRT},
		MCPConfig:          pinnedTestMCPConfig(t, "https://controlhub.example", personalToken),
		MaxSessionsPerAuth: 2,
		KeepaliveInterval:  40 * time.Millisecond,
		ApprovalTimeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	origin := "http://localhost:3000"

	// 1. Health check before pairing.
	resp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/health", "", "", nil)
	var healthResp struct {
		OK               bool   `json:"ok"`
		ProtocolVersion  string `json:"protocolVersion"`
		BridgeVersion    string `json:"bridgeVersion"`
		PairingAvailable bool   `json:"pairingAvailable"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&healthResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !healthResp.OK || healthResp.ProtocolVersion != ProtocolVersion || !healthResp.PairingAvailable {
		t.Fatalf("unexpected health response: %d %+v", resp.StatusCode, healthResp)
	}

	// 2. Pair and obtain Bearer session token.
	pairRespRaw := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]string{
		"pairingCode": srv.PairingCode(),
	})
	var pairResp struct {
		SessionToken string             `json:"sessionToken"`
		ExpiresAt    string             `json:"expiresAt"`
		Capabilities BridgeCapabilities `json:"capabilities"`
	}
	if err := json.NewDecoder(pairRespRaw.Body).Decode(&pairResp); err != nil {
		t.Fatal(err)
	}
	pairRespRaw.Body.Close()
	if pairRespRaw.StatusCode != http.StatusOK || pairResp.SessionToken == "" {
		t.Fatalf("pair failed: %d %+v", pairRespRaw.StatusCode, pairResp)
	}
	token := pairResp.SessionToken
	if !pairResp.Capabilities.MCPConfigured || len(pairResp.Capabilities.Workspaces) != 1 || pairResp.Capabilities.Workspaces[0].Label != "payments-api" {
		t.Fatalf("unexpected capabilities: %+v", pairResp.Capabilities)
	}

	// 3. Capabilities endpoint requires Bearer token.
	unauthCap := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", origin, "", nil)
	unauthCap.Body.Close()
	if unauthCap.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated capabilities status = %d, want 401", unauthCap.StatusCode)
	}
	capResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", origin, token, nil)
	capBytes, _ := io.ReadAll(capResp.Body)
	capResp.Body.Close()
	if capResp.StatusCode != http.StatusOK {
		t.Fatalf("capabilities status = %d", capResp.StatusCode)
	}
	if strings.Contains(string(capBytes), personalToken) || strings.Contains(string(capBytes), resolvedRepo) {
		t.Fatalf("capabilities leaked secret or raw filesystem path: %s", string(capBytes))
	}

	validContext := map[string]any{
		"schema":     ContextSchemaV1,
		"kind":       "query_error",
		"resourceId": 42,
	}

	// 4. Reject unknown workspaceId (400) and unavailable adapter (503).
	badWS := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter":     "fake",
		"workspaceId": "ws-404",
		"action":      "query_assist",
		"context":     validContext,
	})
	badWS.Body.Close()
	if badWS.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown workspaceId status = %d, want 400", badWS.StatusCode)
	}

	unavailResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "acp",
		"action":  "query_assist",
		"context": validContext,
	})
	unavailResp.Body.Close()
	if unavailResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unavailable adapter status = %d, want 503", unavailResp.StatusCode)
	}

	// 5. Create session #1 with ws-1.
	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter":     "fake",
		"workspaceId": "ws-1",
		"action":      "query_assist",
		"context":     validContext,
	})
	var sess1 SessionInfo
	if err := json.NewDecoder(createResp.Body).Decode(&sess1); err != nil {
		t.Fatal(err)
	}
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated || sess1.SessionID == "" || sess1.WorkspaceID != "ws-1" {
		t.Fatalf("create session 1 = %d %+v", createResp.StatusCode, sess1)
	}

	// Verify runtime received canonical WorkspaceDir and deterministic instructions.
	rt.mu.Lock()
	if len(rt.startRequests) != 1 || rt.startRequests[0].WorkspaceDir != resolvedRepo {
		t.Fatalf("unexpected start request: %+v", rt.startRequests)
	}
	if !strings.Contains(rt.startRequests[0].DeveloperInstructions, "query_assist") {
		t.Fatalf("missing action instructions: %q", rt.startRequests[0].DeveloperInstructions)
	}
	rt.mu.Unlock()

	// 6. Create session #2 without workspaceId -> ephemeral temp dir created, and 3rd hits max limit 429.
	createResp2 := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "topology_qa",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "topology"},
	})
	var sess2 SessionInfo
	_ = json.NewDecoder(createResp2.Body).Decode(&sess2)
	createResp2.Body.Close()
	if createResp2.StatusCode != http.StatusCreated {
		t.Fatalf("create session 2 status = %d, want 201", createResp2.StatusCode)
	}
	rt.mu.Lock()
	ephemeralDir := rt.startRequests[1].WorkspaceDir
	rt.mu.Unlock()
	if _, err := os.Stat(ephemeralDir); err != nil {
		t.Fatalf("expected ephemeral workspace dir %q to exist: %v", ephemeralDir, err)
	}

	limitResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "topology_qa",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "topology"},
	})
	var limitErr ErrorResponse
	_ = json.NewDecoder(limitResp.Body).Decode(&limitErr)
	limitResp.Body.Close()
	if limitResp.StatusCode != http.StatusTooManyRequests || limitErr.Error != "session_limit_reached" {
		t.Fatalf("session limit response = %d %+v, want 429 session_limit_reached", limitResp.StatusCode, limitErr)
	}

	// Delete session #2 and verify its ephemeral temp dir is removed.
	del2 := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/sessions/"+sess2.SessionID, origin, token, nil)
	del2.Body.Close()
	if del2.StatusCode != http.StatusNoContent {
		t.Fatalf("delete session 2 status = %d, want 204", del2.StatusCode)
	}
	if _, err := os.Stat(ephemeralDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral dir %q to be deleted, stat err=%v", ephemeralDir, err)
	}

	// 7. Start SSE stream on session #1 and verify blocking turn + concurrent 409 + secret redaction + keepalive.
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE headers: status=%d ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	type sseReadResult struct {
		frames   []sseFrame
		comments []string
	}
	sseDone := make(chan sseReadResult, 1)
	go func() {
		frames, comments := readSSEFrames(t, sseResp.Body, 4) // session.ready, turn.started, message.delta, turn.completed
		sseDone <- sseReadResult{frames: frames, comments: comments}
	}()

	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "blocking-turn",
	})
	turnResp.Body.Close()
	if turnResp.StatusCode != http.StatusAccepted {
		t.Fatalf("start blocking turn status = %d, want 202", turnResp.StatusCode)
	}

	// Concurrent turn MUST fail with 409 turn_in_progress.
	conflictResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "second-turn",
	})
	var conflictErr ErrorResponse
	_ = json.NewDecoder(conflictResp.Body).Decode(&conflictErr)
	conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict || conflictErr.Error != "turn_in_progress" {
		t.Fatalf("concurrent turn = %d %+v, want 409 turn_in_progress", conflictResp.StatusCode, conflictErr)
	}

	// Wait briefly so at least one : keepalive heartbeat fires on the open stream.
	time.Sleep(70 * time.Millisecond)

	// Release blocking turn.
	turnBlockMu.Lock()
	close(turnRelease)
	turnBlockMu.Unlock()

	res := <-sseDone
	cancelSSE()
	sseResp.Body.Close()

	wantTypes := []string{"session.ready", "turn.started", "message.delta", "turn.completed"}
	if len(res.frames) != len(wantTypes) {
		t.Fatalf("got %d frames, want %d: %+v", len(res.frames), len(wantTypes), res.frames)
	}
	for i, want := range wantTypes {
		if res.frames[i].Event != want {
			t.Errorf("frame[%d].Event = %q, want %q", i, res.frames[i].Event, want)
		}
		if res.frames[i].ID != fmt.Sprintf("%d", i+1) {
			t.Errorf("frame[%d].ID = %q, want %d", i, res.frames[i].ID, i+1)
		}
		if strings.Contains(res.frames[i].Data, personalToken) {
			t.Fatalf("SSE frame %d leaked personalToken: %s", i, res.frames[i].Data)
		}
	}
	if !strings.Contains(res.frames[2].Data, "[REDACTED]") {
		t.Errorf("expected redacted marker in message.delta, got %s", res.frames[2].Data)
	}
	if len(res.comments) == 0 || res.comments[0] != ": keepalive" {
		t.Errorf("expected at least one : keepalive comment, got %v", res.comments)
	}

	// Verify afterSeq=2 replays ONLY seq 3 and seq 4 cleanly.
	replayCtx, cancelReplay := context.WithTimeout(context.Background(), 2*time.Second)
	replayReq, _ := http.NewRequestWithContext(replayCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=2", nil)
	replayReq.Header.Set("Origin", origin)
	replayReq.Header.Set("Authorization", "Bearer "+token)
	replayResp, err := ts.Client().Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	replayFrames, _ := readSSEFrames(t, replayResp.Body, 2)
	cancelReplay()
	replayResp.Body.Close()
	if len(replayFrames) != 2 || replayFrames[0].ID != "3" || replayFrames[1].ID != "4" {
		t.Fatalf("afterSeq=2 replay got %+v, want seq 3 and 4", replayFrames)
	}

	// Verify HTTP error scrubbing when runtime returns an error containing personalToken.
	leakResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "leak-error",
	})
	leakBody, _ := io.ReadAll(leakResp.Body)
	leakResp.Body.Close()
	if strings.Contains(string(leakBody), personalToken) {
		t.Fatalf("HTTP error response leaked personalToken: %s", string(leakBody))
	}

	// 8. Interactive approval round-trip: invalid optionId (400), approve with optionId (200), duplicate (404).
	apprTurn := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "approval-turn",
	})
	apprTurn.Body.Close()
	if apprTurn.StatusCode != http.StatusAccepted {
		t.Fatalf("approval turn status = %d, want 202", apprTurn.StatusCode)
	}

	// Stream from afterSeq=4 to capture approval.requested (seq 5=turn.started, seq 6=approval.requested).
	apprStreamCtx, cancelApprStream := context.WithTimeout(context.Background(), 3*time.Second)
	apprReq, _ := http.NewRequestWithContext(apprStreamCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=4", nil)
	apprReq.Header.Set("Origin", origin)
	apprReq.Header.Set("Authorization", "Bearer "+token)
	apprResp, err := ts.Client().Do(apprReq)
	if err != nil {
		t.Fatal(err)
	}
	apprFrames, _ := readSSEFrames(t, apprResp.Body, 2)
	if len(apprFrames) != 2 || apprFrames[1].Event != "approval.requested" {
		cancelApprStream()
		apprResp.Body.Close()
		t.Fatalf("expected approval.requested frame, got %+v", apprFrames)
	}
	var apprEnv struct {
		Payload struct {
			ApprovalID string `json:"approvalId"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(apprFrames[1].Data), &apprEnv); err != nil {
		t.Fatal(err)
	}
	approvalID := apprEnv.Payload.ApprovalID
	if approvalID == "" {
		t.Fatal("missing approvalId in approval.requested payload")
	}

	// Unknown optionId must return 400 and leave approval pending.
	badOpt := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/approvals/"+approvalID, origin, token, map[string]string{
		"decision": "approve",
		"optionId": "invalid_opt",
	})
	badOpt.Body.Close()
	if badOpt.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid optionId status = %d, want 400", badOpt.StatusCode)
	}

	// Valid approval resolution with opaque public optionId "opt-1" (mapped back to "allow_once" for runtime).
	if strings.Contains(apprFrames[1].Data, `"optionId":"allow_once"`) {
		t.Fatalf("raw runtime optionId leaked in approval.requested: %s", apprFrames[1].Data)
	}
	okOpt := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/approvals/"+approvalID, origin, token, map[string]string{
		"decision": "approve",
		"optionId": "opt-1",
	})
	okOpt.Body.Close()
	if okOpt.StatusCode != http.StatusOK {
		t.Fatalf("approve status = %d, want 200", okOpt.StatusCode)
	}

	// Second resolution for same approvalId returns 404.
	dupOpt := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/approvals/"+approvalID, origin, token, map[string]string{
		"decision": "decline",
	})
	dupOpt.Body.Close()
	if dupOpt.StatusCode != http.StatusNotFound {
		t.Fatalf("duplicate approval status = %d, want 404", dupOpt.StatusCode)
	}

	// Verify runtime received ApprovalApprove + allow_once and SSE emits approval.resolved + turn.completed.
	turnBlockMu.Lock()
	resCh := approvalRes
	turnBlockMu.Unlock()
	gotAppr := <-resCh
	if gotAppr.err != nil || gotAppr.dec.Decision != ApprovalApprove || gotAppr.dec.OptionID != "allow_once" {
		t.Fatalf("runtime approval result = (%+v, %v), want approve/allow_once", gotAppr.dec, gotAppr.err)
	}

	afterApprFrames, _ := readSSEFrames(t, apprResp.Body, 2) // approval.resolved, turn.completed
	cancelApprStream()
	apprResp.Body.Close()
	if len(afterApprFrames) != 2 || afterApprFrames[0].Event != "approval.resolved" || afterApprFrames[1].Event != "turn.completed" {
		t.Fatalf("expected approval.resolved + turn.completed, got %+v", afterApprFrames)
	}

	// 9. Explicit decline approval round-trip + invalid afterSeq check + idle cancel check.
	badAfter := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=-1", origin, token, nil)
	badAfter.Body.Close()
	if badAfter.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative afterSeq status = %d, want 400", badAfter.StatusCode)
	}

	idleCancel := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/cancel", origin, token, nil)
	var idleCancelBody struct {
		Canceled bool `json:"canceled"`
	}
	_ = json.NewDecoder(idleCancel.Body).Decode(&idleCancelBody)
	idleCancel.Body.Close()
	if idleCancel.StatusCode != http.StatusAccepted || idleCancelBody.Canceled {
		t.Fatalf("idle cancel = %d %+v, want 202 canceled=false", idleCancel.StatusCode, idleCancelBody)
	}

	// Decline approval round-trip.
	decTurn := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "approval-turn",
	})
	decTurn.Body.Close()
	if decTurn.StatusCode != http.StatusAccepted {
		t.Fatalf("start decline approval turn status = %d, want 202", decTurn.StatusCode)
	}
	decCtx, cancelDecSSE := context.WithTimeout(context.Background(), 3*time.Second)
	decReq, _ := http.NewRequestWithContext(decCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=8", nil)
	decReq.Header.Set("Origin", origin)
	decReq.Header.Set("Authorization", "Bearer "+token)
	decResp, err := ts.Client().Do(decReq)
	if err != nil {
		t.Fatal(err)
	}
	decFrames, _ := readSSEFrames(t, decResp.Body, 2)
	var decEnv struct {
		Payload struct {
			ApprovalID string `json:"approvalId"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(decFrames[1].Data), &decEnv); err != nil {
		t.Fatal(err)
	}
	declineHTTP := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/approvals/"+decEnv.Payload.ApprovalID, origin, token, map[string]string{
		"decision": "decline",
	})
	declineHTTP.Body.Close()
	if declineHTTP.StatusCode != http.StatusOK {
		t.Fatalf("decline status = %d, want 200", declineHTTP.StatusCode)
	}
	turnBlockMu.Lock()
	decResCh := approvalRes
	turnBlockMu.Unlock()
	gotDecline := <-decResCh
	if gotDecline.err != nil || gotDecline.dec.Decision != ApprovalDecline {
		t.Fatalf("runtime decline result = (%+v, %v), want decline/nil", gotDecline.dec, gotDecline.err)
	}
	decAfter, _ := readSSEFrames(t, decResp.Body, 2)
	cancelDecSSE()
	decResp.Body.Close()
	if len(decAfter) != 2 || decAfter[0].Event != "approval.resolved" || !strings.Contains(decAfter[0].Data, `"decline"`) || decAfter[1].Event != "turn.completed" {
		t.Fatalf("expected approval.resolved(decline) + turn.completed, got %+v", decAfter)
	}

	// 10. Cancel turn interrupts active turn AND cancels pending approval fail-closed.
	cancelTurnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "cancel-turn",
	})
	cancelTurnResp.Body.Close()
	if cancelTurnResp.StatusCode != http.StatusAccepted {
		t.Fatalf("start cancel-turn status = %d, want 202", cancelTurnResp.StatusCode)
	}

	// Wait until approval.requested (seq 14) is published.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	waitReq, _ := http.NewRequestWithContext(waitCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=12", nil)
	waitReq.Header.Set("Origin", origin)
	waitReq.Header.Set("Authorization", "Bearer "+token)
	waitResp, err := ts.Client().Do(waitReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = readSSEFrames(t, waitResp.Body, 2) // turn.started, approval.requested
	cancelWait()
	waitResp.Body.Close()

	doCancel := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/cancel", origin, token, nil)
	var cancelBody struct {
		Canceled bool `json:"canceled"`
	}
	_ = json.NewDecoder(doCancel.Body).Decode(&cancelBody)
	doCancel.Body.Close()
	if doCancel.StatusCode != http.StatusAccepted || !cancelBody.Canceled {
		t.Fatalf("cancel response = %d %+v, want 202 canceled=true", doCancel.StatusCode, cancelBody)
	}

	turnBlockMu.Lock()
	cancelResCh := approvalRes
	turnBlockMu.Unlock()
	gotCanceled := <-cancelResCh
	if gotCanceled.dec.Decision != ApprovalCancel || !errors.Is(gotCanceled.err, ErrApprovalCanceled) {
		t.Fatalf("expected fail-closed cancel approval, got dec=%+v err=%v", gotCanceled.dec, gotCanceled.err)
	}

	// 11. DELETE /v1/auth/session revokes token, terminates open SSE stream immediately, AND closes active agent sessions cleanly.
	revokeSSECtx, cancelRevokeSSE := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRevokeSSE()
	revReq, _ := http.NewRequestWithContext(revokeSSECtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=0", nil)
	revReq.Header.Set("Origin", origin)
	revReq.Header.Set("Authorization", "Bearer "+token)
	revSSEResp, err := ts.Client().Do(revReq)
	if err != nil {
		t.Fatal(err)
	}

	revCh := make(chan []sseFrame, 1)
	go func() {
		frames, _ := readSSEFrames(t, revSSEResp.Body, 0) // drain until stream terminates on auth revoke
		revCh <- frames
	}()

	revokeResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/auth/session", origin, token, nil)
	revokeResp.Body.Close()
	if revokeResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/auth/session status = %d, want 204", revokeResp.StatusCode)
	}

	select {
	case <-revCh:
	case <-time.After(2 * time.Second):
		t.Fatal("open SSE stream did not terminate promptly after auth revocation")
	}
	revSSEResp.Body.Close()
	if rt.closedCount() != 2 {
		t.Fatalf("expected both runtime handles closed, got %d", rt.closedCount())
	}

	// Revoked Bearer token is immediately rejected.
	postRevoke := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", origin, token, nil)
	postRevoke.Body.Close()
	if postRevoke.StatusCode != http.StatusUnauthorized {
		t.Fatalf("capabilities after revoke status = %d, want 401", postRevoke.StatusCode)
	}
}

func TestApprovalTimeoutAndCloseFailClosed(t *testing.T) {
	t.Run("approval timeout fails closed to decline", func(t *testing.T) {
		resCh := make(chan struct {
			dec ApprovalDecision
			err error
		}, 1)

		rt := &fakeRuntime{
			id:          "fake",
			displayName: "Fake",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				return &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        cb,
					onStartTurn: func(ctx context.Context, req TurnStartRequest, cb SessionCallbacks) (string, error) {
						go func() {
							dec, err := cb.RequestApproval(context.Background(), ApprovalRequest{
								TurnID: req.TurnID,
								Kind:   ApprovalKindFileChange,
								Title:  "Modify file",
							})
							resCh <- struct {
								dec ApprovalDecision
								err error
							}{dec: dec, err: err}
						}()
						return "turn_timeout", nil
					},
				}, nil
			},
		}

		srv, err := NewServer(Config{
			AllowedOrigins:  []string{"http://localhost:3000"},
			Runtimes:        []Runtime{rt},
			ApprovalTimeout: 40 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()
		origin := "http://localhost:3000"

		pairResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]string{"pairingCode": srv.PairingCode()})
		var p struct {
			SessionToken string `json:"sessionToken"`
		}
		_ = json.NewDecoder(pairResp.Body).Decode(&p)
		pairResp.Body.Close()

		createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, p.SessionToken, map[string]any{
			"adapter": "fake",
			"action":  "investigation_draft",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "service_investigation"},
		})
		var sess SessionInfo
		_ = json.NewDecoder(createResp.Body).Decode(&sess)
		createResp.Body.Close()

		turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, p.SessionToken, map[string]any{
			"prompt": "trigger-timeout",
		})
		turnResp.Body.Close()

		out := <-resCh
		if out.dec.Decision != ApprovalDecline || !errors.Is(out.err, ErrApprovalTimeout) {
			t.Fatalf("timeout outcome = (%+v, %v), want decline/ErrApprovalTimeout", out.dec, out.err)
		}
	})

	t.Run("session delete while approval pending fails closed to cancel", func(t *testing.T) {
		resCh := make(chan struct {
			dec ApprovalDecision
			err error
		}, 1)
		requestedCh := make(chan struct{}, 1)

		rt := &fakeRuntime{
			id:          "fake",
			displayName: "Fake",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				return &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        cb,
					onStartTurn: func(ctx context.Context, req TurnStartRequest, cb SessionCallbacks) (string, error) {
						go func() {
							dec, err := cb.RequestApproval(context.Background(), ApprovalRequest{
								TurnID: req.TurnID,
								Kind:   ApprovalKindCommand,
								Title:  "Run command",
							})
							resCh <- struct {
								dec ApprovalDecision
								err error
							}{dec: dec, err: err}
						}()
						return "turn_close", nil
					},
				}, nil
			},
		}

		srv, err := NewServer(Config{
			AllowedOrigins:  []string{"http://localhost:3000"},
			Runtimes:        []Runtime{rt},
			ApprovalTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()
		origin := "http://localhost:3000"

		pairResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]string{"pairingCode": srv.PairingCode()})
		var p struct {
			SessionToken string `json:"sessionToken"`
		}
		_ = json.NewDecoder(pairResp.Body).Decode(&p)
		pairResp.Body.Close()

		createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, p.SessionToken, map[string]any{
			"adapter": "fake",
			"action":  "investigation_draft",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "saved_investigation"},
		})
		var sess SessionInfo
		_ = json.NewDecoder(createResp.Body).Decode(&sess)
		createResp.Body.Close()

		turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, p.SessionToken, map[string]any{
			"prompt": "trigger-close",
		})
		turnResp.Body.Close()

		// Deterministically wait until the pending approval is registered before DELETE.
		deadline := time.Now().Add(2 * time.Second)
		for {
			srv.sessions.mu.Lock()
			ms := srv.sessions.sessions[sess.SessionID]
			srv.sessions.mu.Unlock()
			pendingCount := 0
			if ms != nil {
				ms.mu.Lock()
				pendingCount = len(ms.approvals)
				ms.mu.Unlock()
			}
			if pendingCount > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for pending approval registration before DELETE")
			}
			time.Sleep(1 * time.Millisecond)
		}
		_ = requestedCh

		delResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/sessions/"+sess.SessionID, origin, p.SessionToken, nil)
		delResp.Body.Close()
		if delResp.StatusCode != http.StatusNoContent {
			t.Fatalf("DELETE session status = %d, want 204", delResp.StatusCode)
		}

		out := <-resCh
		if out.dec.Decision != ApprovalCancel || !errors.Is(out.err, ErrSessionClosed) {
			t.Fatalf("close outcome = (%+v, %v), want cancel/ErrSessionClosed", out.dec, out.err)
		}
	})
}

func TestEventHubRingBufferWraparound(t *testing.T) {
	hub := NewEventHub(4)
	for i := 1; i <= 10; i++ {
		ev, ok := hub.Publish(BridgeEvent{
			Type:    EventMessageDelta,
			Payload: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)),
		})
		if !ok || ev.Seq != uint64(i) {
			t.Fatalf("publish %d = (%+v, %v)", i, ev, ok)
		}
	}

	replay, sub, closed, err := hub.Subscribe(0)
	if err != nil {
		t.Fatalf("hub.Subscribe(0): %v", err)
	}
	defer hub.Unsubscribe(sub)
	if closed {
		t.Fatal("hub unexpectedly closed")
	}
	if len(replay) != 4 {
		t.Fatalf("expected 4 retained events, got %d", len(replay))
	}
	for i, wantSeq := range []uint64{7, 8, 9, 10} {
		if replay[i].Seq != wantSeq {
			t.Errorf("replay[%d].Seq = %d, want %d", i, replay[i].Seq, wantSeq)
		}
	}

	// Publish seq 11 after Subscribe and ensure live channel delivers it with no gap.
	hub.Publish(BridgeEvent{Type: EventTurnCompleted, Payload: json.RawMessage(`{}`)})
	select {
	case ev := <-sub.ch:
		if ev.Seq != 11 {
			t.Fatalf("live event seq = %d, want 11", ev.Seq)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live event")
	}

	// Publish seq 12 and Close: subscriber drains seq 12 before channel closes.
	hub.Publish(BridgeEvent{Type: EventSessionClosed, Payload: json.RawMessage(`{"reason":"done"}`)})
	hub.Close()

	ev, ok := <-sub.ch
	if !ok || ev.Seq != 12 || ev.Type != EventSessionClosed {
		t.Fatalf("expected seq 12 session.closed before close, got (%+v, %v)", ev, ok)
	}
	if _, ok := <-sub.ch; ok {
		t.Fatal("expected subscriber channel closed after draining final event")
	}
}

func TestClosedSessionSSEReplayAndAuthPurge(t *testing.T) {
	var nowMu sync.Mutex
	currentNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentNow
	}
	advanceNow := func(d time.Duration) {
		nowMu.Lock()
		currentNow = currentNow.Add(d)
		nowMu.Unlock()
	}

	var handleMu sync.Mutex
	handles := make(map[string]*fakeSessionHandle)
	rt := &fakeRuntime{
		id:          "fake",
		displayName: "Fake",
		available:   true,
		onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
			h := &fakeSessionHandle{
				sessionID: req.SessionID,
				cb:        cb,
				onStartTurn: func(_ context.Context, _ TurnStartRequest, cb SessionCallbacks) (string, error) {
					cb.Emit(BridgeEvent{
						SessionID: req.SessionID,
						TurnID:    "rt_replay_1",
						Type:      EventTurnStarted,
						Payload:   json.RawMessage(`{"turnId":"rt_replay_1"}`),
					})
					return "rt_replay_1", nil
				},
			}
			handleMu.Lock()
			handles[req.SessionID] = h
			handleMu.Unlock()
			return h, nil
		},
	}

	srv, err := NewServer(Config{
		AllowedOrigins:     []string{"http://localhost:3000"},
		Runtimes:           []Runtime{rt},
		MaxSessionsPerAuth: 1,
		EventBufferSize:    8,
		Now:                nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	origin := "http://localhost:3000"

	// Pair owning auth session A and separate cross-auth session B.
	pairToken := func() string {
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]string{"pairingCode": srv.PairingCode()})
		defer resp.Body.Close()
		var p struct {
			SessionToken string `json:"sessionToken"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		return p.SessionToken
	}
	tokenA := pairToken()
	// Register a second valid auth session B directly to test HTTP cross-auth isolation (404).
	tokenB := "chb_cross_auth_replay_test_token_b"
	authBCtx, authBCancel := context.WithCancel(context.Background())
	defer authBCancel()
	srv.auth.mu.Lock()
	srv.auth.sessions["auth_cross_b"] = &authSession{
		id:         "auth_cross_b",
		tokenHash:  sha256.Sum256([]byte(tokenB)),
		expiresAt:  nowFn().Add(time.Hour),
		lastSeenAt: nowFn(),
		ctx:        authBCtx,
		cancel:     authBCancel,
	}
	srv.auth.mu.Unlock()

	createSession := func(token string) SessionInfo {
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST /v1/sessions status=%d body=%s", resp.StatusCode, string(body))
		}
		var info SessionInfo
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			t.Fatal(err)
		}
		return info
	}

	// 1. Create Session 1 under authA, start a turn (no SSE client connected).
	sess1 := createSession(tokenA)
	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess1.SessionID+"/turns", origin, tokenA, map[string]any{
		"prompt": "crash-while-disconnected",
	})
	turnResp.Body.Close()
	if turnResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /turns status=%d, want 202", turnResp.StatusCode)
	}

	handleMu.Lock()
	h1 := handles[sess1.SessionID]
	handleMu.Unlock()
	// Emit 10 message deltas (overflowing EventBufferSize=8 so seq=1 is evicted!),
	// then turn.failed, then trigger transport exit (OnTransportClosed).
	for i := 0; i < 10; i++ {
		h1.cb.Emit(BridgeEvent{
			SessionID: sess1.SessionID,
			TurnID:    "rt_replay_1",
			Type:      EventMessageDelta,
			Payload:   json.RawMessage(fmt.Sprintf(`{"delta":"chunk-%d"}`, i)),
		})
	}
	h1.cb.Emit(BridgeEvent{
		SessionID: sess1.SessionID,
		TurnID:    "rt_replay_1",
		Type:      EventTurnFailed,
		Payload:   json.RawMessage(`{"turnId":"rt_replay_1","code":"process_exited","message":"crashed"}`),
	})
	h1.triggerTransportClosed()

	// 2. Disconnected owning client reconnecting AFTER exit receives retained turn.failed + session.closed!
	replayCtx, cancelReplay := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelReplay()
	replayReq, _ := http.NewRequestWithContext(replayCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=10", nil)
	replayReq.Header.Set("Origin", origin)
	replayReq.Header.Set("Authorization", "Bearer "+tokenA)
	replayResp, err := ts.Client().Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	if replayResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(replayResp.Body)
		replayResp.Body.Close()
		t.Fatalf("closed-session SSE replay status=%d body=%s, want 200", replayResp.StatusCode, string(body))
	}
	frames, _ := readSSEFrames(t, replayResp.Body, 0) // MUST reach clean EOF without blocking!
	replayResp.Body.Close()
	var sawTurnFailed, sawSessionClosed bool
	for _, f := range frames {
		if f.Event == string(EventTurnFailed) {
			sawTurnFailed = true
		}
		if f.Event == string(EventSessionClosed) {
			sawSessionClosed = true
		}
	}
	if !sawTurnFailed || !sawSessionClosed {
		t.Fatalf("closed-session SSE replay missing events (failed=%v closed=%v): %+v", sawTurnFailed, sawSessionClosed, frames)
	}

	// 3. Active concurrency quota slot (1/1) MUST ALREADY be released the instant
	// session.closed is observed — NO retry loop! Very first POST MUST return 201!
	resp2 := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, tokenA, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("first POST /v1/sessions immediately after observing session.closed status=%d body=%s, want 201 (atomic quota release)", resp2.StatusCode, string(body2))
	}
	var sess2 SessionInfo
	if err := json.Unmarshal(body2, &sess2); err != nil {
		t.Fatal(err)
	}

	// 4. Evicted cursor on closed session MUST return 410 replay_gap!
	gapResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=1", origin, tokenA, nil)
	gapBody, _ := io.ReadAll(gapResp.Body)
	gapResp.Body.Close()
	if gapResp.StatusCode != http.StatusGone || !strings.Contains(string(gapBody), "replay_gap") {
		t.Fatalf("evicted closed-session cursor status=%d body=%s, want 410 replay_gap", gapResp.StatusCode, string(gapBody))
	}

	// 5. Cross-auth access to closed session replay MUST return 404!
	crossResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=0", origin, tokenB, nil)
	crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-auth closed-session replay status=%d, want 404", crossResp.StatusCode)
	}

	// 6. Active-session mutation endpoints MUST still reject closed sessions with 404!
	for _, mut := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/v1/sessions/" + sess1.SessionID + "/turns", map[string]any{"prompt": "hi"}},
		{http.MethodPost, "/v1/sessions/" + sess1.SessionID + "/cancel", nil},
		{http.MethodPost, "/v1/sessions/" + sess1.SessionID + "/approvals/appr_x", map[string]any{"decision": "approve"}},
		{http.MethodDelete, "/v1/sessions/" + sess1.SessionID, nil},
	} {
		resp := doBridgeRequest(t, ts.Client(), mut.method, ts.URL+mut.path, origin, tokenA, mut.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("mutation %s %s on closed session status=%d, want 404", mut.method, mut.path, resp.StatusCode)
		}
	}

	// 7. TTL eviction removes expired closed replay entries cleanly!
	// First verify Session 2 closed replay works before TTL, then advance clock past 5m.
	del2 := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/sessions/"+sess2.SessionID, origin, tokenA, nil)
	del2.Body.Close()
	if del2.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE sess2 status=%d, want 204", del2.StatusCode)
	}
	advanceNow(closedReplayTTL + time.Second)
	expiredResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess1.SessionID+"/events?afterSeq=0", origin, tokenA, nil)
	expiredResp.Body.Close()
	if expiredResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired closed-session replay status=%d, want 404", expiredResp.StatusCode)
	}

	// 8. Auth disconnect (DELETE /v1/auth/session -> CloseByAuthSession) purges retained closed replays immediately!
	sess3 := createSession(tokenA)
	handleMu.Lock()
	h3 := handles[sess3.SessionID]
	handleMu.Unlock()
	h3.triggerTransportClosed()

	// Confirm sess3 is retained before auth disconnect.
	waitRetained := time.Now().Add(2 * time.Second)
	for {
		resp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess3.SessionID+"/events?afterSeq=0", origin, tokenA, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && strings.Contains(string(body), string(EventSessionClosed)) {
			break
		}
		if time.Now().After(waitRetained) {
			t.Fatalf("sess3 replay did not show session.closed: status=%d body=%s", resp.StatusCode, string(body))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Capture owning authID via SessionManager.closedReplays, disconnect authA, and assert purge!
	var ownerAuthID string
	srv.sessions.mu.Lock()
	if entry, ok := srv.sessions.closedReplays[sess3.SessionID]; ok {
		ownerAuthID = entry.ownerAuthSessionID
	}
	srv.sessions.mu.Unlock()
	if ownerAuthID == "" {
		t.Fatal("expected sess3 in SessionManager.closedReplays before auth disconnect")
	}

	revokeResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/auth/session", origin, tokenA, nil)
	revokeResp.Body.Close()
	if revokeResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/auth/session status=%d, want 204", revokeResp.StatusCode)
	}
	if _, _, _, _, err := srv.sessions.SubscribeEvents(ownerAuthID, sess3.SessionID, 0); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("SubscribeEvents after auth disconnect err=%v, want ErrSessionNotFound", err)
	}
}

// TestEphemeralWorkspaceRecursiveCleanupAndErrorHandling verifies Round-19 Item 10:
// populated non-writable nested subdirectories (0500 dirs containing 0400 files)
// inside an ephemeral session workspace are removed cleanly on session close with
// zero leftover files or cleanup errors, and remaining OS removal failures are
// recorded honestly with secret redaction rather than silently discarded.
func TestEphemeralWorkspaceRecursiveCleanupAndErrorHandling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 0500/0400 directory/file mode enforcement test runs on Unix")
	}

	var createdWorkspaceDir string
	rt := &fakeRuntime{
		id:          "fake",
		displayName: "Fake",
		available:   true,
		onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
			createdWorkspaceDir = req.WorkspaceDir
			// Temporarily unlock root to populate nested 0500 dirs and a 0400 file,
			// then lock every level back down to 0500/0400 before returning.
			if err := os.Chmod(req.WorkspaceDir, 0o700); err != nil {
				return nil, err
			}
			nested := filepath.Join(req.WorkspaceDir, "sub", "deep")
			if err := os.MkdirAll(nested, 0o700); err != nil {
				return nil, err
			}
			roFile := filepath.Join(nested, "readonly.txt")
			if err := os.WriteFile(roFile, []byte("locked"), 0o400); err != nil {
				return nil, err
			}
			if err := os.Chmod(nested, 0o500); err != nil {
				return nil, err
			}
			if err := os.Chmod(filepath.Join(req.WorkspaceDir, "sub"), 0o500); err != nil {
				return nil, err
			}
			// Item 5 (R22) + Item 1 (R23): Populate 0400 (read-only, non-searchable),
			// 0000 (completely unreadable/unsearchable), AND a depth-140 nested tree,
			// then even strip the workspace root itself to 0000 to prove pinned-FD +
			// iterative os.Root cleanup unlocks and deletes everything cleanly with
			// zero path-based os.Chmod and no depth-128 cap!
			roOnlyNested := filepath.Join(req.WorkspaceDir, "ro400_sub", "ro400_deep")
			if err := os.MkdirAll(roOnlyNested, 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(roOnlyNested, "ro400.txt"), []byte("four-hundred"), 0o400); err != nil {
				return nil, err
			}
			if err := os.Chmod(roOnlyNested, 0o400); err != nil {
				return nil, err
			}
			if err := os.Chmod(filepath.Join(req.WorkspaceDir, "ro400_sub"), 0o400); err != nil {
				return nil, err
			}

			zeroNested := filepath.Join(req.WorkspaceDir, "zero_sub", "zero_deep")
			if err := os.MkdirAll(zeroNested, 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(zeroNested, "trapped.txt"), []byte("zero"), 0o400); err != nil {
				return nil, err
			}
			if err := os.Chmod(zeroNested, 0o000); err != nil {
				return nil, err
			}
			if err := os.Chmod(filepath.Join(req.WorkspaceDir, "zero_sub"), 0o000); err != nil {
				return nil, err
			}

			// Depth 140 (> 128) nested directory chain with restricted dirs.
			deepDirs := make([]string, 0, 140)
			cur := req.WorkspaceDir
			for i := 0; i < 140; i++ {
				cur = filepath.Join(cur, "d")
				if err := os.Mkdir(cur, 0o700); err != nil {
					return nil, err
				}
				deepDirs = append(deepDirs, cur)
			}
			if err := os.WriteFile(filepath.Join(cur, "leaf.txt"), []byte("depth140"), 0o400); err != nil {
				return nil, err
			}
			for i := len(deepDirs) - 1; i >= 0; i-- {
				switch i % 3 {
				case 0:
					_ = os.Chmod(deepDirs[i], 0o500)
				case 1:
					_ = os.Chmod(deepDirs[i], 0o400)
				case 2:
					_ = os.Chmod(deepDirs[i], 0o000)
				}
			}

			// Even strip the workspace root itself to 0000; pinned dirFD.Chmod(0o700)
			// must restore it with zero path-based os.Chmod!
			if err := os.Chmod(req.WorkspaceDir, 0o000); err != nil {
				return nil, err
			}
			return &fakeSessionHandle{}, nil
		},
	}

	const secret = "chmp_cleanup_secret_token_99"
	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes: []Runtime{rt},
		MCPConfig: MCPConfig{
			PersonalToken: secret,
		},
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_r19_ws",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if createdWorkspaceDir == "" {
		t.Fatal("expected ephemeral workspace dir to be created")
	}

	if err := mgr.DeleteSession(context.Background(), "auth_r19_ws", sess.SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, statErr := os.Stat(createdWorkspaceDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ephemeral workspace %q still exists after session close (stat err=%v)", createdWorkspaceDir, statErr)
	}
	mgr.mu.Lock()
	cleanupErrs := mgr.workspaceCleanupErrors
	mgr.mu.Unlock()
	if cleanupErrs != 0 {
		t.Fatalf("workspaceCleanupErrors = %d, want 0", cleanupErrs)
	}

	// Verify cleanupSessionWorkspace records & redacts genuine OS removal errors
	// (when a non-root user cannot unlink from a read-only parent directory).
	if os.Geteuid() != 0 {
		lockedParent := filepath.Join(t.TempDir(), "parent_"+secret)
		victim := filepath.Join(lockedParent, "child")
		if err := os.MkdirAll(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedParent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(lockedParent, 0o700)
			_ = os.RemoveAll(lockedParent)
		})

		var hookCalled bool
		mgr.mu.Lock()
		mgr.onWorkspaceCleanupError = func(error) { hookCalled = true }
		mgr.mu.Unlock()

		if err := mgr.cleanupSessionWorkspace(victim); err == nil {
			t.Fatal("expected cleanupSessionWorkspace to return OS removal error for read-only parent")
		}
		mgr.mu.Lock()
		gotErrs := mgr.workspaceCleanupErrors
		lastErr := mgr.lastWorkspaceCleanupErr
		mgr.mu.Unlock()
		if !hookCalled || gotErrs != 1 {
			t.Fatalf("expected cleanup error recorded once (hookCalled=%v count=%d)", hookCalled, gotErrs)
		}
		if strings.Contains(lastErr, secret) {
			t.Fatalf("lastWorkspaceCleanupErr leaked secret: %q", lastErr)
		}
	}

	// Item 5: Safe POSIX workspace cleanup MUST NEVER chmod regular files or hard
	// links on Unix — verify an external 0444 file hard-linked inside a 0500 nested
	// scratch subdirectory is unlinked cleanly while keeping its exact 0444 mode!
	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "external_readonly.txt")
	if err := os.WriteFile(extFile, []byte("precious"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(extFile, 0o444); err != nil {
		t.Fatal(err)
	}

	var hardLinkWS string
	rtLink := &fakeRuntime{
		id:          "fake_hl",
		displayName: "FakeHL",
		available:   true,
		onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
			hardLinkWS = req.WorkspaceDir
			if err := os.Chmod(req.WorkspaceDir, 0o700); err != nil {
				return nil, err
			}
			nested := filepath.Join(req.WorkspaceDir, "locked_sub")
			if err := os.MkdirAll(nested, 0o700); err != nil {
				return nil, err
			}
			if err := os.Link(extFile, filepath.Join(nested, "linked.txt")); err != nil {
				return nil, err
			}
			if err := os.Chmod(nested, 0o500); err != nil {
				return nil, err
			}
			if err := os.Chmod(req.WorkspaceDir, 0o500); err != nil {
				return nil, err
			}
			return &fakeSessionHandle{}, nil
		},
	}
	mgrHL, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rtLink}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgrHL.CloseAll(context.Background(), "done")
	sessHL, err := mgrHL.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_r20_hl",
		AdapterID:     "fake_hl",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("CreateSession(hardlink): %v", err)
	}
	if err := mgrHL.DeleteSession(context.Background(), "auth_r20_hl", sessHL.SessionID); err != nil {
		t.Fatalf("DeleteSession(hardlink): %v", err)
	}
	if _, statErr := os.Stat(hardLinkWS); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("hard-link workspace %q still exists (stat err=%v)", hardLinkWS, statErr)
	}
	extInfo, err := os.Stat(extFile)
	if err != nil {
		t.Fatalf("external hard-linked file stat failed: %v", err)
	}
	if perm := extInfo.Mode().Perm(); perm != 0o444 {
		t.Fatalf("external hard-linked file mode mutated to %#o, want untouched 0444", perm)
	}
}

func TestEphemeralWorkspaceRefusesUnlinkingReplacement(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replaceFile bool
	}{
		{name: "replacement_directory", replaceFile: false},
		{name: "replacement_file", replaceFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var origWS string
			var movedWS string
			rt := &fakeRuntime{
				id:          "fake_swap",
				displayName: "FakeSwap",
				available:   true,
				onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
					origWS = req.WorkspaceDir
					movedWS = req.WorkspaceDir + ".moved"
					if err := os.Rename(origWS, movedWS); err != nil {
						return nil, err
					}
					if tc.replaceFile {
						if err := os.WriteFile(origWS, []byte("precious-replacement"), 0o600); err != nil {
							return nil, err
						}
					} else {
						if err := os.Mkdir(origWS, 0o700); err != nil {
							return nil, err
						}
					}
					return &fakeSessionHandle{}, nil
				},
			}
			t.Cleanup(func() {
				if origWS != "" {
					_ = os.RemoveAll(origWS)
				}
				if movedWS != "" {
					_ = os.Chmod(movedWS, 0o700)
					_ = os.RemoveAll(movedWS)
				}
			})

			mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.CloseAll(context.Background(), "done")

			var hookCalled bool
			mgr.mu.Lock()
			mgr.onWorkspaceCleanupError = func(error) { hookCalled = true }
			mgr.mu.Unlock()

			sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r24_swap",
				AdapterID:     "fake_swap",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}

			if err := mgr.DeleteSession(context.Background(), "auth_r24_swap", sess.SessionID); err != nil {
				t.Fatalf("DeleteSession: %v", err)
			}

			// The replacement at the original pathname MUST remain untouched!
			info, statErr := os.Lstat(origWS)
			if statErr != nil {
				t.Fatalf("expected replacement %q to remain untouched, Lstat err = %v", origWS, statErr)
			}
			if tc.replaceFile && !info.Mode().IsRegular() {
				t.Fatalf("expected replacement file at %q, got mode %v", origWS, info.Mode())
			}
			if !tc.replaceFile && !info.IsDir() {
				t.Fatalf("expected replacement dir at %q, got mode %v", origWS, info.Mode())
			}

			mgr.mu.Lock()
			cleanupErrs := mgr.workspaceCleanupErrors
			lastErr := mgr.lastWorkspaceCleanupErr
			mgr.mu.Unlock()
			if !hookCalled || cleanupErrs != 1 {
				t.Fatalf("expected workspace cleanup error recorded once (hookCalled=%v count=%d lastErr=%q)", hookCalled, cleanupErrs, lastErr)
			}
		})
	}
}

func TestEphemeralWorkspacePoolPinningAndENOENT(t *testing.T) {
	// Item 4a: Renaming a scratch directory away with NO replacement (ENOENT)
	// MUST record a workspace cleanup error instead of returning nil silently.
	t.Run("renamed_scratch_dir_without_replacement_records_error", func(t *testing.T) {
		var origWS string
		var movedWS string
		rt := &fakeRuntime{
			id:          "fake_enoent",
			displayName: "FakeENOENT",
			available:   true,
			onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
				origWS = req.WorkspaceDir
				movedWS = req.WorkspaceDir + ".moved"
				if err := os.Rename(origWS, movedWS); err != nil {
					return nil, err
				}
				return &fakeSessionHandle{}, nil
			},
		}
		t.Cleanup(func() {
			if movedWS != "" {
				_ = os.Chmod(movedWS, 0o700)
				_ = os.RemoveAll(movedWS)
			}
			if origWS != "" {
				_ = os.RemoveAll(filepath.Dir(origWS))
			}
		})

		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		var hookCalled bool
		mgr.mu.Lock()
		mgr.onWorkspaceCleanupError = func(error) { hookCalled = true }
		mgr.mu.Unlock()

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r25_enoent",
			AdapterID:     "fake_enoent",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if err := mgr.DeleteSession(context.Background(), "auth_r25_enoent", sess.SessionID); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}

		mgr.mu.Lock()
		cleanupErrs := mgr.workspaceCleanupErrors
		lastErr := mgr.lastWorkspaceCleanupErr
		mgr.mu.Unlock()
		if !hookCalled || cleanupErrs != 1 {
			t.Fatalf("expected ENOENT cleanup error recorded once (hookCalled=%v count=%d lastErr=%q)", hookCalled, cleanupErrs, lastErr)
		}
	})

	// Item 4b: Session scratch workspaces are created directly through the
	// already-pinned ephemeralPoolRoot even if the pool directory pathname is
	// renamed and replaced, AND CloseAll refuses to unlink the pool replacement.
	t.Run("pinned_pool_root_used_after_pool_rename_and_refuses_pool_replacement_unlink", func(t *testing.T) {
		var wsPaths []string
		rt := &fakeRuntime{
			id:          "fake_pool",
			displayName: "FakePool",
			available:   true,
			onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
				wsPaths = append(wsPaths, req.WorkspaceDir)
				return &fakeSessionHandle{}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 2,
		})
		if err != nil {
			t.Fatal(err)
		}

		s1, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r25_pool",
			AdapterID:     "fake_pool",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession(1): %v", err)
		}

		poolDir := filepath.Dir(wsPaths[0])
		movedPool := poolDir + ".moved"
		t.Cleanup(func() {
			_ = os.RemoveAll(poolDir)
			_ = os.RemoveAll(movedPool)
		})

		// Rename the pool directory and place a replacement directory at poolDir!
		if err := os.Rename(poolDir, movedPool); err != nil {
			t.Fatalf("Rename poolDir: %v", err)
		}
		if err := os.Mkdir(poolDir, 0o700); err != nil {
			t.Fatalf("Mkdir replacement poolDir: %v", err)
		}

		// Create Session 2: MUST create directly inside the pinned movedPool inode
		// (NEVER inside the replacement directory at poolDir)!
		s2, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r25_pool",
			AdapterID:     "fake_pool",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession(2): %v", err)
		}
		ws2Base := filepath.Base(wsPaths[1])
		if _, err := os.Lstat(filepath.Join(movedPool, ws2Base)); err != nil {
			t.Fatalf("expected Session 2 scratch dir inside pinned movedPool: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(poolDir, ws2Base)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Session 2 scratch dir must NOT be created inside replacement poolDir (err=%v)", err)
		}

		if err := mgr.DeleteSession(context.Background(), "auth_r25_pool", s1.SessionID); err != nil {
			t.Fatalf("DeleteSession(1): %v", err)
		}
		if err := mgr.DeleteSession(context.Background(), "auth_r25_pool", s2.SessionID); err != nil {
			t.Fatalf("DeleteSession(2): %v", err)
		}

		// CloseAll MUST detect pool identity mismatch, refuse to delete the
		// replacement directory at poolDir, and record a cleanup error!
		mgr.CloseAll(context.Background(), "done")

		if info, statErr := os.Lstat(poolDir); statErr != nil || !info.IsDir() {
			t.Fatalf("expected replacement poolDir %q to remain untouched (statErr=%v)", poolDir, statErr)
		}
		mgr.mu.Lock()
		cleanupErrs := mgr.workspaceCleanupErrors
		lastErr := mgr.lastWorkspaceCleanupErr
		mgr.mu.Unlock()
		if cleanupErrs < 1 || !strings.Contains(lastErr, "pool identity changed") {
			t.Fatalf("expected pool identity mismatch cleanup error, got count=%d lastErr=%q", cleanupErrs, lastErr)
		}
	})
}

func TestEphemeralWorkspacePoolAutoCleanupAfterTimedOutCloseAll(t *testing.T) {
	// Item 7a: When CloseAll hits its deadline while a session teardown is still
	// in flight, finishing that final teardown MUST automatically remove the
	// ephemeral workspace pool directory and close its FDs without requiring a
	// second CloseAll call.
	t.Run("in_flight_teardown_finishing_after_timed_out_CloseAll_cleans_pool", func(t *testing.T) {
		closeEntered := make(chan struct{})
		releaseClose := make(chan struct{})
		var wsPath string

		rt := &fakeRuntime{
			id:          "fake_r26_teardown",
			displayName: "FakeR26Teardown",
			available:   true,
			onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
				wsPath = req.WorkspaceDir
				return &fakeSessionHandle{
					onClose: func(_ context.Context) error {
						close(closeEntered)
						<-releaseClose
						return nil
					},
				}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 2,
		})
		if err != nil {
			t.Fatal(err)
		}

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r26_pool_td",
			AdapterID:     "fake_r26_teardown",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		poolDir := filepath.Dir(wsPath)
		t.Cleanup(func() { _ = os.RemoveAll(poolDir) })

		delDone := make(chan error, 1)
		go func() {
			delDone <- mgr.DeleteSession(context.Background(), "auth_r26_pool_td", sess.SessionID)
		}()
		select {
		case <-closeEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight DeleteSession handle.Close")
		}

		// CloseAll times out while DeleteSession teardown is still in flight.
		shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		mgr.CloseAll(shortCtx, "shutdown")

		// Pool directory MUST still exist while the in-flight teardown owns its workspace.
		if info, statErr := os.Lstat(poolDir); statErr != nil || !info.IsDir() {
			close(releaseClose)
			<-delDone
			t.Fatalf("expected poolDir %q to remain while teardown is in flight (statErr=%v)", poolDir, statErr)
		}

		// Release the final in-flight teardown -> pool directory & FDs MUST be
		// cleaned up automatically with ZERO second CloseAll call!
		close(releaseClose)
		select {
		case err := <-delDone:
			if err != nil {
				t.Fatalf("DeleteSession: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for DeleteSession completion")
		}

		if _, statErr := os.Lstat(poolDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected poolDir %q to be auto-removed after final teardown, got statErr=%v", poolDir, statErr)
		}
		mgr.mu.Lock()
		remainingPool := mgr.ephemeralPool
		cleanupErrs := mgr.workspaceCleanupErrors
		lastErr := mgr.lastWorkspaceCleanupErr
		mgr.mu.Unlock()
		if remainingPool != nil {
			t.Fatal("expected mgr.ephemeralPool == nil after automatic cleanup")
		}
		if cleanupErrs != 0 {
			t.Fatalf("unexpected workspace cleanup errors: count=%d lastErr=%q", cleanupErrs, lastErr)
		}
	})

	// Item 7b: When CloseAll hits its deadline while a CreateSession startup is
	// still in flight (after creating ephemeralPool + scratch dir), finishing
	// that startup MUST automatically remove the pool directory and FDs too!
	t.Run("in_flight_startup_finishing_after_timed_out_CloseAll_cleans_pool", func(t *testing.T) {
		startEntered := make(chan struct{})
		releaseStart := make(chan struct{})
		var wsPath string

		rt := &fakeRuntime{
			id:          "fake_r26_startup",
			displayName: "FakeR26Startup",
			available:   true,
			onStartCtx: func(_ context.Context, req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
				wsPath = req.WorkspaceDir
				close(startEntered)
				<-releaseStart
				return &fakeSessionHandle{}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 2,
		})
		if err != nil {
			t.Fatal(err)
		}

		createDone := make(chan error, 1)
		go func() {
			_, cErr := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r26_pool_st",
				AdapterID:     "fake_r26_startup",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			createDone <- cErr
		}()
		select {
		case <-startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight CreateSession")
		}
		poolDir := filepath.Dir(wsPath)
		t.Cleanup(func() { _ = os.RemoveAll(poolDir) })

		// CloseAll times out while CreateSession startup is still in flight.
		shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		mgr.CloseAll(shortCtx, "shutdown")

		if info, statErr := os.Lstat(poolDir); statErr != nil || !info.IsDir() {
			close(releaseStart)
			<-createDone
			t.Fatalf("expected poolDir %q to remain while startup is in flight (statErr=%v)", poolDir, statErr)
		}

		close(releaseStart)
		select {
		case cErr := <-createDone:
			if !errors.Is(cErr, ErrSessionClosed) {
				t.Fatalf("CreateSession err = %v, want ErrSessionClosed", cErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CreateSession completion")
		}

		if _, statErr := os.Lstat(poolDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected poolDir %q to be auto-removed after final startup exit, got statErr=%v", poolDir, statErr)
		}
		mgr.mu.Lock()
		remainingPool := mgr.ephemeralPool
		cleanupErrs := mgr.workspaceCleanupErrors
		lastErr := mgr.lastWorkspaceCleanupErr
		mgr.mu.Unlock()
		if remainingPool != nil {
			t.Fatal("expected mgr.ephemeralPool == nil after automatic cleanup")
		}
		if cleanupErrs != 0 {
			t.Fatalf("unexpected workspace cleanup errors: count=%d lastErr=%q", cleanupErrs, lastErr)
		}
	})
}

func TestEphemeralWorkspacePoolCloseAllWaitsForInFlightPoolCleanup(t *testing.T) {
	// Item 7: When the final in-flight teardown worker takes ownership of
	// ephemeralPool and runs cleanupEphemeralPool, CloseAll MUST wait until
	// poolCleanupInFlight clears (pool removal completes) before returning!
	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	poolCleanupEntered := make(chan struct{})
	releasePoolCleanup := make(chan struct{})
	var wsPath string

	rt := &fakeRuntime{
		id:          "fake_r27_pool_wait",
		displayName: "FakeR27PoolWait",
		available:   true,
		onStart: func(req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
			wsPath = req.WorkspaceDir
			return &fakeSessionHandle{
				onClose: func(_ context.Context) error {
					close(closeEntered)
					<-releaseClose
					return nil
				},
			}, nil
		},
	}

	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:           []Runtime{rt},
		MaxSessionsPerAuth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.beforeCleanupEphemeralPool = func() {
		close(poolCleanupEntered)
		<-releasePoolCleanup
	}

	sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_r27_pool_wait",
		AdapterID:     "fake_r27_pool_wait",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	poolDir := filepath.Dir(wsPath)
	t.Cleanup(func() { _ = os.RemoveAll(poolDir) })

	// 1. Start DeleteSession so handle.Close is in flight.
	delDone := make(chan error, 1)
	go func() {
		delDone <- mgr.DeleteSession(context.Background(), "auth_r27_pool_wait", sess.SessionID)
	}()
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DeleteSession handle.Close")
	}

	// 2. Start CloseAll(context.Background()) concurrently; it marks m.closed=true
	//    and waits for the in-flight teardown AND pool cleanup.
	closeAllDone := make(chan struct{})
	go func() {
		defer close(closeAllDone)
		mgr.CloseAll(context.Background(), "shutdown")
	}()
	// Wait until CloseAll has flipped m.closed=true so DeleteSession claims pool cleanup.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mgr.mu.Lock()
		isClosed := mgr.closed
		mgr.mu.Unlock()
		if isClosed {
			break
		}
		if time.Now().After(deadline) {
			close(releaseClose)
			close(releasePoolCleanup)
			t.Fatal("timed out waiting for CloseAll to mark manager closed")
		}
		time.Sleep(1 * time.Millisecond)
	}

	// 3. Release handle.Close -> DeleteSession finishes closing, claims the pool
	//    (setting poolCleanupInFlight=true), and pauses inside beforeCleanupEphemeralPool!
	close(releaseClose)
	select {
	case <-poolCleanupEntered:
	case <-time.After(2 * time.Second):
		close(releasePoolCleanup)
		t.Fatal("timed out waiting for DeleteSession worker to enter cleanupEphemeralPool")
	}

	// 4. CloseAll MUST NOT return while cleanupEphemeralPool is still in flight!
	select {
	case <-closeAllDone:
		close(releasePoolCleanup)
		t.Fatal("CloseAll returned prematurely while cleanupEphemeralPool was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	if info, statErr := os.Lstat(poolDir); statErr != nil || !info.IsDir() {
		close(releasePoolCleanup)
		t.Fatalf("expected poolDir %q still present before releasePoolCleanup (statErr=%v)", poolDir, statErr)
	}

	// 5. Release pool cleanup -> CloseAll returns promptly AND poolDir is already gone!
	close(releasePoolCleanup)
	select {
	case <-closeAllDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CloseAll after pool cleanup finished")
	}
	if err := <-delDone; err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, statErr := os.Lstat(poolDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected poolDir %q removed before CloseAll returned, got statErr=%v", poolDir, statErr)
	}
	mgr.mu.Lock()
	inFlight := mgr.poolCleanupInFlight
	cleanupErrs := mgr.workspaceCleanupErrors
	mgr.mu.Unlock()
	if inFlight || cleanupErrs != 0 {
		t.Fatalf("unexpected post-CloseAll pool state: inFlight=%v cleanupErrs=%d", inFlight, cleanupErrs)
	}
}

type immediateExitTestRuntime struct {
	id         string
	onRegClose func(sessionID string, fn func())
}

func (r *immediateExitTestRuntime) ID() string                { return r.id }
func (r *immediateExitTestRuntime) DisplayName() string       { return "Immediate Exit Stub" }
func (r *immediateExitTestRuntime) Available() (bool, string) { return true, "" }
func (r *immediateExitTestRuntime) StartSession(_ context.Context, req SessionStartRequest, _ SessionCallbacks) (SessionHandle, error) {
	return &immediateExitSessionHandle{sessionID: req.SessionID, onRegClose: r.onRegClose}, nil
}

type immediateExitSessionHandle struct {
	sessionID  string
	onRegClose func(sessionID string, fn func())
}

func (h *immediateExitSessionHandle) StartTurn(_ context.Context, _ TurnStartRequest) (string, error) {
	return "", ErrSessionClosed
}
func (h *immediateExitSessionHandle) CancelTurn(_ context.Context, _ string) error { return nil }
func (h *immediateExitSessionHandle) Close(_ context.Context) error                { return nil }
func (h *immediateExitSessionHandle) OnTransportClosed(fn func()) {
	if h.onRegClose != nil {
		h.onRegClose(h.sessionID, fn)
		return
	}
	if fn != nil {
		fn()
	}
}

func TestSessionReadyPrecedesImmediateTransportExit(t *testing.T) {
	// Item 5/6: EventSessionReady MUST already be published in sess.hub at the
	// exact instant OnTransportClosed is registered. Inside OnTransportClosed we
	// trigger fn() AND block synchronously until sess.hub is closed BEFORE
	// returning to CreateSession — deterministically failing if EventSessionReady
	// were ever emitted after OnTransportClosed registration!
	var mgr *SessionManager
	rt := &immediateExitTestRuntime{
		id: "imm_exit",
		onRegClose: func(sessionID string, fn func()) {
			if fn != nil {
				fn()
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				_, sub, closed, hub, subErr := mgr.SubscribeEvents("auth_r28_ready", sessionID, 0)
				if sub != nil && hub != nil {
					hub.Unsubscribe(sub)
				}
				if subErr == nil && closed {
					return
				}
				if time.Now().After(deadline) {
					t.Errorf("timed out inside OnTransportClosed waiting for session %q to close", sessionID)
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		},
	}

	var err error
	mgr, err = NewSessionManager(SessionManagerConfig{
		Runtimes:           []Runtime{rt},
		MaxSessionsPerAuth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_r28_ready",
		AdapterID:     "imm_exit",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	replay, sub, closed, hub, subErr := mgr.SubscribeEvents("auth_r28_ready", sess.SessionID, 0)
	if subErr != nil {
		t.Fatalf("SubscribeEvents: %v", subErr)
	}
	if sub != nil && hub != nil {
		hub.Unsubscribe(sub)
	}
	if !closed {
		t.Fatalf("expected session to already be closed after synchronous OnTransportClosed wait (replay=%+v)", replay)
	}
	if len(replay) != 2 || replay[0].Type != EventSessionReady || replay[1].Type != EventSessionClosed {
		t.Fatalf("replay = %+v, want [session.ready, session.closed]", replay)
	}
}

func TestRound30Hardening(t *testing.T) {
	// Item 1 & Item 4: correlateToolCallID is injective across short, oversized,
	// and prefix-spoofing raw IDs, and sanitizeToolLifecyclePayload scrubs EVERY
	// textual field strictly BEFORE truncating so secrets spanning byte caps can
	// never leak as unredactable fragments.
	t.Run("injective_tool_correlation_ids_and_scrub_before_truncate", func(t *testing.T) {
		emptyRed := secretRedactor{}
		if got := correlateToolCallID(emptyRed, ""); got != "" {
			t.Fatalf("correlateToolCallID(\"\") = %q, want empty", got)
		}
		if got := correlateToolCallID(emptyRed, "tc_short_123"); got != "tc_short_123" {
			t.Fatalf("correlateToolCallID(short) = %q, want verbatim", got)
		}

		bigID := "oversized_" + strings.Repeat("Z", 200)
		hashedBig := correlateToolCallID(emptyRed, bigID)
		if !strings.HasPrefix(hashedBig, toolCallIDHashPrefix) || len(hashedBig) != len(toolCallIDHashPrefix)+64 {
			t.Fatalf("correlateToolCallID(big) = %q (len=%d), want %s<64hex>", hashedBig, len(hashedBig), toolCallIDHashPrefix)
		}
		if len(hashedBig) > maxToolLifecycleIDBytes {
			t.Fatalf("hashedBig len=%d exceeds maxToolLifecycleIDBytes=%d", len(hashedBig), maxToolLifecycleIDBytes)
		}

		// A short raw ID literally equal to hashedBig (76 bytes <= 128) MUST be
		// re-hashed under the reserved prefix namespace and MUST NOT collide!
		spoofed := correlateToolCallID(emptyRed, hashedBig)
		if !strings.HasPrefix(spoofed, toolCallIDHashPrefix) || len(spoofed) != len(toolCallIDHashPrefix)+64 {
			t.Fatalf("correlateToolCallID(spoofed) = %q (len=%d), want hashed form", spoofed, len(spoofed))
		}
		if spoofed == hashedBig {
			t.Fatalf("short spoofed raw ID collided with oversized ID in SSE correlation namespace: %q", spoofed)
		}

		// Arbitrary short IDs starting with the reserved prefix are also hashed
		// and stay disjoint from each other and from unprefixed short IDs.
		prefA := correlateToolCallID(emptyRed, toolCallIDHashPrefix+"alpha")
		prefB := correlateToolCallID(emptyRed, toolCallIDHashPrefix+"beta")
		if prefA == prefB || prefA == toolCallIDHashPrefix+"alpha" || !strings.HasPrefix(prefA, toolCallIDHashPrefix) {
			t.Fatalf("reserved-prefix IDs did not map injectively: prefA=%q prefB=%q", prefA, prefB)
		}

		// Verify scrub-before-truncate across every textual tool lifecycle field.
		const secret = "chmp_BOUNDARY_CRED_987654"
		red := newSecretRedactor(secret)
		atBoundary := func(limit int) string {
			return strings.Repeat("x", limit-10) + secret + "_tail"
		}
		sanitized := sanitizeToolLifecyclePayload(
			red,
			bigID,
			atBoundary(maxToolLifecycleNameBytes),
			atBoundary(maxToolLifecycleTitleBytes),
			atBoundary(maxToolLifecycleKindBytes),
			atBoundary(maxToolLifecycleStatusBytes),
			atBoundary(maxToolLifecycleSummaryBytes),
		)
		fields := map[string]string{
			"name":    sanitized.Name,
			"title":   sanitized.Title,
			"kind":    sanitized.Kind,
			"status":  sanitized.Status,
			"summary": sanitized.Summary,
		}
		for fieldName, val := range fields {
			if strings.Contains(val, "chmp_BOUNDARY") || strings.Contains(val, "CRED_987654") {
				t.Fatalf("field %s leaked secret or truncated fragment across byte cap: %q", fieldName, val)
			}
			if !strings.Contains(val, "[REDACTED]") {
				t.Fatalf("field %s missing [REDACTED] marker after scrub-before-truncate: %q", fieldName, val)
			}
		}
	})

	// Item 2: SessionManager.emitFromRuntime MUST keep independent reasoning
	// StreamSources isolated (no cross-source false secret match), redact real
	// split secrets within the same source, flush all separate tails in
	// deterministic order ahead of turn.completed / turn.failed, and never
	// serialize StreamSource onto the external SSE wire JSON.
	t.Run("sessions_independent_reasoning_streams_and_sorted_flush", func(t *testing.T) {
		const secret = "chmp_ABCDEFGH_123456"
		var callbacksMu sync.Mutex
		var cbs SessionCallbacks

		rt := &fakeRuntime{
			id:        "fake_r30_streams",
			available: true,
			onStart: func(req SessionStartRequest, callbacks SessionCallbacks) (*fakeSessionHandle, error) {
				callbacksMu.Lock()
				cbs = callbacks
				callbacksMu.Unlock()
				return &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        callbacks,
					onStartTurn: func(_ context.Context, req TurnStartRequest, _ SessionCallbacks) (string, error) {
						return req.TurnID, nil
					},
				}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 2,
			MCPConfig:          pinnedTestMCPConfig(t, "https://mcp.example.internal", secret),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r30_streams",
			AdapterID:     "fake_r30_streams",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}

		// Turn 1: cross-source non-secret text split across reasoning_summary +
		// reasoning_text MUST NOT merge into a false match; separate tails +
		// message tail MUST flush in deterministic order before turn.completed.
		turn1, err := mgr.StartTurn(context.Background(), "auth_r30_streams", sess.SessionID, TurnStartRequest{Prompt: "t1"})
		if err != nil {
			t.Fatalf("StartTurn 1: %v", err)
		}
		callbacksMu.Lock()
		cb := cbs
		callbacksMu.Unlock()

		emitDelta := func(turnID string, typ EventType, source, delta string) {
			cb.Emit(BridgeEvent{
				TurnID:       turnID,
				Type:         typ,
				StreamSource: source,
				Payload: mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: delta}),
			})
		}

		// Cross-source: "chmp_ABCD" on reasoning_summary, then "EFGH_123456" on reasoning_text.
		// If merged, "chmp_ABCD"+"EFGH_123456" would falsely match secret!
		emitDelta(turn1, EventReasoningDelta, "reasoning_summary", "sum:chmp_ABCD")
		emitDelta(turn1, EventReasoningDelta, "reasoning_text", "EFGH_123456:txt ")
		// Also withhold a separate non-secret prefix tail on reasoning_text and message.
		emitDelta(turn1, EventReasoningDelta, "reasoning_text", "tail_txt:chmp_A")
		emitDelta(turn1, EventMessageDelta, "message", "msg:chmp_AB")
		cb.Emit(BridgeEvent{
			TurnID: turn1,
			Type:   EventTurnCompleted,
			Payload: mustMarshalPayload(struct {
				TurnID string `json:"turnId"`
			}{TurnID: turn1}),
		})

		replay1, sub1, _, hub1, err := mgr.SubscribeEvents("auth_r30_streams", sess.SessionID, 0)
		if err != nil {
			t.Fatalf("SubscribeEvents 1: %v", err)
		}
		if sub1 != nil && hub1 != nil {
			hub1.Unsubscribe(sub1)
		}

		var turn1Reasoning []string
		var turn1Order []string
		var lastSeq uint64
		for _, ev := range replay1 {
			lastSeq = ev.Seq
			// Verify StreamSource is wire-ignored (never present in marshaled JSON).
			wireBytes, mErr := json.Marshal(ev)
			if mErr != nil {
				t.Fatalf("marshal event: %v", mErr)
			}
			if strings.Contains(string(wireBytes), "StreamSource") || strings.Contains(string(wireBytes), "streamSource") {
				t.Fatalf("external SSE JSON leaked internal StreamSource field: %s", string(wireBytes))
			}
			if ev.TurnID != turn1 {
				continue
			}
			switch ev.Type {
			case EventReasoningDelta:
				var p struct {
					Delta string `json:"delta"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				turn1Reasoning = append(turn1Reasoning, p.Delta)
				turn1Order = append(turn1Order, "reason:"+p.Delta)
			case EventMessageDelta:
				var p struct {
					Delta string `json:"delta"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				turn1Order = append(turn1Order, "msg:"+p.Delta)
			case EventTurnCompleted:
				turn1Order = append(turn1Order, "turn.completed")
			}
		}
		joinedReasoning := strings.Join(turn1Reasoning, "|")
		if strings.Contains(joinedReasoning, "[REDACTED]") {
			t.Fatalf("cross-source reasoning streams were falsely merged into a secret match: %q", joinedReasoning)
		}
		if !strings.Contains(joinedReasoning, "chmp_ABCD") || !strings.Contains(joinedReasoning, "EFGH_123456") || !strings.Contains(joinedReasoning, "chmp_A") {
			t.Fatalf("expected all cross-source reasoning text and flushed tails intact, got %q", joinedReasoning)
		}
		// Deterministic flush order right before turn.completed:
		// reasoning_summary tail ("chmp_ABCD"), reasoning_text tail ("chmp_A"), message tail ("chmp_AB"), turn.completed.
		wantTailOrder := []string{"reason:chmp_ABCD", "reason:chmp_A", "msg:chmp_AB", "turn.completed"}
		if len(turn1Order) < len(wantTailOrder) {
			t.Fatalf("turn1Order too short: %v", turn1Order)
		}
		gotTail := turn1Order[len(turn1Order)-len(wantTailOrder):]
		for i := range wantTailOrder {
			if gotTail[i] != wantTailOrder[i] {
				t.Fatalf("turn1 tail order = %v, want suffix %v (full=%v)", gotTail, wantTailOrder, turn1Order)
			}
		}

		// Turn 2: real secret split across consecutive deltas of the SAME source
		// (with an interleaved different source in between) MUST still be redacted,
		// and tails flush cleanly ahead of EventTurnFailed!
		turn2, err := mgr.StartTurn(context.Background(), "auth_r30_streams", sess.SessionID, TurnStartRequest{Prompt: "t2"})
		if err != nil {
			t.Fatalf("StartTurn 2: %v", err)
		}
		emitDelta(turn2, EventReasoningDelta, "reasoning_thought", "part1 chmp_ABCD")
		emitDelta(turn2, EventReasoningDelta, "reasoning_plan", "Plan: keep chmp_AB")
		emitDelta(turn2, EventReasoningDelta, "reasoning_thought", "EFGH_123456 part2")
		cb.Emit(BridgeEvent{
			TurnID: turn2,
			Type:   EventTurnFailed,
			Payload: mustMarshalPayload(struct {
				TurnID  string `json:"turnId"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}{TurnID: turn2, Code: "turn_failed", Message: "boom"}),
		})

		replay2, sub2, _, hub2, err := mgr.SubscribeEvents("auth_r30_streams", sess.SessionID, lastSeq)
		if err != nil {
			t.Fatalf("SubscribeEvents 2: %v", err)
		}
		if sub2 != nil && hub2 != nil {
			hub2.Unsubscribe(sub2)
		}

		var turn2Order []string
		var turn2All strings.Builder
		for _, ev := range replay2 {
			if ev.TurnID != turn2 {
				continue
			}
			switch ev.Type {
			case EventReasoningDelta:
				var p struct {
					Delta string `json:"delta"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				turn2All.WriteString(p.Delta)
				turn2Order = append(turn2Order, "reason:"+p.Delta)
			case EventTurnFailed:
				turn2Order = append(turn2Order, "turn.failed")
			}
		}
		if strings.Contains(turn2All.String(), "chmp_ABCD") || strings.Contains(turn2All.String(), "EFGH_123456") {
			t.Fatalf("same-source split secret leaked across interleaved reasoning_plan: %q", turn2All.String())
		}
		if !strings.Contains(turn2All.String(), "[REDACTED]") || !strings.Contains(turn2All.String(), "chmp_AB") {
			t.Fatalf("expected same-source redaction and independent reasoning_plan tail flush, got %q", turn2All.String())
		}
		if len(turn2Order) < 2 || turn2Order[len(turn2Order)-2] != "reason:chmp_AB" || turn2Order[len(turn2Order)-1] != "turn.failed" {
			t.Fatalf("expected reasoning_plan tail flushed immediately before turn.failed, got %v", turn2Order)
		}
	})

	// Item 5: SessionManager.requestApproval MUST reject any approval whose final
	// scrubbed payload exceeds EventHub.MaxEventBytes() strictly BEFORE inserting
	// into s.approvals or emitting approval.requested (never emitting {"truncated":true}).
	t.Run("sessions_rejects_oversized_approval_before_registration", func(t *testing.T) {
		var callbacksMu sync.Mutex
		var cbs SessionCallbacks

		rt := &fakeRuntime{
			id:        "fake_r30_big_appr",
			available: true,
			onStart: func(req SessionStartRequest, callbacks SessionCallbacks) (*fakeSessionHandle, error) {
				callbacksMu.Lock()
				cbs = callbacks
				callbacksMu.Unlock()
				return &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        callbacks,
					onStartTurn: func(_ context.Context, req TurnStartRequest, _ SessionCallbacks) (string, error) {
						return req.TurnID, nil
					},
				}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r30_big_appr",
			AdapterID:     "fake_r30_big_appr",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		turnID, err := mgr.StartTurn(context.Background(), "auth_r30_big_appr", sessInfo.SessionID, TurnStartRequest{Prompt: "big appr"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		callbacksMu.Lock()
		cb := cbs
		callbacksMu.Unlock()

		oversizedCases := []struct {
			name string
			req  ApprovalRequest
		}{
			{
				name: "oversized_detail",
				req: ApprovalRequest{
					TurnID: turnID,
					Kind:   ApprovalKindCommand,
					Title:  "Run command",
					Detail: strings.Repeat("D", defaultEventRingBytes+1024),
				},
			},
			{
				name: "oversized_option_label",
				req: ApprovalRequest{
					TurnID: turnID,
					Kind:   ApprovalKindPermission,
					Title:  "Allow tool",
					Options: []ApprovalOption{
						{OptionID: "raw_1", Name: strings.Repeat("O", defaultEventRingBytes+1024), Kind: "allow_once"},
					},
				},
			},
		}

		for _, tc := range oversizedCases {
			dec, reqErr := cb.RequestApproval(context.Background(), tc.req)
			if !errors.Is(reqErr, ErrApprovalCanceled) || dec.Decision != ApprovalCancel {
				t.Fatalf("%s: RequestApproval = (%+v, %v), want (cancel, ErrApprovalCanceled)", tc.name, dec, reqErr)
			}
		}

		// Verify ZERO approvals were registered in s.approvals.
		mgr.mu.Lock()
		ms := mgr.sessions[sessInfo.SessionID]
		mgr.mu.Unlock()
		ms.mu.Lock()
		pendingCount := len(ms.approvals)
		ms.mu.Unlock()
		if pendingCount != 0 {
			t.Fatalf("expected 0 pending approvals registered after oversized rejections, got %d", pendingCount)
		}

		// Verify ZERO approval.requested events and ZERO {"truncated":true} payloads in EventHub.
		replay, sub, _, hub, err := mgr.SubscribeEvents("auth_r30_big_appr", sessInfo.SessionID, 0)
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		if sub != nil && hub != nil {
			hub.Unsubscribe(sub)
		}
		for _, ev := range replay {
			if ev.Type == EventApprovalRequested || strings.Contains(string(ev.Payload), `"truncated":true`) {
				t.Fatalf("oversized approval emitted forbidden event: type=%s payload=%s", ev.Type, string(ev.Payload))
			}
		}
	})
}

func TestRound31Hardening(t *testing.T) {
	// Item 1: Short raw toolCallIds containing a configured secret MUST be
	// hashed into the reserved tool_sha256: namespace BEFORE leaving the adapter,
	// so they never leak secret text and NEVER collide with a literal
	// "[REDACTED]" toolCallId after downstream redaction.
	t.Run("secret_bearing_short_tool_call_id_hashed_disjoint_from_redacted_literal", func(t *testing.T) {
		const secret = "chmp_TOPSECRET_42"
		red := newSecretRedactor(secret)

		secretID := "call-" + secret
		literalRedactedID := "call-[REDACTED]"

		corrSecret := correlateToolCallID(red, secretID)
		corrLiteral := correlateToolCallID(red, literalRedactedID)

		if !strings.HasPrefix(corrSecret, toolCallIDHashPrefix) || len(corrSecret) != len(toolCallIDHashPrefix)+64 {
			t.Fatalf("correlateToolCallID(secretID) = %q (len=%d), want %s<64hex>", corrSecret, len(corrSecret), toolCallIDHashPrefix)
		}
		if strings.Contains(corrSecret, secret) || strings.Contains(corrSecret, "TOPSECRET") {
			t.Fatalf("correlateToolCallID(secretID) leaked secret: %q", corrSecret)
		}
		if corrLiteral != literalRedactedID {
			t.Fatalf("correlateToolCallID(literalRedactedID) = %q, want verbatim %q", corrLiteral, literalRedactedID)
		}
		if corrSecret == corrLiteral {
			t.Fatalf("secret-bearing toolCallId collided with literal [REDACTED] ID: %q", corrSecret)
		}
		// Downstream redaction in sessions.go MUST leave both correlation IDs unchanged.
		if red.scrubString(corrSecret) != corrSecret || red.scrubString(corrLiteral) != corrLiteral {
			t.Fatalf("downstream scrub altered correlated IDs: secret=%q literal=%q", corrSecret, corrLiteral)
		}

		// Even if a configured secret literally equals "[REDACTED]", containsMatch
		// MUST still detect it and hash any toolCallId containing "[REDACTED]".
		redLiteralSecret := newSecretRedactor("[REDACTED]")
		corrWhenSecretIsRedacted := correlateToolCallID(redLiteralSecret, "call-[REDACTED]")
		if !strings.HasPrefix(corrWhenSecretIsRedacted, toolCallIDHashPrefix) || len(corrWhenSecretIsRedacted) != len(toolCallIDHashPrefix)+64 {
			t.Fatalf("secret equal to [REDACTED] was not hashed: got %q", corrWhenSecretIsRedacted)
		}
		if corrWhenSecretIsRedacted == "call-[REDACTED]" {
			t.Fatalf("secret equal to [REDACTED] leaked verbatim in toolCallId")
		}
	})
}

func TestServerClosePublishesSessionClosedBeforeAuthRevoke(t *testing.T) {
	// Round-35 Item 5: Both ListenAndServe ctx cancellation AND direct
	// Server.Close(ctx) MUST close active sessions and allow live SSE streams
	// to receive session.closed BEFORE revoking auth contexts.
	const origin = "http://localhost:3000"

	t.Run("listen_and_serve_ctx_cancel_delivers_session_closed", func(t *testing.T) {
		rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
		srv, err := NewServer(Config{
			AllowedOrigins: []string{origin},
			Runtimes:       []Runtime{rt},
			PairingCode:    "CHB-SHUTDOWN-LISTEN-1",
		})
		if err != nil {
			t.Fatal(err)
		}

		srvCtx, cancelSrv := context.WithCancel(context.Background())
		defer cancelSrv()
		readyCh := make(chan string, 1)
		serveErrCh := make(chan error, 1)
		go func() {
			serveErrCh <- srv.ListenAndServe(srvCtx, "127.0.0.1:0", "", "", func(addr string) {
				readyCh <- addr
			})
		}()

		var boundAddr string
		select {
		case boundAddr = <-readyCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListenAndServe ready")
		}
		baseURL := "http://" + boundAddr
		client := &http.Client{Timeout: 5 * time.Second}

		// Pair and create an active session.
		pairResp := doBridgeRequest(t, client, http.MethodPost, baseURL+"/v1/pair", origin, "", map[string]any{
			"pairingCode": "CHB-SHUTDOWN-LISTEN-1",
		})
		if pairResp.StatusCode != http.StatusOK {
			t.Fatalf("pair status = %d", pairResp.StatusCode)
		}
		var pairBody struct {
			SessionToken string `json:"sessionToken"`
		}
		if err := json.NewDecoder(pairResp.Body).Decode(&pairBody); err != nil {
			t.Fatalf("decode pair: %v", err)
		}
		pairResp.Body.Close()

		sessResp := doBridgeRequest(t, client, http.MethodPost, baseURL+"/v1/sessions", origin, pairBody.SessionToken, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		if sessResp.StatusCode != http.StatusCreated {
			t.Fatalf("create session status = %d", sessResp.StatusCode)
		}
		var sessBody struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.NewDecoder(sessResp.Body).Decode(&sessBody); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		sessResp.Body.Close()

		// Open a live SSE stream and read the initial session.ready event.
		sseClient := &http.Client{}
		sseReq, err := http.NewRequest(http.MethodGet, baseURL+"/v1/sessions/"+sessBody.SessionID+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		sseReq.Header.Set("Origin", origin)
		sseReq.Header.Set("Authorization", "Bearer "+pairBody.SessionToken)
		sseResp, err := sseClient.Do(sseReq)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer sseResp.Body.Close()
		if sseResp.StatusCode != http.StatusOK {
			t.Fatalf("SSE status = %d", sseResp.StatusCode)
		}

		// Read initial session.ready before triggering shutdown so we know the
		// SSE stream is actively subscribed.
		br := bufio.NewReader(sseResp.Body)
		readOneFrame := func() (sseFrame, error) {
			var cur sseFrame
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return cur, err
				}
				line = strings.TrimRight(line, "\r\n")
				if line == "" {
					if cur.Event != "" || cur.Data != "" {
						return cur, nil
					}
					continue
				}
				switch {
				case strings.HasPrefix(line, "id:"):
					cur.ID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
				case strings.HasPrefix(line, "event:"):
					cur.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				case strings.HasPrefix(line, "data:"):
					cur.Data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				}
			}
		}

		readyFrame, err := readOneFrame()
		if err != nil || readyFrame.Event != string(EventSessionReady) {
			t.Fatalf("first SSE frame = (%+v, %v), want %s", readyFrame, err, EventSessionReady)
		}

		// Trigger graceful ListenAndServe shutdown.
		cancelSrv()

		closedFrame, err := readOneFrame()
		if err != nil {
			t.Fatalf("SSE stream ended before delivering session.closed: %v", err)
		}
		if closedFrame.Event != string(EventSessionClosed) || !strings.Contains(closedFrame.Data, `"server_shutdown"`) {
			t.Fatalf("shutdown SSE frame = %+v, want event=%s reason=server_shutdown", closedFrame, EventSessionClosed)
		}

		select {
		case serveErr := <-serveErrCh:
			if serveErr != nil {
				t.Fatalf("ListenAndServe returned error: %v", serveErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListenAndServe to return")
		}
	})

	t.Run("direct_server_close_delivers_session_closed_before_auth_revoke", func(t *testing.T) {
		rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
		srv, err := NewServer(Config{
			AllowedOrigins: []string{origin},
			Runtimes:       []Runtime{rt},
			PairingCode:    "CHB-SHUTDOWN-DIRECT-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		token := pairTestBridge(t, ts, origin, "CHB-SHUTDOWN-DIRECT-1")
		sessResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		if sessResp.StatusCode != http.StatusCreated {
			t.Fatalf("create session status = %d", sessResp.StatusCode)
		}
		var sessBody struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.NewDecoder(sessResp.Body).Decode(&sessBody); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		sessResp.Body.Close()

		sseReq, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/sessions/"+sessBody.SessionID+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		sseReq.Header.Set("Origin", origin)
		sseReq.Header.Set("Authorization", "Bearer "+token)
		sseResp, err := ts.Client().Do(sseReq)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer sseResp.Body.Close()

		// Read initial session.ready frame first.
		frames, _ := readSSEFrames(t, sseResp.Body, 1)
		if len(frames) != 1 || frames[0].Event != string(EventSessionReady) {
			t.Fatalf("expected session.ready first, got %+v", frames)
		}

		// Close server directly while SSE stream is live.
		closeDone := make(chan error, 1)
		go func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			closeDone <- srv.Close(closeCtx)
		}()

		rest := readSSEFramesUntilEvent(t, sseResp.Body, string(EventSessionClosed))
		foundClosed := false
		for _, f := range rest {
			if f.Event == string(EventSessionClosed) && strings.Contains(f.Data, `"server_shutdown"`) {
				foundClosed = true
			}
		}
		if !foundClosed {
			t.Fatalf("SSE stream did not receive session.closed(server_shutdown) on direct srv.Close: %+v", rest)
		}

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("srv.Close: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for srv.Close")
		}

		// Subsequent /v1/pair and /v1/sessions MUST be rejected cleanly after Close.
		pairAfter := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]any{
			"pairingCode": "CHB-SHUTDOWN-DIRECT-1",
		})
		pairAfter.Body.Close()
		if pairAfter.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("/v1/pair after Close status = %d, want 503", pairAfter.StatusCode)
		}
		sessAfter := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		sessAfter.Body.Close()
		if sessAfter.StatusCode != http.StatusUnauthorized && sessAfter.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("/v1/sessions after Close status = %d, want 401 or 503", sessAfter.StatusCode)
		}
	})

	// Round-36 Item 2: When Server.Close(ctx) is called with a short ctx while
	// a slow SSE ResponseWriter is mid-flush delivering session.closed (still
	// within sseWriteDeadline), Server.Close MUST NOT cancel the live SSE
	// stream's authCtx early — the slow writer still completes session.closed
	// cleanly while new requests are rejected immediately, and the bounded
	// finalizer closes auth as soon as sseActive reaches 0.
	t.Run("slow_sse_stream_finishes_session_closed_when_close_ctx_expires_early", func(t *testing.T) {
		rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
		srv, err := NewServer(Config{
			AllowedOrigins: []string{origin},
			Runtimes:       []Runtime{rt},
			PairingCode:    "CHB-SHUTDOWN-SLOW-SSE",
		})
		if err != nil {
			t.Fatal(err)
		}
		token, _, authSessionID, err := srv.auth.Pair("CHB-SHUTDOWN-SLOW-SSE")
		if err != nil {
			t.Fatalf("Pair: %v", err)
		}
		authCtx := srv.auth.sessionContext(authSessionID)
		sessInfo, err := srv.sessions.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: authSessionID,
			AuthCtx:       authCtx,
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}

		readyFlushed := make(chan struct{})
		closedWriteEntered := make(chan struct{})
		releaseClosedWrite := make(chan struct{})
		sw := &slowSSEResponseWriter{
			header:             make(http.Header),
			readyFlushed:       readyFlushed,
			closedWriteEntered: closedWriteEntered,
			releaseClosedWrite: releaseClosedWrite,
		}

		sseReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/sessions/"+sessInfo.SessionID+"/events", nil)
		sseReq.Host = "127.0.0.1:4318"
		sseReq.Header.Set("Origin", origin)
		sseReq.Header.Set("Authorization", "Bearer "+token)

		sseDone := make(chan struct{})
		go func() {
			defer close(sseDone)
			srv.Handler().ServeHTTP(sw, sseReq)
		}()

		select {
		case <-readyFlushed:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session.ready flush")
		}

		// Call Server.Close with a short 80ms ctx while slowSSEResponseWriter
		// holds the session.closed write open.
		shortCtx, cancelShort := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancelShort()
		closeErr := srv.Close(shortCtx)
		if closeErr != nil {
			close(releaseClosedWrite)
			t.Fatalf("srv.Close(shortCtx): %v", closeErr)
		}

		// Confirm the slow SSE handler actually entered writing session.closed
		// AND its authCtx was NOT canceled when shortCtx expired!
		select {
		case <-closedWriteEntered:
		case <-time.After(2 * time.Second):
			close(releaseClosedWrite)
			t.Fatal("timed out waiting for SSE handler to begin writing session.closed")
		}
		if authCtx.Err() != nil {
			close(releaseClosedWrite)
			t.Fatalf("authCtx was canceled prematurely while SSE stream was still flushing session.closed: %v", authCtx.Err())
		}

		// New requests MUST already be rejected immediately!
		capRec := httptest.NewRecorder()
		capReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/capabilities", nil)
		capReq.Host = "127.0.0.1:4318"
		capReq.Header.Set("Origin", origin)
		capReq.Header.Set("Authorization", "Bearer "+token)
		srv.Handler().ServeHTTP(capRec, capReq)
		if capRec.Code != http.StatusServiceUnavailable {
			close(releaseClosedWrite)
			t.Fatalf("/v1/capabilities during shutdown status = %d, want 503", capRec.Code)
		}
		if srv.auth.IsValid(authSessionID) {
			close(releaseClosedWrite)
			t.Fatal("expected auth.IsValid to be false immediately after shutdown started")
		}

		// Now let the slow write complete after 200ms (past shortCtx, within sseWriteDeadline).
		time.Sleep(150 * time.Millisecond)
		close(releaseClosedWrite)

		select {
		case <-sseDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for slow SSE handler to finish")
		}

		body := sw.String()
		if !strings.Contains(body, "event: session.closed") || !strings.Contains(body, `"server_shutdown"`) {
			t.Fatalf("slow SSE response missing session.closed(server_shutdown): %q", body)
		}

		// Bounded finalizer MUST now close authCtx promptly once sseActive == 0.
		select {
		case <-authCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("authCtx was not closed after slow SSE stream finished draining")
		}
	})

	// Round-37 Item 1: Even when a live SSE stream flushes multiple buffered
	// events across a slow writer whose aggregate duration exceeds
	// sseWriteDeadline (while each individual write stays within
	// sseWriteDeadline), authCtx MUST NOT be canceled until sseActive == 0 and
	// the client MUST receive every event through session.closed.
	t.Run("multi_event_slow_sse_exceeding_write_deadline_drains_before_auth_close", func(t *testing.T) {
		rt := &fakeRuntime{
			id:          "fake",
			displayName: "Fake",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				return &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        cb,
					onStartTurn: func(_ context.Context, treq TurnStartRequest, tcb SessionCallbacks) (string, error) {
						tcb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: treq.TurnID, Payload: json.RawMessage(`{"turnId":"` + treq.TurnID + `"}`)})
						for i := 1; i <= 3; i++ {
							tcb.Emit(BridgeEvent{
								Type:    EventMessageDelta,
								TurnID:  treq.TurnID,
								Payload: json.RawMessage(fmt.Sprintf(`{"delta":"chunk-%d"}`, i)),
							})
						}
						return treq.TurnID, nil
					},
				}, nil
			},
		}
		srv, err := NewServer(Config{
			AllowedOrigins: []string{origin},
			Runtimes:       []Runtime{rt},
			PairingCode:    "CHB-SHUTDOWN-MULTI-SLOW",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Use a short per-write deadline in the test so multiple 90ms writes
		// exceed sseWriteDeadline in aggregate while staying fast for CI.
		srv.sseWriteDeadline = 150 * time.Millisecond

		token, _, authSessionID, err := srv.auth.Pair("CHB-SHUTDOWN-MULTI-SLOW")
		if err != nil {
			t.Fatalf("Pair: %v", err)
		}
		authCtx := srv.auth.sessionContext(authSessionID)
		sessInfo, err := srv.sessions.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: authSessionID,
			AuthCtx:       authCtx,
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}

		readyFlushed := make(chan struct{})
		sw := &delayedMultiEventSSEResponseWriter{
			header:       make(http.Header),
			readyFlushed: readyFlushed,
			delayPerEv:   90 * time.Millisecond,
			checkAuthCtx: authCtx,
		}

		sseReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/sessions/"+sessInfo.SessionID+"/events", nil)
		sseReq.Host = "127.0.0.1:4318"
		sseReq.Header.Set("Origin", origin)
		sseReq.Header.Set("Authorization", "Bearer "+token)

		sseDone := make(chan struct{})
		go func() {
			defer close(sseDone)
			srv.Handler().ServeHTTP(sw, sseReq)
		}()

		select {
		case <-readyFlushed:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session.ready flush")
		}

		// Start a turn emitting 3 buffered message.delta events right before
		// calling Close(shortCtx) so total drain time (4 writes * 90ms = 360ms)
		// exceeds sseWriteDeadline (150ms) while each write stays under 150ms.
		if _, err := srv.sessions.StartTurn(context.Background(), authSessionID, sessInfo.SessionID, TurnStartRequest{
			Prompt: "stream multi",
		}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancelShort()
		if err := srv.Close(shortCtx); err != nil {
			t.Fatalf("srv.Close(shortCtx): %v", err)
		}

		select {
		case <-sseDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for multi-event slow SSE handler to drain")
		}

		if sw.sawPrematureAuthCancel() {
			t.Fatal("authCtx was canceled while sseActive > 0 during multi-event SSE drain")
		}
		body := sw.String()
		for _, want := range []string{`chunk-1`, `chunk-2`, `chunk-3`, `event: session.closed`, `"server_shutdown"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("SSE output missing %q: %q", want, body)
			}
		}

		// Once sseActive == 0, finalizer MUST close authCtx promptly.
		select {
		case <-authCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("authCtx was not closed after multi-event slow SSE stream finished draining")
		}
	})

	// Round-38 Items 1 & 2: Production ListenAndServe with a multi-event slow
	// SSE stream whose aggregate drain exceeds BOTH sseWriteDeadline AND a
	// tight httpShutdownTimeout (while every individual write stays under
	// sseWriteDeadline) MUST stay alive until the client receives every event
	// through session.closed, reject new SSE/auth requests once sseClosed is
	// set, and then return nil cleanly!
	t.Run("listen_and_serve_stays_alive_until_slow_multi_event_sse_drains_and_returns_nil", func(t *testing.T) {
		rt := &fakeRuntime{
			id:          "fake",
			displayName: "Fake",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				return &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        cb,
					onStartTurn: func(_ context.Context, treq TurnStartRequest, tcb SessionCallbacks) (string, error) {
						tcb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: treq.TurnID, Payload: json.RawMessage(`{"turnId":"` + treq.TurnID + `"}`)})
						for i := 1; i <= 3; i++ {
							tcb.Emit(BridgeEvent{
								Type:    EventMessageDelta,
								TurnID:  treq.TurnID,
								Payload: json.RawMessage(fmt.Sprintf(`{"delta":"listen-chunk-%d"}`, i)),
							})
						}
						return treq.TurnID, nil
					},
				}, nil
			},
		}
		srv, err := NewServer(Config{
			AllowedOrigins: []string{origin},
			Runtimes:       []Runtime{rt},
			PairingCode:    "CHB-LISTEN-SLOW-MULTI",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Round-39 Item 7: Wrap the ResponseWriter (implementing Unwrap so
		// http.NewResponseController still arms the real TCP write deadline!)
		// to gate the first message.delta inside Write AFTER SetWriteDeadline
		// has armed, then verify a concurrent GET /events returns 503 while the
		// first slow stream is still actively draining!
		srv.sseWriteDeadline = 250 * time.Millisecond
		srv.httpShutdownTimeout = 60 * time.Millisecond
		var prematureReturn atomic.Bool
		serveErrCh := make(chan error, 1)
		firstDeltaEntered := make(chan struct{})
		releaseFirstDelta := make(chan struct{})
		var gateOnce sync.Once
		srv.wrapSSEWriter = func(w http.ResponseWriter) http.ResponseWriter {
			return &unwrappingSlowSSEWriter{
				ResponseWriter: w,
				onWrite: func(p []byte) {
					if bytes.Contains(p, []byte("listen-chunk-1")) {
						gateOnce.Do(func() {
							close(firstDeltaEntered)
							<-releaseFirstDelta
						})
					}
					if bytes.Contains(p, []byte("event: message.delta")) || bytes.Contains(p, []byte("event: session.closed")) {
						time.Sleep(90 * time.Millisecond)
						if len(serveErrCh) != 0 {
							prematureReturn.Store(true)
						}
					}
				},
			}
		}

		srvCtx, cancelSrv := context.WithCancel(context.Background())
		defer cancelSrv()
		readyCh := make(chan string, 1)
		go func() {
			serveErrCh <- srv.ListenAndServe(srvCtx, "127.0.0.1:0", "", "", func(addr string) {
				readyCh <- addr
			})
		}()

		var boundAddr string
		select {
		case boundAddr = <-readyCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListenAndServe ready")
		}
		baseURL := "http://" + boundAddr
		httpClient := &http.Client{Timeout: 5 * time.Second}

		pairResp := doBridgeRequest(t, httpClient, http.MethodPost, baseURL+"/v1/pair", origin, "", map[string]any{
			"pairingCode": "CHB-LISTEN-SLOW-MULTI",
		})
		if pairResp.StatusCode != http.StatusOK {
			t.Fatalf("pair status = %d", pairResp.StatusCode)
		}
		var pairBody struct {
			SessionToken string `json:"sessionToken"`
		}
		if err := json.NewDecoder(pairResp.Body).Decode(&pairBody); err != nil {
			t.Fatalf("decode pair: %v", err)
		}
		pairResp.Body.Close()

		sessResp := doBridgeRequest(t, httpClient, http.MethodPost, baseURL+"/v1/sessions", origin, pairBody.SessionToken, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		if sessResp.StatusCode != http.StatusCreated {
			t.Fatalf("create session status = %d", sessResp.StatusCode)
		}
		var sessBody struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.NewDecoder(sessResp.Body).Decode(&sessBody); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		sessResp.Body.Close()

		sseReq, err := http.NewRequest(http.MethodGet, baseURL+"/v1/sessions/"+sessBody.SessionID+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		sseReq.Header.Set("Origin", origin)
		sseReq.Header.Set("Authorization", "Bearer "+pairBody.SessionToken)
		sseResp, err := (&http.Client{}).Do(sseReq)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer sseResp.Body.Close()

		// Read initial session.ready first so SSE is confirmed live.
		readyFrames, _ := readSSEFrames(t, sseResp.Body, 1)
		if len(readyFrames) != 1 || readyFrames[0].Event != string(EventSessionReady) {
			t.Fatalf("first SSE frame = %+v, want session.ready", readyFrames)
		}

		// Enqueue 3 buffered message.delta events via POST /turns.
		turnResp := doBridgeRequest(t, httpClient, http.MethodPost, baseURL+"/v1/sessions/"+sessBody.SessionID+"/turns", origin, pairBody.SessionToken, map[string]any{
			"prompt": "slow multi",
		})
		if turnResp.StatusCode != http.StatusAccepted {
			t.Fatalf("start turn status = %d", turnResp.StatusCode)
		}
		turnResp.Body.Close()

		// Wait until the SSE handler is actively inside ResponseWriter.Write
		// (after SetWriteDeadline has armed!), then start shutdown!
		select {
		case <-firstDeltaEntered:
		case <-time.After(2 * time.Second):
			close(releaseFirstDelta)
			t.Fatal("timed out waiting for first slow SSE write to enter")
		}

		cancelSrv()

		// Wait until shutdown has closed SSE admission, then issue a REAL
		// concurrent HTTP GET /events request while Stream #1 is still gated
		// inside Write -> MUST receive HTTP 503 immediately!
		admitDeadline := time.Now().Add(2 * time.Second)
		for !srv.shuttingDown.Load() {
			if time.Now().After(admitDeadline) {
				close(releaseFirstDelta)
				t.Fatal("timed out waiting for shuttingDown to become true")
			}
			time.Sleep(5 * time.Millisecond)
		}
		rejReq, err := http.NewRequest(http.MethodGet, baseURL+"/v1/sessions/"+sessBody.SessionID+"/events", nil)
		if err != nil {
			close(releaseFirstDelta)
			t.Fatal(err)
		}
		rejReq.Header.Set("Origin", origin)
		rejReq.Header.Set("Authorization", "Bearer "+pairBody.SessionToken)
		rejResp, err := httpClient.Do(rejReq)
		if err != nil {
			close(releaseFirstDelta)
			t.Fatalf("concurrent GET /events during SSE drain failed: %v", err)
		}
		rejResp.Body.Close()
		if rejResp.StatusCode != http.StatusServiceUnavailable {
			close(releaseFirstDelta)
			t.Fatalf("concurrent GET /events during SSE drain status = %d, want 503", rejResp.StatusCode)
		}

		// Release Stream #1 so it drains all 3 chunks + session.closed!
		close(releaseFirstDelta)

		// ListenAndServe MUST stay alive while the client reads all 3 chunks + session.closed!
		rest := readSSEFramesUntilEvent(t, sseResp.Body, string(EventSessionClosed))
		var joined strings.Builder
		for _, f := range rest {
			joined.WriteString(f.Event)
			joined.WriteByte(':')
			joined.WriteString(f.Data)
			joined.WriteByte('\n')
		}
		all := joined.String()
		for _, want := range []string{`listen-chunk-1`, `listen-chunk-2`, `listen-chunk-3`, `session.closed`, `"server_shutdown"`} {
			if !strings.Contains(all, want) {
				t.Fatalf("ListenAndServe SSE stream missing %q: %s", want, all)
			}
		}

		// ListenAndServe MUST NOT have returned while SSE was still writing!
		if prematureReturn.Load() {
			t.Fatal("ListenAndServe returned BEFORE slow multi-event SSE stream finished flushing session.closed")
		}
		// ListenAndServe MUST return nil cleanly once SSE drained!
		select {
		case serveErr := <-serveErrCh:
			if serveErr != nil {
				t.Fatalf("ListenAndServe returned error %v, want nil", serveErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListenAndServe to return after SSE drain")
		}
		// Once SSE admission is closed, enterSSE() MUST permanently reject new streams.
		if srv.enterSSE() {
			t.Fatal("enterSSE() returned true after shutdown closed SSE admission")
		}
	})

	// Round-39 Item 4: Listener accept failure on ListenAndServe MUST also wait
	// synchronously for live slow SSE streams to drain session.closed before
	// returning the listener error!
	t.Run("listener_error_drains_slow_sse_synchronously", func(t *testing.T) {
		rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
		srv, err := NewServer(Config{
			AllowedOrigins: []string{origin},
			Runtimes:       []Runtime{rt},
			PairingCode:    "CHB-LISTEN-ERR-DRAIN",
		})
		if err != nil {
			t.Fatal(err)
		}
		wantAcceptErr := errors.New("simulated fatal listener error")
		triggerListenerErr := make(chan struct{})
		srv.wrapListener = func(inner net.Listener) net.Listener {
			return &failOnDemandListener{
				Listener: inner,
				trigger:  triggerListenerErr,
				err:      wantAcceptErr,
			}
		}
		closedWriteEntered := make(chan struct{})
		releaseClosedWrite := make(chan struct{})
		var closedGateOnce sync.Once
		var prematureReturn atomic.Bool
		serveErrCh := make(chan error, 1)
		srv.wrapSSEWriter = func(w http.ResponseWriter) http.ResponseWriter {
			return &unwrappingSlowSSEWriter{
				ResponseWriter: w,
				onWrite: func(p []byte) {
					if bytes.Contains(p, []byte("event: session.closed")) {
						closedGateOnce.Do(func() {
							close(closedWriteEntered)
							<-releaseClosedWrite
						})
						if len(serveErrCh) != 0 {
							prematureReturn.Store(true)
						}
					}
				},
			}
		}

		srvCtx, cancelSrv := context.WithCancel(context.Background())
		defer cancelSrv()
		readyCh := make(chan string, 1)
		go func() {
			serveErrCh <- srv.ListenAndServe(srvCtx, "127.0.0.1:0", "", "", func(addr string) {
				readyCh <- addr
			})
		}()

		var boundAddr string
		select {
		case boundAddr = <-readyCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListenAndServe ready")
		}
		baseURL := "http://" + boundAddr
		httpClient := &http.Client{Timeout: 5 * time.Second}

		pairResp := doBridgeRequest(t, httpClient, http.MethodPost, baseURL+"/v1/pair", origin, "", map[string]any{
			"pairingCode": "CHB-LISTEN-ERR-DRAIN",
		})
		var pairBody struct {
			SessionToken string `json:"sessionToken"`
		}
		_ = json.NewDecoder(pairResp.Body).Decode(&pairBody)
		pairResp.Body.Close()

		sessResp := doBridgeRequest(t, httpClient, http.MethodPost, baseURL+"/v1/sessions", origin, pairBody.SessionToken, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		var sessBody struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.NewDecoder(sessResp.Body).Decode(&sessBody)
		sessResp.Body.Close()

		sseReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sessions/"+sessBody.SessionID+"/events", nil)
		sseReq.Header.Set("Origin", origin)
		sseReq.Header.Set("Authorization", "Bearer "+pairBody.SessionToken)
		sseResp, err := (&http.Client{}).Do(sseReq)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer sseResp.Body.Close()

		readyFrames, _ := readSSEFrames(t, sseResp.Body, 1)
		if len(readyFrames) != 1 || readyFrames[0].Event != string(EventSessionReady) {
			t.Fatalf("first SSE frame = %+v, want session.ready", readyFrames)
		}

		// Trigger fatal listener Accept error while SSE stream is live!
		close(triggerListenerErr)

		// Wait until session.closed write is gated inside slow writer, verify
		// ListenAndServe has NOT returned yet, then release!
		select {
		case <-closedWriteEntered:
		case <-time.After(3 * time.Second):
			close(releaseClosedWrite)
			t.Fatal("timed out waiting for session.closed write after listener error")
		}
		select {
		case err := <-serveErrCh:
			close(releaseClosedWrite)
			t.Fatalf("ListenAndServe returned prematurely before SSE drained on listener error: %v", err)
		case <-time.After(80 * time.Millisecond):
		}
		close(releaseClosedWrite)

		rest := readSSEFramesUntilEvent(t, sseResp.Body, string(EventSessionClosed))
		foundClosed := false
		for _, f := range rest {
			if f.Event == string(EventSessionClosed) && strings.Contains(f.Data, `"server_shutdown"`) {
				foundClosed = true
			}
		}
		if !foundClosed {
			t.Fatalf("SSE stream missing session.closed after listener error: %+v", rest)
		}
		if prematureReturn.Load() {
			t.Fatal("ListenAndServe returned before session.closed write finished")
		}
		select {
		case serveErr := <-serveErrCh:
			if !errors.Is(serveErr, wantAcceptErr) {
				t.Fatalf("ListenAndServe err = %v, want %v", serveErr, wantAcceptErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ListenAndServe to return after listener error drain")
		}
	})
}

func TestServerCloseReservedSlotForSessionClosedOnFullQueue(t *testing.T) {
	// Round-39 Item 3: A non-evicted SSE subscriber at 100% item capacity OR
	// 100% byte capacity MUST still receive terminal EventSessionClosed without
	// being evicted or losing its queued backlog!
	t.Run("item_full_queue_delivers_all_events_and_session_closed", func(t *testing.T) {
		hub := NewEventHub(defaultSSESubscriberBatch)
		_, sub, closed, err := hub.Subscribe(0)
		if err != nil || closed || sub == nil {
			t.Fatalf("Subscribe: err=%v closed=%v sub=%v", err, closed, sub)
		}
		defer hub.Unsubscribe(sub)

		// Fill subscriber channel to 100% of its ordinary item budget (maxEvents).
		for i := 1; i <= sub.maxEvents; i++ {
			hub.Publish(BridgeEvent{
				SessionID: "sess_full_items",
				Type:      EventMessageDelta,
				Payload:   json.RawMessage(fmt.Sprintf(`{"delta":"msg-%d"}`, i)),
			})
		}
		if sub.evicted.Load() {
			t.Fatal("subscriber unexpectedly evicted at exact maxEvents ordinary capacity")
		}

		// Publish terminal EventSessionClosed and close hub -> MUST NOT evict!
		hub.Publish(BridgeEvent{
			SessionID: "sess_full_items",
			Type:      EventSessionClosed,
			Payload:   json.RawMessage(`{"reason":"server_shutdown"}`),
		})
		hub.Close()

		if sub.evicted.Load() {
			t.Fatal("subscriber at 100% item capacity was evicted by terminal EventSessionClosed")
		}

		var got []BridgeEvent
		for ev := range sub.ch {
			got = append(got, ev)
		}
		if len(got) != sub.maxEvents+1 {
			t.Fatalf("received %d events, want %d (all queued events + session.closed)", len(got), sub.maxEvents+1)
		}
		if got[len(got)-1].Type != EventSessionClosed {
			t.Fatalf("final event type = %s, want %s", got[len(got)-1].Type, EventSessionClosed)
		}
	})

	t.Run("byte_full_queue_delivers_all_events_and_session_closed", func(t *testing.T) {
		hub := NewEventHub(64)
		hub.maxBytes = 1024
		_, sub, closed, err := hub.Subscribe(0)
		if err != nil || closed || sub == nil {
			t.Fatalf("Subscribe: err=%v closed=%v sub=%v", err, closed, sub)
		}
		defer hub.Unsubscribe(sub)

		// Fill subscriber up to exact byte budget (leaving < bridgeEventSize(session.closed) headroom).
		ev := BridgeEvent{
			SessionID: "sess_full_bytes",
			Type:      EventMessageDelta,
			Payload:   json.RawMessage(`{"delta":"` + strings.Repeat("a", 850) + `"}`),
		}
		hub.Publish(ev)
		if sub.evicted.Load() {
			t.Fatal("subscriber unexpectedly evicted within byte budget")
		}
		if sub.queuedBytes+bridgeEventSize(BridgeEvent{SessionID: "sess_full_bytes", Type: EventSessionClosed, Payload: json.RawMessage(`{"reason":"server_shutdown"}`)}) <= hub.maxBytes {
			t.Fatalf("test setup error: expected session.closed to exceed ordinary maxBytes (queued=%d max=%d)", sub.queuedBytes, hub.maxBytes)
		}

		// Terminal EventSessionClosed MUST still be delivered without eviction!
		hub.Publish(BridgeEvent{
			SessionID: "sess_full_bytes",
			Type:      EventSessionClosed,
			Payload:   json.RawMessage(`{"reason":"server_shutdown"}`),
		})
		hub.Close()

		if sub.evicted.Load() {
			t.Fatal("subscriber at byte budget limit was evicted by terminal EventSessionClosed")
		}
		var got []BridgeEvent
		for e := range sub.ch {
			got = append(got, e)
		}
		if len(got) != 2 || got[0].Type != EventMessageDelta || got[1].Type != EventSessionClosed {
			t.Fatalf("received %+v, want [message.delta, session.closed]", got)
		}
	})
}

type unwrappingSlowSSEWriter struct {
	http.ResponseWriter
	onWrite func(p []byte)
}

func (w *unwrappingSlowSSEWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *unwrappingSlowSSEWriter) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *unwrappingSlowSSEWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type failOnDemandListener struct {
	net.Listener
	trigger chan struct{}
	err     error
	once    sync.Once
}

func (l *failOnDemandListener) Accept() (net.Conn, error) {
	type acceptRes struct {
		conn net.Conn
		err  error
	}
	ch := make(chan acceptRes, 1)
	go func() {
		conn, err := l.Listener.Accept()
		ch <- acceptRes{conn: conn, err: err}
	}()
	select {
	case res := <-ch:
		return res.conn, res.err
	case <-l.trigger:
		l.once.Do(func() {
			_ = l.Listener.Close()
		})
		res := <-ch
		if res.conn != nil {
			_ = res.conn.Close()
		}
		return nil, l.err
	}
}

type delayedMultiEventSSEResponseWriter struct {
	mu                   sync.Mutex
	header               http.Header
	status               int
	buf                  bytes.Buffer
	readyFlushed         chan struct{}
	readyOnce            sync.Once
	delayPerEv           time.Duration
	checkAuthCtx         context.Context
	prematureAuthCancels bool
}

func (w *delayedMultiEventSSEResponseWriter) Header() http.Header { return w.header }

func (w *delayedMultiEventSSEResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = code
	}
	w.mu.Unlock()
}

func (w *delayedMultiEventSSEResponseWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("event: message.delta")) || bytes.Contains(p, []byte("event: session.closed")) {
		time.Sleep(w.delayPerEv)
		if w.checkAuthCtx != nil && w.checkAuthCtx.Err() != nil {
			w.mu.Lock()
			w.prematureAuthCancels = true
			w.mu.Unlock()
		}
	}
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	return n, err
}

func (w *delayedMultiEventSSEResponseWriter) Flush() {
	w.mu.Lock()
	hasReady := bytes.Contains(w.buf.Bytes(), []byte("session.ready"))
	w.mu.Unlock()
	if hasReady {
		w.readyOnce.Do(func() {
			close(w.readyFlushed)
		})
	}
}

func (w *delayedMultiEventSSEResponseWriter) sawPrematureAuthCancel() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prematureAuthCancels
}

func (w *delayedMultiEventSSEResponseWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type slowSSEResponseWriter struct {
	mu                 sync.Mutex
	header             http.Header
	status             int
	buf                bytes.Buffer
	readyFlushed       chan struct{}
	readyOnce          sync.Once
	closedWriteEntered chan struct{}
	closedOnce         sync.Once
	releaseClosedWrite chan struct{}
}

func (w *slowSSEResponseWriter) Header() http.Header { return w.header }

func (w *slowSSEResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = code
	}
	w.mu.Unlock()
}

func (w *slowSSEResponseWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("session.closed")) {
		w.closedOnce.Do(func() {
			close(w.closedWriteEntered)
			<-w.releaseClosedWrite
		})
	}
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	return n, err
}

func (w *slowSSEResponseWriter) Flush() {
	w.mu.Lock()
	hasReady := bytes.Contains(w.buf.Bytes(), []byte("session.ready"))
	w.mu.Unlock()
	if hasReady {
		w.readyOnce.Do(func() {
			close(w.readyFlushed)
		})
	}
}

func (w *slowSSEResponseWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
