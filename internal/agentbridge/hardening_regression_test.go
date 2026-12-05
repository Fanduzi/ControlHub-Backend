package agentbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/mcpserver"
)

func pairTestBridge(t *testing.T, ts *httptest.Server, origin, code string) string {
	t.Helper()
	resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]string{
		"pairingCode": code,
	})
	var parsed struct {
		SessionToken string `json:"sessionToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		resp.Body.Close()
		t.Fatalf("decode pair response: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || parsed.SessionToken == "" {
		t.Fatalf("pair failed: status=%d", resp.StatusCode)
	}
	return parsed.SessionToken
}

func TestAuthIdleExpiryTearsDownActiveSessionAndSSE(t *testing.T) {
	const origin = "http://localhost:3000"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Runtimes:          []Runtime{rt},
		PairingCode:       "CHB-IDLE-EXPIRY-TEST-CODE",
		SessionTTL:        5 * time.Second,
		SessionIdleTTL:    80 * time.Millisecond,
		KeepaliveInterval: 1 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	token := pairTestBridge(t, ts, origin, "CHB-IDLE-EXPIRY-TEST-CODE")
	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d, want 201", createResp.StatusCode)
	}

	rt.mu.Lock()
	ephemeralDir := rt.startRequests[0].WorkspaceDir
	rt.mu.Unlock()

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", nil)
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}

	sseClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, sseResp.Body)
		sseResp.Body.Close()
		close(sseClosed)
	}()

	// Wait for idle timer (80ms) to fire automatically with zero further HTTP requests.
	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("open SSE stream did not terminate when auth session hit idle TTL")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rt.closedCount() == 1 {
			if _, statErr := os.Stat(ephemeralDir); os.IsNotExist(statErr) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if rt.closedCount() != 1 {
		t.Fatalf("expected active runtime handle closed on idle expiry, closedCount=%d", rt.closedCount())
	}
	if _, statErr := os.Stat(ephemeralDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected ephemeral workspace %q removed on idle expiry, statErr=%v", ephemeralDir, statErr)
	}

	postResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", origin, token, nil)
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("post-idle-expiry status = %d, want 401", postResp.StatusCode)
	}
}

func TestAuthAbsoluteExpiryTearsDownActiveSessionEvenWithActivity(t *testing.T) {
	const origin = "http://localhost:3000"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Runtimes:          []Runtime{rt},
		PairingCode:       "CHB-ABS-EXPIRY-TEST-CODE",
		SessionTTL:        150 * time.Millisecond,
		SessionIdleTTL:    100 * time.Millisecond,
		KeepaliveInterval: 1 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	token := pairTestBridge(t, ts, origin, "CHB-ABS-EXPIRY-TEST-CODE")
	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "topology_qa",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "topology"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d, want 201", createResp.StatusCode)
	}

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", nil)
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	sseClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, sseResp.Body)
		sseResp.Body.Close()
		close(sseClosed)
	}()

	// Refresh idle TTL at 60ms (inside idle TTL of 100ms), then let absolute TTL (150ms) expire.
	time.Sleep(60 * time.Millisecond)
	keepAliveResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", origin, token, nil)
	keepAliveResp.Body.Close()
	if keepAliveResp.StatusCode != http.StatusOK {
		t.Fatalf("mid-window capabilities status = %d, want 200", keepAliveResp.StatusCode)
	}

	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("open SSE stream did not terminate when auth session hit absolute TTL")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && rt.closedCount() < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	if rt.closedCount() != 1 {
		t.Fatalf("expected runtime handle closed on absolute expiry, closedCount=%d", rt.closedCount())
	}
}

func TestAuthRevocationRacingStartSessionClosesHandleAndTempDir(t *testing.T) {
	const origin = "http://localhost:3000"
	inStart := make(chan string, 1)

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStartCtx = func(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		inStart <- req.WorkspaceDir
		// Wait until auth revocation cancels startCtx, then deliberately return
		// a live handle to prove SessionManager's locked publish check closes it
		// AND deletes the temp dir BEFORE DELETE /v1/auth/session returns 204!
		<-ctx.Done()
		return &fakeSessionHandle{sessionID: req.SessionID, cb: cb}, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-RACE-REVOKE-START-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	token := pairTestBridge(t, ts, origin, "CHB-RACE-REVOKE-START-CODE")

	createStatusCh := make(chan int, 1)
	go func() {
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		resp.Body.Close()
		createStatusCh <- resp.StatusCode
	}()

	ephemeralDir := <-inStart

	// Revoke auth while StartSession is mid-flight; Revoke joins in-flight cleanup!
	revResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/auth/session", origin, token, nil)
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/auth/session status = %d, want 204", revResp.StatusCode)
	}

	// By the time Revoke returns 204, the late handle is ALREADY closed and temp dir removed!
	if rt.closedCount() != 1 {
		t.Fatalf("unpublished handle was NOT closed before Revoke returned: closedCount=%d", rt.closedCount())
	}
	if _, statErr := os.Stat(ephemeralDir); !os.IsNotExist(statErr) {
		t.Fatalf("ephemeral temp dir %q leaked after raced auth revocation: %v", ephemeralDir, statErr)
	}

	status := <-createStatusCh
	if status != http.StatusUnauthorized {
		t.Fatalf("raced CreateSession status = %d, want 401", status)
	}

	srv.sessions.mu.Lock()
	published := len(srv.sessions.sessions)
	reserved := len(srv.sessions.reservedByAuth)
	srv.sessions.mu.Unlock()
	if published != 0 || reserved != 0 {
		t.Fatalf("expected 0 published sessions and 0 reserved slots, got published=%d reserved=%d", published, reserved)
	}
}

func TestCancelRacingApprovalRegistrationFailsClosed(t *testing.T) {
	const origin = "http://localhost:3000"
	cancelIssued := make(chan struct{})
	apprOutcomeCh := make(chan struct {
		dec ApprovalDecision
		err error
	}, 1)

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, _ TurnStartRequest, cb SessionCallbacks) (string, error) {
			go func() {
				<-cancelIssued
				dec, err := cb.RequestApproval(context.Background(), ApprovalRequest{
					TurnID: "rt_race_turn",
					Kind:   ApprovalKindPermission,
					Title:  "Late approval after cancel started",
					Options: []ApprovalOption{
						{OptionID: "raw_allow", Name: "Allow", Kind: "allow_once"},
					},
				})
				apprOutcomeCh <- struct {
					dec ApprovalDecision
					err error
				}{dec: dec, err: err}
				cb.Emit(BridgeEvent{
					Type:    EventTurnCompleted,
					TurnID:  "rt_race_turn",
					Payload: json.RawMessage(`{"turnId":"rt_race_turn","stopReason":"cancelled"}`),
				})
			}()
			return "rt_race_turn", nil
		}
		return h, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-CANCEL-APPR-RACE-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-CANCEL-APPR-RACE-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "race-approval",
	})
	turnResp.Body.Close()
	if turnResp.StatusCode != http.StatusAccepted {
		t.Fatalf("start turn status = %d", turnResp.StatusCode)
	}

	// Cancel turn BEFORE runtime invokes RequestApproval.
	cancelResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/cancel", origin, token, nil)
	cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d", cancelResp.StatusCode)
	}
	close(cancelIssued)

	out := <-apprOutcomeCh
	if out.dec.Decision != ApprovalCancel || !errors.Is(out.err, ErrApprovalCanceled) {
		t.Fatalf("expected fail-closed cancel when RequestApproval races CancelTurn, got dec=%+v err=%v", out.dec, out.err)
	}

	// Ensure NO approval.requested event was ever published to the EventHub.
	srv.sessions.mu.Lock()
	ms := srv.sessions.sessions[sess.SessionID]
	srv.sessions.mu.Unlock()
	replay, sub, _, err := ms.hub.Subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	ms.hub.Unsubscribe(sub)
	for _, ev := range replay {
		if ev.Type == EventApprovalRequested {
			t.Fatalf("unexpected approval.requested published after cancel started: %+v", ev)
		}
	}
}

func TestCrossChunkStreamingSecretRedactionAndUTF8(t *testing.T) {
	const (
		origin = "http://localhost:3000"
		secret = "chmp_split_secret_across_sse_chunks_42"
	)

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, _ TurnStartRequest, cb SessionCallbacks) (string, error) {
			const rtTurnID = "runtime_secret_turn_999"
			cb.Emit(BridgeEvent{
				Type:    EventTurnStarted,
				TurnID:  rtTurnID,
				Payload: json.RawMessage(`{"turnId":"` + rtTurnID + `"}`),
			})
			// Split the secret across 2 reasoning chunks and 3 message chunks with multi-byte UTF-8.
			cb.Emit(BridgeEvent{
				Type:    EventReasoningDelta,
				TurnID:  rtTurnID,
				Payload: mustMarshalPayload(map[string]string{"delta": "思考中: " + secret[:11]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventReasoningDelta,
				TurnID:  rtTurnID,
				Payload: mustMarshalPayload(map[string]string{"delta": secret[11:] + " 完成"}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  rtTurnID,
				Payload: mustMarshalPayload(map[string]string{"delta": "前缀结果 " + secret[:10]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  rtTurnID,
				Payload: mustMarshalPayload(map[string]string{"delta": secret[10:25]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  rtTurnID,
				Payload: mustMarshalPayload(map[string]string{"delta": secret[25:] + " 结尾✅"}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventTurnCompleted,
				TurnID:  rtTurnID,
				Payload: json.RawMessage(`{"turnId":"` + rtTurnID + `","stopReason":"end_turn"}`),
			})
			return rtTurnID, nil
		}
		return h, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-CROSS-CHUNK-REDACT-CODE",
		MCPConfig: MCPConfig{
			Command:       "/usr/local/bin/controlhub-mcp",
			URL:           "https://controlhub.internal",
			PersonalToken: secret,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-CROSS-CHUNK-REDACT-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "split-secret",
	})
	var turnBody struct {
		TurnID string `json:"turnId"`
	}
	_ = json.NewDecoder(turnResp.Body).Decode(&turnBody)
	turnResp.Body.Close()
	if turnResp.StatusCode != http.StatusAccepted || !strings.HasPrefix(turnBody.TurnID, "turn_") {
		t.Fatalf("unexpected turn response: %d %+v", turnResp.StatusCode, turnBody)
	}
	if turnBody.TurnID == "runtime_secret_turn_999" {
		t.Fatal("runtime-supplied turnID leaked into HTTP 202 response")
	}

	// Read full SSE replay up to turn.completed.
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", nil)
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	// Close session so SSE terminates cleanly after replay + session.closed.
	delResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/sessions/"+sess.SessionID, origin, token, nil)
	delResp.Body.Close()

	frames, _ := readSSEFrames(t, sseResp.Body, 0)
	sseResp.Body.Close()

	var msgText, reasoningText strings.Builder
	var sawStarted, sawDelta, sawCompleted bool
	for _, f := range frames {
		if strings.Contains(f.Data, secret) {
			t.Fatalf("SSE frame %s leaked secret: %s", f.Event, f.Data)
		}
		if strings.Contains(f.Data, "runtime_secret_turn_999") {
			t.Fatalf("SSE frame %s leaked raw runtime turnID: %s", f.Event, f.Data)
		}
		var env BridgeEvent
		if err := json.Unmarshal([]byte(f.Data), &env); err != nil {
			t.Fatalf("unmarshal SSE frame %s: %v", f.Event, err)
		}
		switch env.Type {
		case EventTurnStarted:
			sawStarted = true
			if env.TurnID != turnBody.TurnID {
				t.Fatalf("turn.started TurnID=%q, want HTTP 202 turnId=%q", env.TurnID, turnBody.TurnID)
			}
			var p struct {
				TurnID string `json:"turnId"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			if p.TurnID != turnBody.TurnID {
				t.Fatalf("turn.started payload.turnId=%q, want %q", p.TurnID, turnBody.TurnID)
			}
		case EventReasoningDelta:
			if env.TurnID != turnBody.TurnID {
				t.Fatalf("reasoning.delta TurnID=%q, want %q", env.TurnID, turnBody.TurnID)
			}
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			reasoningText.WriteString(p.Delta)
		case EventMessageDelta:
			sawDelta = true
			if env.TurnID != turnBody.TurnID {
				t.Fatalf("message.delta TurnID=%q, want %q", env.TurnID, turnBody.TurnID)
			}
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			msgText.WriteString(p.Delta)
		case EventTurnCompleted:
			sawCompleted = true
			if env.TurnID != turnBody.TurnID {
				t.Fatalf("turn.completed TurnID=%q, want %q", env.TurnID, turnBody.TurnID)
			}
			var p struct {
				TurnID string `json:"turnId"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			if p.TurnID != turnBody.TurnID {
				t.Fatalf("turn.completed payload.turnId=%q, want %q", p.TurnID, turnBody.TurnID)
			}
		}
	}

	if !sawStarted || !sawDelta || !sawCompleted {
		t.Fatalf("missing turn lifecycle events: started=%v delta=%v completed=%v (frames=%+v)", sawStarted, sawDelta, sawCompleted, frames)
	}
	if got := reasoningText.String(); got != "思考中: [REDACTED] 完成" {
		t.Fatalf("redacted reasoning = %q, want %q", got, "思考中: [REDACTED] 完成")
	}
	if got := msgText.String(); got != "前缀结果 [REDACTED] 结尾✅" {
		t.Fatalf("redacted message = %q, want %q", got, "前缀结果 [REDACTED] 结尾✅")
	}
}

func TestActionScopedMCPAllowedToolsEnforcement(t *testing.T) {
	// 1. Verify every action's tool allowlist is strictly least-privilege AND
	//    accepted by the real internal/mcpserver.NewFullServerWithOptions!
	up, err := mcpserver.NewUpstream("https://controlhub.internal", "chmp_action_scope_verify", false)
	if err != nil {
		t.Fatal(err)
	}

	qaTools := MCPToolsForAction(ActionQueryAssist)
	if slices.Contains(qaTools, "run_readonly_query") || slices.Contains(qaTools, "save_investigation_draft") {
		t.Fatalf("query_assist must NEVER expose run_readonly_query or save_investigation_draft: %v", qaTools)
	}
	if _, err := mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{AllowedTools: qaTools}); err != nil {
		t.Fatalf("mcpserver rejected query_assist tools %v: %v", qaTools, err)
	}

	invTools := MCPToolsForAction(ActionInvestigationDraft)
	if slices.Contains(invTools, "run_readonly_query") || !slices.Contains(invTools, "save_investigation_draft") {
		t.Fatalf("investigation_draft allowlist mismatch: %v", invTools)
	}
	if _, err := mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{AllowedTools: invTools}); err != nil {
		t.Fatalf("mcpserver rejected investigation_draft tools %v: %v", invTools, err)
	}

	topoTools := MCPToolsForAction(ActionTopologyQA)
	if slices.Contains(topoTools, "run_readonly_query") || slices.Contains(topoTools, "save_investigation_draft") {
		t.Fatalf("topology_qa must NEVER expose run_readonly_query or save_investigation_draft: %v", topoTools)
	}
	if _, err := mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{AllowedTools: topoTools}); err != nil {
		t.Fatalf("mcpserver rejected topology_qa tools %v: %v", topoTools, err)
	}

	// 2. Verify SessionManager binds action-specific AllowedTools onto SessionStartRequest.MCPConfig.
	const origin = "http://localhost:3000"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-ACTION-MCP-TOOLS-CODE",
		MCPConfig: MCPConfig{
			Command:       "/usr/local/bin/controlhub-mcp",
			URL:           "https://controlhub.internal",
			PersonalToken: "chmp_action_scope_verify",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-ACTION-MCP-TOOLS-CODE")

	for _, tc := range []struct {
		action Action
		kind   ContextKind
		want   []string
	}{
		{ActionQueryAssist, ContextKindQueryError, qaTools},
		{ActionInvestigationDraft, ContextKindServiceInvestigation, invTools},
		{ActionTopologyQA, ContextKindTopology, topoTools},
	} {
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter": "fake",
			"action":  tc.action,
			"context": map[string]any{"schema": ContextSchemaV1, "kind": tc.kind},
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s session status = %d", tc.action, resp.StatusCode)
		}
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.startRequests) != 3 {
		t.Fatalf("expected 3 startRequests, got %d", len(rt.startRequests))
	}
	if !slices.Equal(rt.startRequests[0].MCPConfig.AllowedTools, qaTools) {
		t.Fatalf("query_assist AllowedTools = %v, want %v", rt.startRequests[0].MCPConfig.AllowedTools, qaTools)
	}
	if !slices.Equal(rt.startRequests[1].MCPConfig.AllowedTools, invTools) {
		t.Fatalf("investigation_draft AllowedTools = %v, want %v", rt.startRequests[1].MCPConfig.AllowedTools, invTools)
	}
	if !slices.Equal(rt.startRequests[2].MCPConfig.AllowedTools, topoTools) {
		t.Fatalf("topology_qa AllowedTools = %v, want %v", rt.startRequests[2].MCPConfig.AllowedTools, topoTools)
	}
}

func TestSSE410ReplayGapByteBudgetSubscriberCapAndFutureSeq(t *testing.T) {
	const origin = "http://localhost:3000"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Runtimes:          []Runtime{rt},
		PairingCode:       "CHB-SSE-BUDGET-TEST-CODE",
		EventBufferSize:   4,
		KeepaliveInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-SSE-BUDGET-TEST-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	// 1. Duplicate afterSeq query param -> 400 bad_request.
	dupResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0&afterSeq=1", origin, token, nil)
	dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate afterSeq status = %d, want 400", dupResp.StatusCode)
	}

	// 2. Future afterSeq > currentSeq (currentSeq=1 after session.ready) -> 400 bad_request.
	futureResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=99", origin, token, nil)
	futureResp.Body.Close()
	if futureResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("future afterSeq status = %d, want 400", futureResp.StatusCode)
	}

	// 3. Publish enough events to evict seq 1..4 from the 4-slot ring buffer, then
	//    request afterSeq=1 -> HTTP 410 Gone with error="replay_gap".
	for i := 0; i < 3; i++ {
		tr := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{
			"prompt": "quick",
		})
		tr.Body.Close()
	}
	gapResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=1", origin, token, nil)
	var gapErr ErrorResponse
	_ = json.NewDecoder(gapResp.Body).Decode(&gapErr)
	gapResp.Body.Close()
	if gapResp.StatusCode != http.StatusGone || gapErr.Error != "replay_gap" {
		t.Fatalf("evicted afterSeq = %d %+v, want 410 replay_gap", gapResp.StatusCode, gapErr)
	}

	// 4. Concurrent SSE subscriber cap (max 4 -> 5th returns 429 rate_limited).
	var cancels []context.CancelFunc
	var bodies []io.ReadCloser
	defer func() {
		for _, c := range cancels {
			c()
		}
		for _, b := range bodies {
			b.Close()
		}
	}()
	for i := 0; i < maxSubscribersPerSession; i++ {
		sCtx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		req, _ := http.NewRequestWithContext(sCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("open subscriber %d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("subscriber %d status = %d, want 200", i, resp.StatusCode)
		}
		bodies = append(bodies, resp.Body)
	}
	fifthResp := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", origin, token, nil)
	var fifthErr ErrorResponse
	_ = json.NewDecoder(fifthResp.Body).Decode(&fifthErr)
	fifthResp.Body.Close()
	if fifthResp.StatusCode != http.StatusTooManyRequests || fifthErr.Error != "rate_limited" {
		t.Fatalf("5th subscriber = %d %+v, want 429 rate_limited", fifthResp.StatusCode, fifthErr)
	}

	// 5. Byte-budget ring buffer eviction also triggers ErrReplayGap.
	byteHub := NewEventHub(512)
	bigPayload := mustMarshalPayload(map[string]string{"delta": strings.Repeat("B", 700*1024)})
	for i := 0; i < 5; i++ {
		byteHub.Publish(BridgeEvent{Type: EventMessageDelta, Payload: bigPayload})
	}
	if _, _, _, err := byteHub.Subscribe(1); !errors.Is(err, ErrReplayGap) {
		t.Fatalf("byte-budget evicted Subscribe(1) err = %v, want ErrReplayGap", err)
	}
}

func TestUnexpectedChildExitRetiresSessionAndReleasesQuota(t *testing.T) {
	const origin = "http://localhost:3000"
	wsDir := t.TempDir()
	codexRT := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0"},
	})
	srv, err := NewServer(Config{
		AllowedOrigins:     []string{origin},
		Workspaces:         []string{wsDir},
		Runtimes:           []Runtime{codexRT},
		PairingCode:        "CHB-CHILD-CRASH-QUOTA-CODE",
		MaxSessionsPerAuth: 1,
		KeepaliveInterval:  10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-CHILD-CRASH-QUOTA-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter":     "codex",
		"workspaceId": "ws-1",
		"action":      "query_assist",
		"context":     map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session 1 status = %d", createResp.StatusCode)
	}

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", nil)
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	framesCh := make(chan []sseFrame, 1)
	go func() {
		frames, _ := readSSEFrames(t, sseResp.Body, 0)
		sseResp.Body.Close()
		framesCh <- frames
	}()

	// Trigger subprocess crash mid-turn.
	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{
		"prompt": "crash",
	})
	turnResp.Body.Close()

	var frames []sseFrame
	select {
	case frames = <-framesCh:
	case <-time.After(5 * time.Second):
		t.Fatal("SSE stream did not close after unexpected child exit")
	}

	var sawFailed, sawClosed bool
	for _, f := range frames {
		if f.Event == string(EventTurnFailed) && strings.Contains(f.Data, `"process_exited"`) {
			sawFailed = true
		}
		if f.Event == string(EventSessionClosed) {
			sawClosed = true
		}
	}
	if !sawFailed || !sawClosed {
		t.Fatalf("expected turn.failed(process_exited) + session.closed after crash, got %+v", frames)
	}

	// Because MaxSessionsPerAuth == 1, creating a new session proves the dead
	// session was retired and its quota slot was released!
	deadline := time.Now().Add(3 * time.Second)
	var status int
	for time.Now().Before(deadline) {
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter":     "codex",
			"workspaceId": "ws-1",
			"action":      "query_assist",
			"context":     map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		status = resp.StatusCode
		resp.Body.Close()
		if status == http.StatusCreated {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if status != http.StatusCreated {
		t.Fatalf("expected quota slot released after child exit, got status=%d", status)
	}
}

func TestClientDisconnectMidStartTurnRunsBoundedCancel(t *testing.T) {
	const origin = "http://localhost:3000"
	inStartTurn := make(chan struct{})
	var cancelMu sync.Mutex
	cancelCalled := make(chan struct{}, 1)

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(ctx context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			if turnReq.Prompt == "disconnect-mid-start" {
				close(inStartTurn)
				<-ctx.Done()
				return "", ctx.Err()
			}
			cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: "rt_after", Payload: json.RawMessage(`{"turnId":"rt_after"}`)})
			cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: "rt_after", Payload: json.RawMessage(`{"turnId":"rt_after","stopReason":"end_turn"}`)})
			return "rt_after", nil
		}
		h.onCancelTurn = func(_ context.Context, _ string, _ SessionCallbacks) error {
			cancelMu.Lock()
			select {
			case cancelCalled <- struct{}{}:
			default:
			}
			cancelMu.Unlock()
			return nil
		}
		return h, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-DISCONNECT-START-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-DISCONNECT-START-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", strings.NewReader(`{"prompt":"disconnect-mid-start"}`))
	req.Header.Set("Origin", origin)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	doneReq := make(chan struct{})
	go func() {
		defer close(doneReq)
		resp, err := ts.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()

	<-inStartTurn
	cancelReq()
	<-doneReq

	select {
	case <-cancelCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected bounded CancelTurn cleanup when client disconnected mid-StartTurn")
	}

	// Follow-up turn succeeds (active-turn guard was cleanly released after cancel cleanup).
	deadline := time.Now().Add(2 * time.Second)
	var nextStatus int
	for time.Now().Before(deadline) {
		nextResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{
			"prompt": "follow-up",
		})
		nextStatus = nextResp.StatusCode
		nextResp.Body.Close()
		if nextStatus == http.StatusAccepted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if nextStatus != http.StatusAccepted {
		t.Fatalf("follow-up turn after disconnect cleanup status = %d, want 202", nextStatus)
	}
}

func TestAuthIdleAndAbsoluteExpiryAbortInFlightStartSession(t *testing.T) {
	const origin = "http://localhost:3000"

	cases := []struct {
		name       string
		sessionTTL time.Duration
		idleTTL    time.Duration
		refreshAt  time.Duration
	}{
		{
			name:       "idle expiry aborts in-flight StartSession",
			sessionTTL: 5 * time.Second,
			idleTTL:    80 * time.Millisecond,
		},
		{
			name:       "absolute expiry aborts in-flight StartSession even after idle refresh",
			sessionTTL: 140 * time.Millisecond,
			idleTTL:    100 * time.Millisecond,
			refreshAt:  50 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inStart := make(chan string, 1)
			ctxCanceled := make(chan struct{}, 1)
			rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
			rt.onStartCtx = func(ctx context.Context, req SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
				inStart <- req.WorkspaceDir
				<-ctx.Done()
				ctxCanceled <- struct{}{}
				return nil, ctx.Err()
			}

			srv, err := NewServer(Config{
				AllowedOrigins: []string{origin},
				Runtimes:       []Runtime{rt},
				PairingCode:    "CHB-INFLIGHT-TTL-TEST-CODE",
				SessionTTL:     tc.sessionTTL,
				SessionIdleTTL: tc.idleTTL,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close(context.Background())

			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()
			token := pairTestBridge(t, ts, origin, "CHB-INFLIGHT-TTL-TEST-CODE")

			if tc.refreshAt > 0 {
				time.Sleep(tc.refreshAt)
				r := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/capabilities", origin, token, nil)
				r.Body.Close()
			}

			statusCh := make(chan int, 1)
			go func() {
				resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
					"adapter": "fake",
					"action":  "query_assist",
					"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
				})
				resp.Body.Close()
				statusCh <- resp.StatusCode
			}()

			ephemeralDir := <-inStart
			select {
			case <-ctxCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight StartSession ctx was not canceled on auth expiry")
			}

			if status := <-statusCh; status != http.StatusUnauthorized {
				t.Fatalf("aborted in-flight CreateSession status = %d, want 401", status)
			}
			if _, statErr := os.Stat(ephemeralDir); !os.IsNotExist(statErr) {
				t.Fatalf("ephemeral temp dir %q was not cleaned up after auth expiry: %v", ephemeralDir, statErr)
			}
		})
	}
}

func TestDelayedPriorTurnEventCannotClaimSuccessorTurn(t *testing.T) {
	const origin = "http://localhost:3000"
	var emitFn func(BridgeEvent)
	turn2Ready := make(chan struct{})
	turn2Release := make(chan struct{})

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		emitFn = cb.Emit
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			if turnReq.Prompt == "turn-1" {
				cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: "rt_turn_1", Payload: json.RawMessage(`{"turnId":"rt_turn_1"}`)})
				cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: "rt_turn_1", Payload: json.RawMessage(`{"turnId":"rt_turn_1","stopReason":"end_turn"}`)})
				return "rt_turn_1", nil
			}
			// Simulate turn-2 still in-flight while a delayed event from rt_turn_1 arrives!
			close(turn2Ready)
			<-turn2Release
			cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: "rt_turn_2", Payload: json.RawMessage(`{"turnId":"rt_turn_2"}`)})
			cb.Emit(BridgeEvent{Type: EventMessageDelta, TurnID: "rt_turn_2", Payload: json.RawMessage(`{"delta":"REAL_TURN_2"}`)})
			cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: "rt_turn_2", Payload: json.RawMessage(`{"turnId":"rt_turn_2","stopReason":"end_turn"}`)})
			return "rt_turn_2", nil
		}
		return h, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-RETIRED-TURN-ISO-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-RETIRED-TURN-ISO-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	// Complete turn 1 -> rt_turn_1 is now retired!
	r1 := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{"prompt": "turn-1"})
	r1.Body.Close()

	// Start turn 2 (blocks inside StartTurn before returning rt_turn_2).
	r2Done := make(chan int, 1)
	go func() {
		r2 := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{"prompt": "turn-2"})
		r2.Body.Close()
		r2Done <- r2.StatusCode
	}()
	<-turn2Ready

	// Inject a delayed event from retired rt_turn_1 while turn 2 is starting!
	emitFn(BridgeEvent{Type: EventMessageDelta, TurnID: "rt_turn_1", Payload: json.RawMessage(`{"delta":"STALE_TURN_1_LEAK"}`)})
	close(turn2Release)
	if status := <-r2Done; status != http.StatusAccepted {
		t.Fatalf("turn-2 status = %d, want 202", status)
	}

	srv.sessions.mu.Lock()
	ms := srv.sessions.sessions[sess.SessionID]
	srv.sessions.mu.Unlock()
	replay, sub, _, err := ms.hub.Subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	ms.hub.Unsubscribe(sub)
	sawReal2 := false
	for _, ev := range replay {
		if strings.Contains(string(ev.Payload), "STALE_TURN_1_LEAK") {
			t.Fatalf("delayed prior-turn event leaked into successor turn: %+v", ev)
		}
		if strings.Contains(string(ev.Payload), "REAL_TURN_2") {
			sawReal2 = true
		}
	}
	if !sawReal2 {
		t.Fatalf("turn-2 real event was lost; replay=%+v", replay)
	}
}

func TestApprovalDeadlineCheckedInResolveAndCausalOrdering(t *testing.T) {
	const origin = "http://localhost:3000"
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	apprDone := make(chan error, 1)
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, _ TurnStartRequest, cb SessionCallbacks) (string, error) {
			go func() {
				_, err := cb.RequestApproval(context.Background(), ApprovalRequest{
					TurnID: "rt_appr_deadline",
					Kind:   ApprovalKindCommand,
					Title:  "Check deadline",
				})
				apprDone <- err
			}()
			return "rt_appr_deadline", nil
		}
		return h, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins:  []string{origin},
		Runtimes:        []Runtime{rt},
		PairingCode:     "CHB-APPR-DEADLINE-CODE",
		ApprovalTimeout: 10 * time.Second, // long wall timer; we advance fake clock past deadline!
		Now:             clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-APPR-DEADLINE-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	tr := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{"prompt": "ask"})
	tr.Body.Close()

	// Wait until approval.requested is published.
	var approvalID string
	var reqSeq uint64
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && approvalID == "" {
		srv.sessions.mu.Lock()
		ms := srv.sessions.sessions[sess.SessionID]
		srv.sessions.mu.Unlock()
		replay, sub, _, _ := ms.hub.Subscribe(0)
		ms.hub.Unsubscribe(sub)
		for _, ev := range replay {
			if ev.Type == EventApprovalRequested {
				var p struct {
					ApprovalID string `json:"approvalId"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				approvalID = p.ApprovalID
				reqSeq = ev.Seq
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatal("timed out waiting for approval.requested")
	}

	// Advance clock past pending.deadline BEFORE wall timer fires: ResolveApproval
	// MUST check now.Before(pending.deadline) under sess.mu and reject with 404!
	nowMu.Lock()
	curNow = curNow.Add(15 * time.Second)
	nowMu.Unlock()

	lateResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/approvals/"+approvalID, origin, token, map[string]string{
		"decision": "approve",
	})
	lateResp.Body.Close()
	if lateResp.StatusCode != http.StatusNotFound {
		t.Fatalf("late ResolveApproval past deadline status = %d, want 404", lateResp.StatusCode)
	}
	if err := <-apprDone; !errors.Is(err, ErrApprovalTimeout) {
		t.Fatalf("expected ErrApprovalTimeout delivered to runtime, got %v", err)
	}

	// Verify causal ordering: approval.requested seq < approval.resolved seq!
	srv.sessions.mu.Lock()
	ms := srv.sessions.sessions[sess.SessionID]
	srv.sessions.mu.Unlock()
	replay, sub, _, _ := ms.hub.Subscribe(0)
	ms.hub.Unsubscribe(sub)
	var resSeq uint64
	for _, ev := range replay {
		if ev.Type == EventApprovalResolved {
			resSeq = ev.Seq
		}
	}
	if resSeq == 0 || reqSeq >= resSeq {
		t.Fatalf("expected approval.requested(seq=%d) strictly before approval.resolved(seq=%d)", reqSeq, resSeq)
	}
}

