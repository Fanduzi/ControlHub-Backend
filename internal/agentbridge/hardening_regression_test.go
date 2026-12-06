package agentbridge

import (
	"bufio"
	"context"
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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
		mcpURL = "https://private-mcp.controlhub.internal:8443"
	)

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			const rtTurnID = "runtime_secret_turn_999"
			pubID := turnReq.TurnID
			cb.Emit(BridgeEvent{
				Type:    EventTurnStarted,
				TurnID:  pubID,
				Payload: json.RawMessage(`{"turnId":"` + rtTurnID + `"}`),
			})
			// Split BOTH PersonalToken and CONTROLHUB_MCP_URL across chunks with multi-byte UTF-8.
			cb.Emit(BridgeEvent{
				Type:    EventReasoningDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": "思考中: " + secret[:11]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventReasoningDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": secret[11:] + " url=" + mcpURL[:15]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventReasoningDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": mcpURL[15:] + " 完成"}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": "前缀结果 " + secret[:10]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": secret[10:25]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": secret[25:] + " " + mcpURL[:20]}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventMessageDelta,
				TurnID:  pubID,
				Payload: mustMarshalPayload(map[string]string{"delta": mcpURL[20:] + " 结尾✅"}),
			})
			cb.Emit(BridgeEvent{
				Type:    EventTurnCompleted,
				TurnID:  pubID,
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
		MCPConfig:      pinnedTestMCPConfig(t, mcpURL, secret),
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
		if strings.Contains(f.Data, secret) || strings.Contains(f.Data, mcpURL) {
			t.Fatalf("SSE frame %s leaked secret or MCP URL: %s", f.Event, f.Data)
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
	if got := reasoningText.String(); got != "思考中: [REDACTED] url=[REDACTED] 完成" {
		t.Fatalf("redacted reasoning = %q, want %q", got, "思考中: [REDACTED] url=[REDACTED] 完成")
	}
	if got := msgText.String(); got != "前缀结果 [REDACTED] [REDACTED] 结尾✅" {
		t.Fatalf("redacted message = %q, want %q", got, "前缀结果 [REDACTED] [REDACTED] 结尾✅")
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
		MCPConfig:      pinnedTestMCPConfig(t, "https://controlhub.internal", "chmp_action_scope_verify"),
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
				cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: turnReq.TurnID, Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `"}`)})
				cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: turnReq.TurnID, Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `","stopReason":"end_turn"}`)})
				return "rt_turn_1", nil
			}
			// Simulate turn-2 still in-flight while delayed events from ANY foreign/prior
			// runtime turn ID arrive! None may bind activeRuntimeTurnID.
			close(turn2Ready)
			<-turn2Release
			cb.Emit(BridgeEvent{Type: EventTurnStarted, TurnID: turnReq.TurnID, Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `"}`)})
			cb.Emit(BridgeEvent{Type: EventMessageDelta, TurnID: turnReq.TurnID, Payload: json.RawMessage(`{"delta":"REAL_TURN_2"}`)})
			cb.Emit(BridgeEvent{Type: EventTurnCompleted, TurnID: turnReq.TurnID, Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `","stopReason":"end_turn"}`)})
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

	// Inject delayed events from BOTH prior rt_turn_1 AND an unseen ancient rt_turn_ancient
	// (proving zero 256-window limit: no incoming event can ever claim activeRuntimeTurnID).
	emitFn(BridgeEvent{Type: EventMessageDelta, TurnID: "rt_turn_1", Payload: json.RawMessage(`{"delta":"STALE_TURN_1_LEAK"}`)})
	emitFn(BridgeEvent{Type: EventMessageDelta, TurnID: "rt_turn_ancient_999", Payload: json.RawMessage(`{"delta":"STALE_TURN_1_LEAK"}`)})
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
		h.onStartTurn = func(_ context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			go func() {
				_, err := cb.RequestApproval(context.Background(), ApprovalRequest{
					TurnID: turnReq.TurnID,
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

	// Per-subscriber retained byte budget (2 MiB) marks slow unread subscriber
	// evicted and closes stopCh immediately WITHOUT freeing its subscriber slot
	// until the SSE handler calls Unsubscribe!
	_, sub, _, err := hub.Subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	chunk := mustMarshalPayload(map[string]string{"delta": strings.Repeat("C", 600*1024)})
	for i := 0; i < 5; i++ {
		hub.Publish(BridgeEvent{Type: EventMessageDelta, Payload: chunk})
	}
	if !sub.evicted.Load() {
		t.Fatal("expected slow subscriber exceeding 2 MiB byte budget to be marked evicted")
	}
	select {
	case <-sub.stopCh:
	default:
		t.Fatal("expected evicted subscriber stopCh to be closed immediately")
	}
	if hub.SubscriberCount() != 1 {
		t.Fatalf("expected evicted subscriber slot to stay reserved until Unsubscribe, count=%d", hub.SubscriberCount())
	}
	hub.Unsubscribe(sub)
	if hub.SubscriberCount() != 0 {
		t.Fatalf("expected Unsubscribe to free evicted subscriber slot, count=%d", hub.SubscriberCount())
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

func TestSessionManagerCloseAllDirectJoinsInFlightStartupsAndInProgressCloses(t *testing.T) {
	startEntered := make(chan string, 1)
	closeEntered := make(chan struct{}, 1)
	releaseClose := make(chan struct{})
	var closeFinished sync.WaitGroup
	closeFinished.Add(1)

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	var callNum int
	var callMu sync.Mutex
	rt.onStartCtx = func(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		callMu.Lock()
		callNum++
		n := callNum
		callMu.Unlock()
		if n == 1 {
			h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
			h.onClose = func(_ context.Context) error {
				closeEntered <- struct{}{}
				<-releaseClose
				closeFinished.Done()
				return nil
			}
			return h, nil
		}
		// Session #2 stays in-flight until CloseAll cancels managerCtx.
		startEntered <- req.WorkspaceDir
		<-ctx.Done()
		time.Sleep(40 * time.Millisecond)
		return &fakeSessionHandle{sessionID: req.SessionID, cb: cb}, nil
	}

	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:           []Runtime{rt},
		MaxSessionsPerAuth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Create session #1 (published).
	s1, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_direct",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("CreateSession #1: %v", err)
	}

	// 2. Start deleting session #1 (blocks inside handle.Close -> closingTotal=1, quota still held!).
	delDone := make(chan error, 1)
	go func() {
		delDone <- mgr.DeleteSession(context.Background(), "auth_direct", s1.SessionID)
	}()
	<-closeEntered

	// Verify quota is STILL held while session #1 is closing! (MaxSessionsPerAuth=2: s1 closing + s2 in-flight = 2 -> s3 MUST get ErrSessionLimitReached.)
	start2Done := make(chan error, 1)
	go func() {
		_, sErr := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_direct",
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		start2Done <- sErr
	}()
	s2Dir := <-startEntered

	if _, limErr := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_direct",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	}); !errors.Is(limErr, ErrSessionLimitReached) {
		t.Fatalf("expected quota held during closing + in-flight startup (ErrSessionLimitReached), got %v", limErr)
	}

	// 3. Call SessionManager.CloseAll DIRECTLY (not Server.Close): MUST wait for
	//    BOTH s1's in-progress handle.Close AND s2's in-flight startup cleanup!
	closeAllDone := make(chan struct{})
	go func() {
		defer close(closeAllDone)
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		mgr.CloseAll(closeCtx, "direct_shutdown")
	}()

	// CloseAll MUST NOT return while s1's handle.Close is still blocked!
	select {
	case <-closeAllDone:
		t.Fatal("SessionManager.CloseAll returned before in-progress DeleteSession finished handle.Close")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseClose)
	select {
	case <-closeAllDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SessionManager.CloseAll timed out after releasing close")
	}

	// Immediately upon CloseAll returning, BOTH handles must be closed and s2's ephemeral dir removed!
	if rt.closedCount() != 2 {
		t.Fatalf("expected both handles closed before CloseAll returned, got closedCount=%d", rt.closedCount())
	}
	if _, statErr := os.Stat(s2Dir); !os.IsNotExist(statErr) {
		t.Fatalf("s2 ephemeral dir %q not removed before CloseAll returned: %v", s2Dir, statErr)
	}
	if err := <-delDone; err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	<-start2Done
}

func TestResolveApprovalRejectsSynchronouslyExpiredAuthInsideLock(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	auth, err := NewAuthManager(AuthConfig{
		PairingCode:    "CHB-SYNC-AUTH-APPR-CODE",
		SessionTTL:     1 * time.Hour,
		SessionIdleTTL: 30 * time.Second,
		Now:            clock,
		// Deliberately suppress async expiry timers so authCtx is NOT canceled yet;
		// ResolveApproval MUST still reject synchronously via auth.IsValid inside sess.mu!
		afterFunc: func(time.Duration, func()) func() { return func() {} },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, authID, err := auth.Pair("CHB-SYNC-AUTH-APPR-CODE")
	if err != nil {
		t.Fatal(err)
	}

	apprStarted := make(chan struct{}, 1)
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			go func() {
				apprStarted <- struct{}{}
				_, _ = cb.RequestApproval(context.Background(), ApprovalRequest{
					TurnID: turnReq.TurnID,
					Kind:   ApprovalKindCommand,
					Title:  "Run check",
				})
			}()
			return turnReq.TurnID, nil
		}
		return h, nil
	}

	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:        []Runtime{rt},
		ApprovalTimeout: 5 * time.Minute,
		Now:             clock,
		isAuthValid:     auth.IsValid,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: authID,
		AuthCtx:       auth.sessionContext(authID),
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.StartTurn(context.Background(), authID, sessInfo.SessionID, TurnStartRequest{Prompt: "ask"}); err != nil {
		t.Fatal(err)
	}
	<-apprStarted

	var approvalID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && approvalID == "" {
		mgr.mu.Lock()
		ms := mgr.sessions[sessInfo.SessionID]
		mgr.mu.Unlock()
		replay, sub, _, _ := ms.hub.Subscribe(0)
		ms.hub.Unsubscribe(sub)
		for _, ev := range replay {
			if ev.Type == EventApprovalRequested {
				var p struct {
					ApprovalID string `json:"approvalId"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				approvalID = p.ApprovalID
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatal("timed out waiting for approval.requested")
	}

	// Advance clock past auth idle TTL (30s) while approval deadline (5m) is still open
	// and async timer has NOT fired (authCtx.Err() == nil).
	nowMu.Lock()
	curNow = curNow.Add(45 * time.Second)
	nowMu.Unlock()

	if _, err := mgr.ResolveApproval(authID, sessInfo.SessionID, approvalID, ApprovalDecision{Decision: ApprovalApprove}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveApproval with synchronously expired auth = %v, want ErrUnauthorized", err)
	}
}

func TestMCPBinarySHA256PinAndProbeTimeoutKillsStdoutHolderAndWindowsSibling(t *testing.T) {
	// 1. Windows sibling executable candidates check .exe first.
	winCands := siblingExecutableCandidates("windows", "controlhub-mcp")
	if len(winCands) < 2 || winCands[0] != "controlhub-mcp.exe" {
		t.Fatalf("windows sibling candidates = %v, want controlhub-mcp.exe first", winCands)
	}
	unixCands := siblingExecutableCandidates("linux", "controlhub-mcp")
	if len(unixCands) != 1 || unixCands[0] != "controlhub-mcp" {
		t.Fatalf("linux sibling candidates = %v, want [controlhub-mcp]", unixCands)
	}

	// 2. Codex StartSession fails closed if pinned controlhub-mcp changes on disk after ResolveMCPConfig.
	wsDir := canonicalTempDir(t)
	mcpCfg := pinnedTestMCPConfig(t, "https://controlhub.internal", "chmp_codex_pin_check")
	if err := os.WriteFile(mcpCfg.Command, []byte("#!/bin/sh\necho replaced\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	codexRT := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=1"},
	})
	if h, err := codexRT.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_codex_tampered_mcp",
		WorkspaceDir:          wsDir,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: "Read-only",
		MCPConfig:             mcpCfg,
	}, CallbackFuncs{}); err == nil {
		_ = h.Close(context.Background())
		t.Fatal("expected Codex StartSession to fail closed when controlhub-mcp binary SHA-256 changed on disk")
	}

	// 3. Capability probe MUST NOT hang past timeout when probed binary spawns a
	//    background descendant inheriting stdout!
	if runtime.GOOS != "windows" {
		prevTimeout := mcpCapabilityProbeTimeout
		mcpCapabilityProbeTimeout = 300 * time.Millisecond
		t.Cleanup(func() { mcpCapabilityProbeTimeout = prevTimeout })

		hangScript := filepath.Join(t.TempDir(), "controlhub-mcp-hang")
		scriptBody := "#!/bin/sh\nsleep 30 &\necho '{\"supportsAllowedTools\":true,\"supportsEnvVarFlags\":true}'\nexit 0\n"
		if err := os.WriteFile(hangScript, []byte(scriptBody), 0o755); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, ok, _ := ResolveMCPConfigWithEnv(hangScript, "https://controlhub.internal", "chmp_probe_timeout_test", false)
		elapsed := time.Since(start)
		if ok {
			t.Fatal("expected capability probe with stdout-holding descendant to fail closed on timeout")
		}
		if elapsed > 2500*time.Millisecond {
			t.Fatalf("capability probe hung past bounded timeout: elapsed=%s", elapsed)
		}
	}
}

func TestHTTP2TLSSSESurvivesPastWriteDeadlineAndEvictionStopsWithoutDrain(t *testing.T) {
	const origin = "https://console.example"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	var emitMu sync.Mutex
	var emitFn func(BridgeEvent)
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		emitMu.Lock()
		emitFn = cb.Emit
		emitMu.Unlock()
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			return turnReq.TurnID, nil
		}
		return h, nil
	}

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Runtimes:          []Runtime{rt},
		PairingCode:       "CHB-HTTP2-SSE-LIVE-CODE",
		KeepaliveInterval: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Short write deadline (< KeepaliveInterval) to prove cleared write deadlines
	// let idle HTTP/2 TLS SSE streams survive past sseWriteDeadline!
	srv.sseWriteDeadline = 120 * time.Millisecond
	defer srv.Close(context.Background())

	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	client := ts.Client()
	token := pairTestBridge(t, ts, origin, "CHB-HTTP2-SSE-LIVE-CODE")

	createResp := doBridgeRequest(t, client, http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess.SessionID+"/events?afterSeq=0", nil)
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("open HTTP/2 TLS SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 negotiated over TLS, got HTTP/%d.%d", sseResp.ProtoMajor, sseResp.ProtoMinor)
	}

	// Read initial session.ready frame.
	br := bufio.NewReader(sseResp.Body)
	readLine := func() string {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			t.Fatalf("SSE read failed after idle period: %v", rErr)
		}
		return line
	}
	// Consume session.ready event lines until blank line.
	for {
		if strings.TrimSpace(readLine()) == "" {
			break
		}
	}

	// Remain idle LONGER than sseWriteDeadline (120ms) and wait for a keepalive + live event!
	sawKeepalive := false
	for !sawKeepalive {
		line := readLine()
		if strings.HasPrefix(line, ": keepalive") {
			sawKeepalive = true
		}
	}

	// Start a turn and emit a live message.delta + turn.completed, then delete session
	// and verify we receive through the terminal session.closed event over HTTP/2!
	tr := doBridgeRequest(t, client, http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/turns", origin, token, map[string]any{"prompt": "h2-live"})
	var turnBody struct {
		TurnID string `json:"turnId"`
	}
	_ = json.NewDecoder(tr.Body).Decode(&turnBody)
	tr.Body.Close()

	emitMu.Lock()
	ef := emitFn
	emitMu.Unlock()
	ef(BridgeEvent{Type: EventMessageDelta, TurnID: turnBody.TurnID, Payload: json.RawMessage(`{"delta":"H2_ALIVE_OK"}`)})
	ef(BridgeEvent{Type: EventTurnCompleted, TurnID: turnBody.TurnID, Payload: json.RawMessage(`{"turnId":"` + turnBody.TurnID + `","stopReason":"end_turn"}`)})

	delResp := doBridgeRequest(t, client, http.MethodDelete, ts.URL+"/v1/sessions/"+sess.SessionID, origin, token, nil)
	delResp.Body.Close()

	restBytes, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read remaining HTTP/2 SSE stream: %v", err)
	}
	rest := string(restBytes)
	if !strings.Contains(rest, "H2_ALIVE_OK") || !strings.Contains(rest, "event: session.closed") {
		t.Fatalf("expected live delta and terminal session.closed over HTTP/2 SSE, got:\n%s", rest)
	}

	// Verify slow-subscriber eviction stops the SSE handler immediately WITHOUT
	// draining stale queued events (using a fresh session).
	create2 := doBridgeRequest(t, client, http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess2 SessionInfo
	_ = json.NewDecoder(create2.Body).Decode(&sess2)
	create2.Body.Close()

	srv.sessions.mu.Lock()
	ms2 := srv.sessions.sessions[sess2.SessionID]
	srv.sessions.mu.Unlock()

	evictCtx, cancelEvict := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelEvict()
	evictReq, _ := http.NewRequestWithContext(evictCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sess2.SessionID+"/events?afterSeq=0", nil)
	evictReq.Header.Set("Origin", origin)
	evictReq.Header.Set("Authorization", "Bearer "+token)
	evictResp, err := client.Do(evictReq)
	if err != nil {
		t.Fatalf("open eviction SSE: %v", err)
	}
	defer evictResp.Body.Close()

	// Wait until subscriber is attached, then flood > 2 MiB to trigger byte-budget eviction.
	waitAttach := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitAttach) && ms2.hub.SubscriberCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	bigChunk := mustMarshalPayload(map[string]string{"delta": strings.Repeat("E", 600*1024)})
	for i := 0; i < 6; i++ {
		ms2.hub.Publish(BridgeEvent{Type: EventMessageDelta, SessionID: sess2.SessionID, Payload: bigChunk})
	}
	// Stream MUST terminate promptly on eviction (EOF) WITHOUT delivering all 6 flooded chunks.
	evictBody, readErr := io.ReadAll(evictResp.Body)
	if readErr != nil {
		t.Fatalf("read evicted SSE stream: %v", readErr)
	}
	if strings.Count(string(evictBody), "event: message.delta") >= 6 {
		t.Fatalf("evicted SSE stream drained entire stale backlog (%d events)", strings.Count(string(evictBody), "event: message.delta"))
	}
}

func TestStalledHTTP1PostEarlyRejectAndCancelDoNotHang(t *testing.T) {
	const origin = "http://localhost:3000"
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins: []string{origin},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-STALLED-HTTP1-CODE",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.postReadDeadline = 150 * time.Millisecond
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	token := pairTestBridge(t, ts, origin, "CHB-STALLED-HTTP1-CODE")

	createResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, token, map[string]any{
		"adapter": "fake",
		"action":  "query_assist",
		"context": map[string]any{"schema": ContextSchemaV1, "kind": "query_error"},
	})
	var sess SessionInfo
	_ = json.NewDecoder(createResp.Body).Decode(&sess)
	createResp.Body.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")

	// 1. Stalled HTTP/1 POST hitting early 401 rejection (never sends the promised 100KB body).
	//    Must reply 401 with Connection: close immediately without post-handler drain stall!
	conn1, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn1.Close()
	_, _ = io.WriteString(conn1,
		"POST /v1/sessions HTTP/1.1\r\n"+
			"Host: "+addr+"\r\n"+
			"Origin: "+origin+"\r\n"+
			"Authorization: Bearer invalid-token\r\n"+
			"Content-Type: application/json\r\n"+
			"Content-Length: 100000\r\n\r\n")
	_ = conn1.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp1, err := http.ReadResponse(bufio.NewReader(conn1), nil)
	if err != nil {
		t.Fatalf("read 401 response on stalled POST: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnauthorized || !resp1.Close {
		t.Fatalf("stalled 401 = status %d Close=%v, want 401 Close=true (Connection: close)", resp1.StatusCode, resp1.Close)
	}

	// 2. Oversized POST body (> 4096 bytes) on /cancel returns 413 payload_too_large.
	bigCancelReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions/"+sess.SessionID+"/cancel", strings.NewReader(strings.Repeat("x", MaxPairBodyBytes+64)))
	bigCancelReq.Header.Set("Origin", origin)
	bigCancelReq.Header.Set("Authorization", "Bearer "+token)
	bigCancelResp, err := ts.Client().Do(bigCancelReq)
	if err != nil {
		t.Fatalf("oversized /cancel: %v", err)
	}
	bigCancelResp.Body.Close()
	if bigCancelResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized /cancel status = %d, want 413", bigCancelResp.StatusCode)
	}

	// 3. Stalled HTTP/1 POST body on /cancel (Content-Length: 500, body never sent)
	//    MUST time out at postReadDeadline (150ms) and return 400 with Connection: close!
	conn2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	startCancel := time.Now()
	_, _ = io.WriteString(conn2,
		"POST /v1/sessions/"+sess.SessionID+"/cancel HTTP/1.1\r\n"+
			"Host: "+addr+"\r\n"+
			"Origin: "+origin+"\r\n"+
			"Authorization: Bearer "+token+"\r\n"+
			"Content-Length: 500\r\n\r\n")
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp2, err := http.ReadResponse(bufio.NewReader(conn2), nil)
	if err != nil {
		t.Fatalf("read /cancel timeout response: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest || !resp2.Close {
		t.Fatalf("stalled /cancel = status %d Close=%v, want 400 Close=true (Connection: close)", resp2.StatusCode, resp2.Close)
	}
	if time.Since(startCancel) > 1500*time.Millisecond {
		t.Fatalf("stalled /cancel took too long: %s", time.Since(startCancel))
	}

	// 3b. Stalled HTTP/1 POST hitting ServeMux path-normalization redirect (POST //v1/pair)
	//     with unread 100KB body MUST set Connection: close via postResponseGuard and never stall!
	conn3, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn3.Close()
	_, _ = io.WriteString(conn3,
		"POST //v1/pair HTTP/1.1\r\n"+
			"Host: "+addr+"\r\n"+
			"Origin: "+origin+"\r\n"+
			"Content-Type: application/json\r\n"+
			"Content-Length: 100000\r\n\r\n")
	_ = conn3.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp3, err := http.ReadResponse(bufio.NewReader(conn3), nil)
	if err != nil {
		t.Fatalf("read ServeMux redirect response on stalled POST //v1/pair: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode < 300 || resp3.StatusCode >= 400 || !resp3.Close {
		t.Fatalf("stalled POST //v1/pair = status %d Close=%v, want 3xx Close=true (Connection: close)", resp3.StatusCode, resp3.Close)
	}

	// 4. Server close completes promptly even while raw stalled TCP sockets were opened!
	closeDone := make(chan struct{})
	go func() {
		ts.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("httptest.Server.Close hung draining unread HTTP/1 POST body")
	}
}

func TestOverlappingMultiSecretStreamingAndStderrRedaction(t *testing.T) {
	// 1. Shorter secret is a prefix of longer secret: ["abc", "abcdef"] split across chunks.
	sr1 := newStreamRedactor(newSecretRedactor("abc", "abcdef"))
	var out1 strings.Builder
	out1.WriteString(sr1.Delta("s", "prefix abc"))
	out1.WriteString(sr1.Delta("s", "def suffix"))
	out1.WriteString(sr1.Flush("s"))
	if got := out1.String(); got != "prefix [REDACTED] suffix" {
		t.Fatalf("overlapping prefix secrets leaked: got %q, want %q", got, "prefix [REDACTED] suffix")
	}

	// 2. Token + MCP URL containing token + trailing suffix split across chunks.
	sr2 := newStreamRedactor(newSecretRedactor("secret-tok", "http://127.0.0.1:8080/mcp?t=secret-tok-extra"))
	var out2 strings.Builder
	out2.WriteString(sr2.Delta("s", "url=http://127.0.0.1:8080/mcp?t=secret-tok"))
	out2.WriteString(sr2.Delta("s", "-extra ok"))
	out2.WriteString(sr2.Flush("s"))
	if got := out2.String(); got != "url=[REDACTED] ok" {
		t.Fatalf("overlapping URL+token secrets leaked: got %q, want %q", got, "url=[REDACTED] ok")
	}

	// 3. Internal overlap: shorter secret at pos 0 overlaps longer secret starting at pos 1.
	//    The full transitive union span MUST be redacted as a single "[REDACTED]" with zero leaked bytes.
	sr3 := newStreamRedactor(newSecretRedactor("abc", "bcdef"))
	var out3 strings.Builder
	out3.WriteString(sr3.Delta("s", "xabcd"))
	out3.WriteString(sr3.Delta("s", "efy"))
	out3.WriteString(sr3.Flush("s"))
	if got := out3.String(); got != "x[REDACTED]y" {
		t.Fatalf("internally overlapping secrets leaked: got %q, want %q", got, "x[REDACTED]y")
	}

	// 4. Same prefix-overlapping secrets split across stderr redactedTailBuffer Writes.
	tailBuf := newRedactedTailBuffer(256, newSecretRedactor("abc", "abcdef"))
	_, _ = tailBuf.Write([]byte("stderr prefix abc"))
	_, _ = tailBuf.Write([]byte("def suffix\n"))
	if got := tailBuf.String(); got != "stderr prefix [REDACTED] suffix\n" {
		t.Fatalf("redactedTailBuffer leaked overlapping secret: got %q, want %q", got, "stderr prefix [REDACTED] suffix\n")
	}
}

func TestWindowsPATHEXTExecutableResolution(t *testing.T) {
	dir := t.TempDir()
	exePath := filepath.Join(dir, "controlhub-mcp.exe")
	if err := os.WriteFile(exePath, []byte("fake-pe"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseNoExt := filepath.Join(dir, "controlhub-mcp")
	resolved, ok := resolveWindowsPATHEXT(baseNoExt, ".COM;.EXE;.BAT;.CMD", os.Stat)
	if !ok || resolved != exePath {
		t.Fatalf("resolveWindowsPATHEXT(%q) = (%q, %v), want (%q, true)", baseNoExt, resolved, ok, exePath)
	}

	// Directory named controlhub-mcp.exe MUST NOT match as a regular file!
	dirFake := filepath.Join(t.TempDir(), "tool.exe")
	if err := os.Mkdir(dirFake, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := resolveWindowsPATHEXT(strings.TrimSuffix(dirFake, ".exe"), ".EXE", os.Stat); ok {
		t.Fatalf("expected directory rejected by resolveWindowsPATHEXT, got %q", got)
	}
}

func TestApprovalResolvedStrictlyPrecedesFastTurnCompleted(t *testing.T) {
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(_ context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			go func() {
				_, _ = cb.RequestApproval(context.Background(), ApprovalRequest{
					TurnID: turnReq.TurnID,
					Kind:   ApprovalKindCommand,
					Title:  "Fast turn check",
				})
				// Immediately emit turn.completed the instant RequestApproval returns!
				cb.Emit(BridgeEvent{
					Type:    EventTurnCompleted,
					TurnID:  turnReq.TurnID,
					Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `","stopReason":"end_turn"}`),
				})
			}()
			return turnReq.TurnID, nil
		}
		return h, nil
	}

	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:        []Runtime{rt},
		EventBufferSize: 512,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_order",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr.mu.Lock()
	ms := mgr.sessions[sessInfo.SessionID]
	mgr.mu.Unlock()

	for iter := 0; iter < 20; iter++ {
		turnID, err := mgr.StartTurn(context.Background(), "auth_order", sessInfo.SessionID, TurnStartRequest{Prompt: "fast"})
		if err != nil {
			t.Fatalf("iter %d StartTurn: %v", iter, err)
		}

		// Wait for approval.requested for this turn.
		var apprID string
		waitDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitDeadline) && apprID == "" {
			replay, sub, _, _ := ms.hub.Subscribe(0)
			ms.hub.Unsubscribe(sub)
			for _, ev := range replay {
				if ev.Type == EventApprovalRequested && ev.TurnID == turnID {
					var p struct {
						ApprovalID string `json:"approvalId"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					apprID = p.ApprovalID
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		if apprID == "" {
			t.Fatalf("iter %d timed out waiting for approval.requested", iter)
		}

		if _, err := mgr.ResolveApproval("auth_order", sessInfo.SessionID, apprID, ApprovalDecision{Decision: ApprovalApprove}); err != nil {
			t.Fatalf("iter %d ResolveApproval: %v", iter, err)
		}

		// Wait for turn.completed for this turn and assert resolvedSeq < completedSeq!
		var resolvedSeq, completedSeq uint64
		waitDeadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(waitDeadline) && completedSeq == 0 {
			replay, sub, _, _ := ms.hub.Subscribe(0)
			ms.hub.Unsubscribe(sub)
			for _, ev := range replay {
				if ev.TurnID != turnID {
					continue
				}
				if ev.Type == EventApprovalResolved {
					resolvedSeq = ev.Seq
				}
				if ev.Type == EventTurnCompleted {
					completedSeq = ev.Seq
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		if resolvedSeq == 0 || completedSeq == 0 || resolvedSeq >= completedSeq {
			t.Fatalf("iter %d causal ordering violated: approval.resolved(seq=%d) must strictly precede turn.completed(seq=%d)", iter, resolvedSeq, completedSeq)
		}
	}
}

func TestStaleStartFailureCannotCancelSuccessorTurn(t *testing.T) {
	turn1Entered := make(chan struct{})
	turn1Release := make(chan struct{})
	var canceledMu sync.Mutex
	var canceledIDs []string

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(ctx context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			if turnReq.Prompt == "turn-1-stale" {
				// Complete turn 1 immediately so a successor turn 2 can start, while
				// turn 1's StartTurn goroutine is still stalled before returning an error!
				cb.Emit(BridgeEvent{
					Type:    EventTurnCompleted,
					TurnID:  turnReq.TurnID,
					Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `","stopReason":"end_turn"}`),
				})
				close(turn1Entered)
				<-turn1Release
				return "", context.Canceled
			}
			return "rt_successor_turn_2", nil
		}
		h.onCancelTurn = func(_ context.Context, turnID string, _ SessionCallbacks) error {
			canceledMu.Lock()
			canceledIDs = append(canceledIDs, turnID)
			canceledMu.Unlock()
			return nil
		}
		return h, nil
	}

	mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_gen",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	turn1Done := make(chan error, 1)
	go func() {
		_, err := mgr.StartTurn(ctx1, "auth_gen", sessInfo.SessionID, TurnStartRequest{Prompt: "turn-1-stale"})
		turn1Done <- err
	}()
	<-turn1Entered

	// Turn 2 starts and binds rt_successor_turn_2!
	if _, err := mgr.StartTurn(context.Background(), "auth_gen", sessInfo.SessionID, TurnStartRequest{Prompt: "turn-2-active"}); err != nil {
		t.Fatalf("turn-2 StartTurn: %v", err)
	}

	// Now turn 1 fails with canceled ctx: it MUST NOT read or cancel rt_successor_turn_2!
	cancel1()
	close(turn1Release)
	<-turn1Done

	canceledMu.Lock()
	gotCanceled := append([]string(nil), canceledIDs...)
	canceledMu.Unlock()
	for _, id := range gotCanceled {
		if id == "rt_successor_turn_2" {
			t.Fatalf("stale turn-1 cleanup interrupted successor turn %q!", id)
		}
	}
}

func TestLateTurn1InterruptFailureDoesNotKillSuccessorTurn2(t *testing.T) {
	cancel1Entered := make(chan struct{})
	cancel1Release := make(chan struct{})
	turn1StartRelease := make(chan struct{})

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{sessionID: req.SessionID, cb: cb}
		h.onStartTurn = func(ctx context.Context, turnReq TurnStartRequest, cb SessionCallbacks) (string, error) {
			if turnReq.Prompt == "turn-1" {
				<-turn1StartRelease
				return "rt_turn_1", nil
			}
			// Turn 2 completes cleanly shortly after starting.
			go func() {
				time.Sleep(50 * time.Millisecond)
				cb.Emit(BridgeEvent{
					Type:    EventTurnCompleted,
					TurnID:  turnReq.TurnID,
					Payload: json.RawMessage(`{"turnId":"` + turnReq.TurnID + `","stopReason":"end_turn"}`),
				})
			}()
			return "rt_turn_2", nil
		}
		h.onCancelTurn = func(_ context.Context, turnID string, cb SessionCallbacks) error {
			if turnID == "rt_turn_1" {
				// Signal that turn 1's late interrupt RPC is in flight, then emit
				// turn 1's completion so turn 2 can start BEFORE this late interrupt
				// returns an error!
				close(cancel1Entered)
				<-cancel1Release
				return errors.New("late turn-1 interrupt error")
			}
			return nil
		}
		return h, nil
	}

	mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_late",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, sub, _, hub, err := mgr.SubscribeEvents("auth_late", sessInfo.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)

	// Start turn 1 with a context that cancels right before StartTurn finishes so
	// SessionManager enters its `needCancel` branch after StartTurn returns rt_turn_1.
	ctx1, cancel1 := context.WithCancel(context.Background())
	turn1Done := make(chan error, 1)
	go func() {
		_, err := mgr.StartTurn(ctx1, "auth_late", sessInfo.SessionID, TurnStartRequest{Prompt: "turn-1"})
		turn1Done <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel1()
	close(turn1StartRelease)

	// Wait until turn 1's late CancelTurn("rt_turn_1") is in flight.
	<-cancel1Entered

	// Turn 1 finishes cleanly on the runtime, clearing turnActive!
	mgr.mu.Lock()
	ms := mgr.sessions[sessInfo.SessionID]
	mgr.mu.Unlock()
	if ms == nil {
		t.Fatal("session disappeared before turn 2")
	}
	ms.emitFromRuntime(BridgeEvent{
		Type:    EventTurnCompleted,
		TurnID:  "rt_turn_1",
		Payload: json.RawMessage(`{"turnId":"rt_turn_1","stopReason":"end_turn"}`),
	})

	// Turn 2 starts cleanly on the SAME session!
	turn2PublicID, err := mgr.StartTurn(context.Background(), "auth_late", sessInfo.SessionID, TurnStartRequest{Prompt: "turn-2"})
	if err != nil {
		t.Fatalf("turn-2 StartTurn failed: %v", err)
	}

	// Now turn 1's late CancelTurn returns an error: it MUST NOT retire the
	// session now owned by turn 2!
	close(cancel1Release)
	<-turn1Done

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-sub.ch:
			if ev.Type == EventSessionClosed {
				t.Fatalf("late turn-1 interrupt error closed session while turn 2 was active: %s", string(ev.Payload))
			}
			if ev.Type == EventTurnCompleted && ev.TurnID == turn2PublicID {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for successor turn 2 to complete")
		}
	}
}