func TestMalformedQueryStringAndEventHubByteCaps(t *testing.T) {
	const origin = "http://localhost:3000"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-BAD-QUERY-TEST-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-BAD-QUERY-TEST-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	// Malformed percent-encoding in query string MUST return 400 (never silently fallback to afterSeq=0).
	badQ := doBridgeRequest(t, ts.Client(), http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=%ZZ", origin, token, nil)
	badQ.Body.Close()
	if badQ.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed query status = %d, want 400", badQ.StatusCode)
	}

	// Single event exceeding maxBytes (2 MiB) is truncated rather than blowing the ring budget.
	hub := NewEventHub(16)
	huge := mustMarshalPayload(map[string]string{"delta": strings.Repeat("H", (2<<20)+1024)})
	ev, ok := hub.Publish(BridgeEvent{Type: EventMessageDelta, Payload: huge})
	if !ok || !strings.Contains(string(ev.Payload), `"truncated":true`) {
		t.Fatalf("expected oversized single event truncated, got (%+v, %v)", ev, ok)
	}

	// Per-subscriber retained byte budget (2 MiB) disconnects slow unread subscribers.
	_, sub, _, err := hub.Subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	chunk := mustMarshalPayload(map[string]string{"delta": strings.Repeat("C", 600*1024)})
	for i := 0; i < 5; i++ {
		hub.Publish(BridgeEvent{Type: EventMessageDelta, Payload: chunk})
	}
	if hub.SubscriberCount() != 0 {
		t.Fatalf("expected slow subscriber exceeding 2 MiB byte budget to be disconnected, count=%d", hub.SubscriberCount())
	}
	// Drain channel until closed.
	for range sub.ch {
	}
}

func TestCloseAllJoinsInFlightStartSessionCleanup(t *testing.T) {
	const origin = "http://localhost:3000"
	inStart := make(chan string, 1)
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStartCtx = func(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		inStart <- req.WorkspaceDir
		<-ctx.Done()
		// Return a handle even after shutdown cancel to ensure CloseAll joins
		// the unpublished handle Close() and temp dir removal before returning.
		time.Sleep(30 * time.Millisecond)
		return &fakeSessionHandle{sessionID: req.SessionID, cb: cb}, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-CLOSEALL-JOIN-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := pairTestBridge(t, ts, origin, "CHB-CLOSEALL-JOIN-CODE")

	doneCreate := make(chan struct{})
	go func() {
		defer close(doneCreate)
		resp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
			"adapter": "fake",
			"action":  "query_assist",
			"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
		})
		resp.Body.Close()
	}()

	ephemeralDir := <-inStart

	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Close(closeCtx)

	// Immediately upon Close returning, the in-flight startup MUST already be joined and cleaned up!
	if rt.closedCount() != 1 {
		t.Fatalf("CloseAll returned before in-flight StartSession handle was closed (closedCount=%d)", rt.closedCount())
	}
	if _, statErr := os.Stat(ephemeralDir); !os.IsNotExist(statErr) {
		t.Fatalf("CloseAll returned before ephemeral dir %q was removed: %v", ephemeralDir, statErr)
	}
	<-doneCreate
}