func TestWorkspaceRegistryAndCodexPreserveTrailingSpacePaths(t *testing.T) {
	parent := canonicalTempDir(t)
	dirPlain := filepath.Join(parent, "ws")
	dirSpace := filepath.Join(parent, "ws ")
	if err := os.Mkdir(dirPlain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirSpace, 0o755); err != nil {
		// Some filesystems (e.g. Windows NTFS) disallow trailing spaces in dir names.
		t.Skipf("filesystem does not support trailing-space directory names: %v", err)
	}

	reg, err := NewWorkspaceRegistry([]string{dirSpace})
	if err != nil {
		t.Fatalf("NewWorkspaceRegistry(%q): %v", dirSpace, err)
	}
	resolved, ephemeral, err := reg.Resolve("ws-1")
	if err != nil || ephemeral {
		t.Fatalf("Resolve(ws-1) = (%q, %v, %v)", resolved, ephemeral, err)
	}
	if resolved != dirSpace {
		t.Fatalf("Resolve(ws-1) trimmed trailing space: got %q, want %q", resolved, dirSpace)
	}
	if matchesCanonicalWorkspace(dirPlain, resolved) {
		t.Fatalf("matchesCanonicalWorkspace erroneously matched %q against %q", dirPlain, resolved)
	}
	if !matchesCanonicalWorkspace(dirSpace, resolved) {
		t.Fatalf("matchesCanonicalWorkspace rejected exact trailing-space dir %q", dirSpace)
	}
	if err := verifyCanonicalWorkspaceDir(resolved); err != nil {
		t.Fatalf("verifyCanonicalWorkspaceDir rejected exact trailing-space dir %q: %v", resolved, err)
	}
}

func TestStalledHTTP1NonPostBodiesDoNotHang(t *testing.T) {
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		PairingCode:    "CHB-NONPOST-STALL-1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.postReadDeadline = 150 * time.Millisecond
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "http://")

	cases := []struct {
		name       string
		rawReq     string
		wantStatus string
	}{
		{
			name: "get_untrusted_origin_stalled_body",
			rawReq: "GET /v1/health HTTP/1.1\r\n" +
				"Host: " + addr + "\r\n" +
				"Origin: http://evil.example\r\n" +
				"Content-Length: 100\r\n" +
				"\r\n",
			wantStatus: "403",
		},
		{
			name: "get_health_ok_with_unsolicited_stalled_body",
			rawReq: "GET /v1/health HTTP/1.1\r\n" +
				"Host: " + addr + "\r\n" +
				"Origin: http://localhost:3000\r\n" +
				"Content-Length: 100\r\n" +
				"\r\n",
			wantStatus: "200",
		},
		{
			name: "options_untrusted_origin_stalled_body",
			rawReq: "OPTIONS /v1/pair HTTP/1.1\r\n" +
				"Host: " + addr + "\r\n" +
				"Origin: http://evil.example\r\n" +
				"Access-Control-Request-Method: POST\r\n" +
				"Content-Length: 100\r\n" +
				"\r\n",
			wantStatus: "403",
		},
		{
			name: "options_valid_preflight_with_unsolicited_stalled_body",
			rawReq: "OPTIONS /v1/pair HTTP/1.1\r\n" +
				"Host: " + addr + "\r\n" +
				"Origin: http://localhost:3000\r\n" +
				"Access-Control-Request-Method: POST\r\n" +
				"Content-Length: 100\r\n" +
				"\r\n",
			wantStatus: "204",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := conn.Write([]byte(tc.rawReq)); err != nil {
				t.Fatalf("write raw req: %v", err)
			}
			// Do NOT write the 100 body bytes; server MUST respond immediately
			// with Connection: close and close the TCP socket without hanging!
			rawResp, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			respStr := string(rawResp)
			if !strings.Contains(respStr, "HTTP/1.1 "+tc.wantStatus) {
				t.Fatalf("%s: expected HTTP/1.1 %s, got:\n%s", tc.name, tc.wantStatus, respStr)
			}
			if !strings.Contains(strings.ToLower(respStr), "connection: close") {
				t.Fatalf("%s: expected Connection: close header, got:\n%s", tc.name, respStr)
			}
		})
	}
}

func TestListenAndServeInvalidTLSFailsBeforeBindingAndNeverCallsOnReady(t *testing.T) {
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		PairingCode:    "CHB-TLS-FAIL-BEFORE-BIND",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	dir := t.TempDir()
	badCert := filepath.Join(dir, "bad.crt")
	badKey := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(badCert, []byte("not-a-cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badKey, []byte("not-a-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	onReadyCalled := false
	err = srv.ListenAndServe(context.Background(), "127.0.0.1:0", badCert, badKey, func(string) {
		onReadyCalled = true
	})
	if err == nil {
		t.Fatal("expected ListenAndServe to fail on invalid TLS cert/key")
	}
	if onReadyCalled {
		t.Fatal("onReady MUST NOT be called when TLS certificate/key fails to load")
	}
}

func TestListenAndServeOptionsStarWithStalledBodyRejectedCleanly(t *testing.T) {
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		PairingCode:    "CHB-OPTIONS-STAR-1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.postReadDeadline = 150 * time.Millisecond

	srvCtx, stopSrv := context.WithCancel(context.Background())
	defer stopSrv()
	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe(srvCtx, "127.0.0.1:0", "", "", func(addr string) {
			readyCh <- addr
		})
	}()

	var boundAddr string
	select {
	case boundAddr = <-readyCh:
	case sErr := <-errCh:
		t.Fatalf("ListenAndServe failed prematurely: %v", sErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ListenAndServe")
	}
	defer func() {
		stopSrv()
		<-errCh
	}()

	conn, err := net.DialTimeout("tcp", boundAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", boundAddr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	// Send raw HTTP/1 OPTIONS * with a stalled 100-byte body and untrusted Origin;
	// DisableGeneralOptionsHandler: true must route it through securityMiddleware,
	// reject it with 403 + Connection: close, and close the socket without hanging!
	rawReq := "OPTIONS * HTTP/1.1\r\n" +
		"Host: " + boundAddr + "\r\n" +
		"Origin: http://evil.example\r\n" +
		"Content-Length: 100\r\n" +
		"\r\n"
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write OPTIONS *: %v", err)
	}
	rawResp, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read OPTIONS * response: %v", err)
	}
	respStr := string(rawResp)
	if !strings.Contains(respStr, "HTTP/1.1 403") {
		t.Fatalf("expected HTTP/1.1 403 for OPTIONS *, got:\n%s", respStr)
	}
	if !strings.Contains(strings.ToLower(respStr), "connection: close") {
		t.Fatalf("expected Connection: close for stalled OPTIONS *, got:\n%s", respStr)
	}
}

func TestCreateSessionCanceledBeforePublishClosesChildAndReleasesQuota(t *testing.T) {
	closedCh := make(chan struct{}, 1)
	reqCtx, cancelReq := context.WithCancel(context.Background())

	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	rt.onStart = func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
		h := &fakeSessionHandle{
			sessionID: req.SessionID,
			cb:        cb,
			onClose: func(context.Context) error {
				select {
				case closedCh <- struct{}{}:
				default:
				}
				return nil
			},
		}
		// Cancel caller ctx right as StartSession returns a healthy handle (before
		// SessionManager acquires the final publication lock!).
		if reqCtx.Err() == nil {
			cancelReq()
		}
		return h, nil
	}

	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:           []Runtime{rt},
		MaxSessionsPerAuth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "done")

	_, err = mgr.CreateSession(reqCtx, CreateSessionParams{
		AuthSessionID: "auth_pub_cancel",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when ctx canceled before publish, got %v", err)
	}

	// Child handle MUST have been closed cleanly.
	select {
	case <-closedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("unpublished handle.Close() was not called after pre-publish cancel")
	}

	// Quota slot (MaxSessionsPerAuth=1) MUST be free for a subsequent CreateSession!
	sess2, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_pub_cancel",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("quota slot leaked after pre-publish cancel: %v", err)
	}
	if sess2.SessionID == "" {
		t.Fatal("expected valid successor sessionId")
	}
}

func TestOrderedEventEmitterBoundsAndCriticalBypass(t *testing.T) {
	// Item 6a: Flooding a stalled sink with >4 MiB of streaming payloads MUST
	// cap queued streaming bytes strictly <= 4 MiB, drop excess streaming events,
	// and STILL deliver a subsequent critical turn.completed callback cleanly!
	t.Run("byte_cap_bounds_queued_streaming_bytes_while_critical_bypasses", func(t *testing.T) {
		var e orderedEventEmitter
		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})

		var mu sync.Mutex
		var delivered []string
		e.EnqueueCritical(func() {
			close(gateEntered)
			<-releaseGate
			mu.Lock()
			delivered = append(delivered, "gate")
			mu.Unlock()
		})
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for emitter gate")
		}

		const chunkSize = 512 * 1024 // 512 KiB each; 20 chunks = 10 MiB (> 4 MiB cap)
		admitted := 0
		dropped := 0
		for i := 0; i < 20; i++ {
			idx := i
			_, ok := e.EnqueueStreaming(chunkSize, func() {
				mu.Lock()
				delivered = append(delivered, fmt.Sprintf("stream_%d", idx))
				mu.Unlock()
			})
			if ok {
				admitted++
			} else {
				dropped++
			}
			e.mu.Lock()
			curBytes := e.streamingBytes
			curItems := e.streamingItems
			e.mu.Unlock()
			if curBytes > defaultOrderedEmitterMaxStreamingBytes {
				close(releaseGate)
				t.Fatalf("iter %d: queued streamingBytes=%d exceeded 4 MiB cap (%d)", i, curBytes, defaultOrderedEmitterMaxStreamingBytes)
			}
			if curItems > defaultOrderedEmitterMaxStreamingItems {
				close(releaseGate)
				t.Fatalf("iter %d: queued streamingItems=%d exceeded cap (%d)", i, curItems, defaultOrderedEmitterMaxStreamingItems)
			}
		}
		if admitted != 8 || dropped != 12 {
			close(releaseGate)
			t.Fatalf("expected 8 admitted (4 MiB) and 12 dropped, got admitted=%d dropped=%d", admitted, dropped)
		}

		// Critical terminal callback MUST bypass the full streaming cap!
		critDone := e.EnqueueCritical(func() {
			mu.Lock()
			delivered = append(delivered, "turn.completed")
			mu.Unlock()
		})

		close(releaseGate)
		select {
		case <-critDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for critical turn.completed callback")
		}
		e.WaitDrained()

		e.mu.Lock()
		finalBytes := e.streamingBytes
		finalItems := e.streamingItems
		finalDropped := e.droppedStreaming
		e.mu.Unlock()
		if finalBytes != 0 || finalItems != 0 || finalDropped != 12 {
			t.Fatalf("post-drain stats: bytes=%d items=%d dropped=%d, want 0/0/12", finalBytes, finalItems, finalDropped)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(delivered) != 1+admitted+1 || delivered[0] != "gate" || delivered[len(delivered)-1] != "turn.completed" {
			t.Fatalf("unexpected delivery sequence (len=%d): first=%q last=%q", len(delivered), delivered[0], delivered[len(delivered)-1])
		}
	})

	// Item 6b: Flooding a stalled sink with >2048 tiny streaming callbacks MUST
	// enforce the item-count cap while still delivering subsequent critical events!
	t.Run("item_count_cap_bounds_queued_streaming_items_while_critical_bypasses", func(t *testing.T) {
		var e orderedEventEmitter
		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})

		var streamExecuted atomic.Int64
		var critExecuted atomic.Bool

		e.EnqueueCritical(func() {
			close(gateEntered)
			<-releaseGate
		})
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for emitter gate")
		}

		const total = defaultOrderedEmitterMaxStreamingItems + 250
		admitted := 0
		dropped := 0
		for i := 0; i < total; i++ {
			_, ok := e.EnqueueStreaming(64, func() {
				streamExecuted.Add(1)
			})
			if ok {
				admitted++
			} else {
				dropped++
			}
			e.mu.Lock()
			curItems := e.streamingItems
			e.mu.Unlock()
			if curItems > defaultOrderedEmitterMaxStreamingItems {
				close(releaseGate)
				t.Fatalf("queued streamingItems=%d exceeded cap %d", curItems, defaultOrderedEmitterMaxStreamingItems)
			}
		}
		if admitted != defaultOrderedEmitterMaxStreamingItems || dropped != 250 {
			close(releaseGate)
			t.Fatalf("expected admitted=%d dropped=250, got admitted=%d dropped=%d",
				defaultOrderedEmitterMaxStreamingItems, admitted, dropped)
		}

		e.EnqueueCritical(func() {
			critExecuted.Store(true)
		})
		close(releaseGate)
		e.WaitDrained()

		if !critExecuted.Load() {
			t.Fatal("critical callback was not executed after streaming item-cap flood")
		}
		if got := streamExecuted.Load(); got != int64(defaultOrderedEmitterMaxStreamingItems) {
			t.Fatalf("streamExecuted = %d, want %d", got, defaultOrderedEmitterMaxStreamingItems)
		}
	})
}

func TestProbeMCPCapabilitiesRejectsStdoutOverflow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script helper test is unix-only")
	}
	// Item 6: A capability probe binary whose stdout exceeds 4 KiB MUST fail
	// closed with overflow error even when the first 4 KiB prefix parses cleanly
	// as valid capability JSON!
	binPath := filepath.Join(t.TempDir(), "overflow-mcp")
	padding := strings.Repeat(" ", maxCapabilityProbeStdoutBytes+256)
	script := "#!/bin/sh\nprintf '{\"supportsAllowedTools\":true,\"supportsEnvVarFlags\":true}%s' '" + padding + "'\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write overflow probe script: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := runCapabilityProbe(ctx, binPath, buildChildEnv(os.Environ(), MCPConfig{}, false, nil), maxCapabilityProbeStdoutBytes)
	if err == nil {
		t.Fatalf("expected runCapabilityProbe to fail on >%d byte stdout, got len=%d", maxCapabilityProbeStdoutBytes, len(out))
	}
	if _, err := probeMCPBinaryCapabilities(binPath); err == nil {
		t.Fatal("expected probeMCPBinaryCapabilities to reject oversized stdout with valid JSON prefix")
	}
}
