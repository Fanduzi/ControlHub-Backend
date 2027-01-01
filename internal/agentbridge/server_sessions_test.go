package agentbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/version"
)

type fakeRuntime struct {
	id          string
	displayName string
	available   bool
	unavailMsg  string
	onStart     func(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error)
}

func (r *fakeRuntime) ID() string          { return r.id }
func (r *fakeRuntime) DisplayName() string { return r.displayName }
func (r *fakeRuntime) Available() (bool, string) {
	return r.available, r.unavailMsg
}
func (r *fakeRuntime) StartSession(ctx context.Context, req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
	if r.onStart != nil {
		h, err := r.onStart(ctx, req, cb)
		if h == nil {
			return nil, err
		}
		return h, err
	}
	return &fakeHandle{cb: cb, sessionID: req.SessionID}, nil
}

type fakeHandle struct {
	cb        SessionCallbacks
	sessionID string

	mu            sync.Mutex
	closed        bool
	onClosed      func()
	startTurnFn   func(ctx context.Context, req TurnStartRequest) (string, error)
	cancelTurnFn  func(ctx context.Context, turnID string) error
	canceledTurns []string
}

func (h *fakeHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	h.onClosed = fn
	h.mu.Unlock()
}

func (h *fakeHandle) TriggerCrash() {
	h.mu.Lock()
	fn := h.onClosed
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (h *fakeHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	if h.startTurnFn != nil {
		return h.startTurnFn(ctx, req)
	}
	return "rt_turn_1", nil
}

func (h *fakeHandle) CancelTurn(ctx context.Context, turnID string) error {
	h.mu.Lock()
	h.canceledTurns = append(h.canceledTurns, turnID)
	fn := h.cancelTurnFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, turnID)
	}
	return nil
}

func (h *fakeHandle) Close(_ context.Context) error {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	return nil
}

func (h *fakeHandle) IsClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

type sseMessage struct {
	ID    string
	Event string
	Data  BridgeEvent
}

func streamSSEMessages(r io.Reader, out chan<- sseMessage) {
	defer close(out)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var cur sseMessage
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.ID = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			cur.Event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &cur.Data)
		case line == "":
			if cur.Event != "" {
				out <- cur
				cur = sseMessage{}
			}
		}
	}
}

func bridgeHTTPReq(t *testing.T, baseURL, method, path, token, body string) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, baseURL+path, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://localhost:3000")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	return resp
}

func pairTestBridge(t *testing.T, baseURL, code string) string {
	t.Helper()
	resp := bridgeHTTPReq(t, baseURL, http.MethodPost, "/v1/pair", "", `{"pairingCode":"`+code+`"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("pair status = %d body=%s", resp.StatusCode, string(b))
	}
	var out struct {
		SessionToken string `json:"sessionToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.SessionToken
}

func TestServerHTTPContractsBodyLimitsAndAuthRevocation(t *testing.T) {
	var createdHandles []*fakeHandle
	var createdDirs []string
	var mu sync.Mutex

	rt := &fakeRuntime{
		id:          "fake",
		displayName: "Fake runtime",
		available:   true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			h := &fakeHandle{cb: cb, sessionID: req.SessionID}
			mu.Lock()
			createdHandles = append(createdHandles, h)
			createdDirs = append(createdDirs, req.WorkspaceDir)
			mu.Unlock()
			return h, nil
		},
	}

	srv, err := NewServer(Config{
		AllowedOrigins:     []string{"http://localhost:3000"},
		Runtimes:           []Runtime{rt},
		PairingCode:        "CHB-SERVERCONTRACTTEST1234",
		MaxSessionsPerAuth: 2,
		KeepaliveInterval:  50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		_ = srv.Close(context.Background())
		ts.Close()
	}()

	// Non-JSON content-type rejected with 415.
	req415, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/pair", strings.NewReader(`{"pairingCode":"x"}`))
	req415.Header.Set("Origin", "http://localhost:3000")
	req415.Header.Set("Content-Type", "text/plain")
	resp415, err := http.DefaultClient.Do(req415)
	if err != nil {
		t.Fatal(err)
	}
	resp415.Body.Close()
	if resp415.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON Content-Type = %d, want 415", resp415.StatusCode)
	}

	// Oversized /v1/pair body (>4 KiB) rejected with 413.
	bigBody := `{"pairingCode":"` + strings.Repeat("A", MaxPairBodyBytes+128) + `"}`
	resp413 := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/pair", "", bigBody)
	resp413.Body.Close()
	if resp413.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized pair body = %d, want 413", resp413.StatusCode)
	}

	// Unknown JSON field rejected with 400.
	resp400 := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/pair", "", `{"pairingCode":"x","extra":true}`)
	resp400.Body.Close()
	if resp400.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown JSON field = %d, want 400", resp400.StatusCode)
	}

	// Pair and create up to MaxSessionsPerAuth (2), 3rd returns 429 session_limit_reached.
	tok := pairTestBridge(t, ts.URL, "CHB-SERVERCONTRACTTEST1234")
	sessBody := `{"adapter":"fake","action":"query_assist","context":{"schema":"controlhub.agent-context/v1","kind":"query_error"}}`
	var sessIDs []string
	for i := 0; i < 2; i++ {
		r := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok, sessBody)
		if r.StatusCode != http.StatusCreated {
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			t.Fatalf("create session %d status=%d body=%s", i, r.StatusCode, string(b))
		}
		var info struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&info)
		r.Body.Close()
		sessIDs = append(sessIDs, info.SessionID)
	}
	rLimit := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok, sessBody)
	rLimit.Body.Close()
	if rLimit.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd session status = %d, want 429", rLimit.StatusCode)
	}

	// Delete session 1 -> ephemeral workspace removed and quota freed.
	rDel := bridgeHTTPReq(t, ts.URL, http.MethodDelete, "/v1/sessions/"+sessIDs[0], tok, "")
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE session status = %d, want 204", rDel.StatusCode)
	}
	mu.Lock()
	ephDir0 := createdDirs[0]
	h0 := createdHandles[0]
	h1 := createdHandles[1]
	mu.Unlock()
	if !h0.IsClosed() {
		t.Fatal("expected deleted session handle closed")
	}
	if _, err := os.Stat(ephDir0); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral workspace %q removed, stat err=%v", ephDir0, err)
	}

	// Open SSE stream on session 2, then revoke auth via DELETE /v1/auth/session -> 204, stream ends, session 2 closed.
	sseResp := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/sessions/"+sessIDs[1]+"/events", tok, "")
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	sseDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, sseResp.Body)
		close(sseDone)
	}()

	rRevoke := bridgeHTTPReq(t, ts.URL, http.MethodDelete, "/v1/auth/session", tok, "")
	rRevoke.Body.Close()
	if rRevoke.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/auth/session = %d, want 204", rRevoke.StatusCode)
	}
	select {
	case <-sseDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE stream did not terminate after auth revocation")
	}
	if !h1.IsClosed() {
		t.Fatal("expected remaining session closed on auth revocation")
	}
	rAfter := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/capabilities", tok, "")
	rAfter.Body.Close()
	if rAfter.StatusCode != http.StatusUnauthorized {
		t.Fatalf("capabilities after revoke = %d, want 401", rAfter.StatusCode)
	}
}

func TestServerTurnStreamingRedactionApprovalsAndReplay(t *testing.T) {
	const secretToken = "chmp_sse_secret_never_leak_42"
	const secretURL = "https://secret-ch.internal:8443"

	var handle *fakeHandle
	approvalResultCh := make(chan ApprovalDecision, 1)

	rt := &fakeRuntime{
		id:          "fake",
		displayName: "Fake runtime",
		available:   true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			h := &fakeHandle{cb: cb, sessionID: req.SessionID}
			h.startTurnFn = func(_ context.Context, treq TurnStartRequest) (string, error) {
				go func() {
					cb.Emit(BridgeEvent{
						SessionID: req.SessionID,
						TurnID:    "rt_secret_turn_99",
						Type:      EventTurnStarted,
						Payload:   mustMarshalPayload(map[string]any{"turnId": "rt_secret_turn_99"}),
					})
					// Split secret token across two deltas!
					cb.Emit(BridgeEvent{
						SessionID: req.SessionID, TurnID: treq.TurnID, Type: EventMessageDelta,
						Payload: mustMarshalPayload(deltaPayload{Delta: "Token is chmp_sse_secret_"}),
					})
					cb.Emit(BridgeEvent{
						SessionID: req.SessionID, TurnID: treq.TurnID, Type: EventMessageDelta,
						Payload: mustMarshalPayload(deltaPayload{Delta: "never_leak_42 and " + secretURL}),
					})
					dec, _ := cb.RequestApproval(context.Background(), ApprovalRequest{
						TurnID: treq.TurnID,
						Kind:   ApprovalKindPermission,
						Title:  "Run tool",
						Options: []ApprovalOption{
							{OptionID: "raw-allow-always", Name: "Always", Kind: "allow_always"},
							{OptionID: "raw-allow-once", Name: "Once", Kind: "allow_once"},
							{OptionID: "raw-reject-once", Name: "Reject once", Kind: "reject_once"},
						},
					})
					approvalResultCh <- dec
					cb.Emit(BridgeEvent{
						SessionID: req.SessionID, TurnID: treq.TurnID, Type: EventTurnCompleted,
						Payload: mustMarshalPayload(map[string]any{"turnId": treq.TurnID, "stopReason": "end_turn"}),
					})
				}()
				return "rt_secret_turn_99", nil
			}
			handle = h
			return h, nil
		},
	}

	srv, err := NewServer(Config{
		AllowedOrigins:  []string{"http://localhost:3000"},
		Runtimes:        []Runtime{rt},
		MCPConfig:       MCPConfig{Command: "/bin/true", URL: secretURL, PersonalToken: secretToken},
		PairingCode:     "CHB-SSETURNTEST1234567890",
		EventBufferSize: 8,
		ApprovalTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		_ = srv.Close(context.Background())
		ts.Close()
	}()

	tok := pairTestBridge(t, ts.URL, "CHB-SSETURNTEST1234567890")
	rSess := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"fake","action":"query_assist","context":{"schema":"controlhub.agent-context/v1","kind":"query_error"}}`)
	var sessInfo struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(rSess.Body).Decode(&sessInfo)
	rSess.Body.Close()

	// Subscribe to SSE before starting turn.
	sseResp := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/sessions/"+sessInfo.SessionID+"/events", tok, "")
	defer sseResp.Body.Close()

	eventsCh := make(chan sseMessage, 32)
	go streamSSEMessages(sseResp.Body, eventsCh)

	// Receive session.ready.
	readyEv := <-eventsCh
	if readyEv.Event != string(EventSessionReady) {
		t.Fatalf("first event = %q, want session.ready", readyEv.Event)
	}

	// Start turn; concurrent second turn must return 409 turn_in_progress.
	rTurn := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions/"+sessInfo.SessionID+"/turns", tok, `{"prompt":"check slow query"}`)
	if rTurn.StatusCode != http.StatusAccepted {
		t.Fatalf("start turn status = %d, want 202", rTurn.StatusCode)
	}
	var turnResp struct {
		TurnID string `json:"turnId"`
	}
	_ = json.NewDecoder(rTurn.Body).Decode(&turnResp)
	rTurn.Body.Close()

	rConflict := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions/"+sessInfo.SessionID+"/turns", tok, `{"prompt":"second"}`)
	rConflict.Body.Close()
	if rConflict.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent turn status = %d, want 409", rConflict.StatusCode)
	}

	// Read events until approval.requested.
	var msgBuf strings.Builder
	var approvalID string
	for ev := range eventsCh {
		if strings.Contains(string(ev.Data.Payload), secretToken) || strings.Contains(string(ev.Data.Payload), secretURL) {
			t.Fatalf("SSE event leaked secret: %s", string(ev.Data.Payload))
		}
		if ev.Data.TurnID != "" && ev.Data.TurnID != turnResp.TurnID {
			t.Fatalf("event turnId = %q, want public %q", ev.Data.TurnID, turnResp.TurnID)
		}
		if ev.Event == string(EventMessageDelta) {
			var dp deltaPayload
			_ = json.Unmarshal(ev.Data.Payload, &dp)
			msgBuf.WriteString(dp.Delta)
		}
		if ev.Event == string(EventApprovalRequested) {
			var ap struct {
				ApprovalID string           `json:"approvalId"`
				Options    []ApprovalOption `json:"options"`
			}
			_ = json.Unmarshal(ev.Data.Payload, &ap)
			approvalID = ap.ApprovalID
			if len(ap.Options) != 3 || ap.Options[0].OptionID != "opt-1" || ap.Options[1].OptionID != "opt-2" {
				t.Fatalf("expected opaque opt-N IDs, got %+v", ap.Options)
			}
			break
		}
	}
	if approvalID == "" {
		t.Fatal("did not receive approval.requested")
	}

	// Approve without optionId -> defaults to allow_once (opt-2 -> raw-allow-once), never allow_always!
	rAppr := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions/"+sessInfo.SessionID+"/approvals/"+approvalID, tok, `{"decision":"approve"}`)
	if rAppr.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(rAppr.Body)
		rAppr.Body.Close()
		t.Fatalf("resolve approval status=%d body=%s", rAppr.StatusCode, string(b))
	}
	var resolvedResp struct {
		Decision ApprovalDecisionKind `json:"decision"`
		OptionID string               `json:"optionId"`
	}
	_ = json.NewDecoder(rAppr.Body).Decode(&resolvedResp)
	rAppr.Body.Close()
	if resolvedResp.Decision != ApprovalApprove || resolvedResp.OptionID != "opt-2" {
		t.Fatalf("unexpected resolved response: %+v", resolvedResp)
	}

	select {
	case rtDec := <-approvalResultCh:
		if rtDec.Decision != ApprovalApprove || rtDec.OptionID != "raw-allow-once" {
			t.Fatalf("runtime received %+v, want raw-allow-once", rtDec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime approval decision")
	}

	// Drain until turn.completed and verify redacted message content.
	var sawResolved, sawCompleted bool
	for ev := range eventsCh {
		if ev.Event == string(EventMessageDelta) {
			var dp deltaPayload
			_ = json.Unmarshal(ev.Data.Payload, &dp)
			msgBuf.WriteString(dp.Delta)
		}
		if ev.Event == string(EventApprovalResolved) {
			sawResolved = true
		}
		if ev.Event == string(EventTurnCompleted) {
			sawCompleted = true
			break
		}
	}
	if !sawResolved || !sawCompleted {
		t.Fatalf("missing terminal events: resolved=%v completed=%v", sawResolved, sawCompleted)
	}
	if got := msgBuf.String(); strings.Contains(got, secretToken) || strings.Contains(got, secretURL) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("final streamed message leaked or missed redaction: %q", got)
	}

	// Overflow ring buffer (cap=8) -> afterSeq=1 returns 410 replay_gap; 5th subscriber returns 429.
	for i := 0; i < 12; i++ {
		handle.cb.Emit(BridgeEvent{SessionID: sessInfo.SessionID, Type: EventSessionReady})
	}
	rGap := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/sessions/"+sessInfo.SessionID+"/events?afterSeq=1", tok, "")
	rGap.Body.Close()
	if rGap.StatusCode != http.StatusGone {
		t.Fatalf("evicted afterSeq status = %d, want 410", rGap.StatusCode)
	}

	// Already 1 active subscriber above; open 3 more (total 4), then 5th gets 429.
	var extraSubs []*http.Response
	for i := 0; i < 3; i++ {
		sr := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/sessions/"+sessInfo.SessionID+"/events", tok, "")
		if sr.StatusCode != http.StatusOK {
			sr.Body.Close()
			t.Fatalf("subscriber %d status = %d, want 200", i+2, sr.StatusCode)
		}
		extraSubs = append(extraSubs, sr)
	}
	r5th := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/sessions/"+sessInfo.SessionID+"/events", tok, "")
	r5th.Body.Close()
	if r5th.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("5th subscriber status = %d, want 429", r5th.StatusCode)
	}
	for _, sr := range extraSubs {
		sr.Body.Close()
	}
}

func TestServerGracefulShutdownDeliversSessionClosed(t *testing.T) {
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-SHUTDOWNTEST1234567890",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- srv.ListenAndServe(ctx, "127.0.0.1:0", "", "", func(addr string) { readyCh <- addr })
	}()

	addr := <-readyCh
	baseURL := "http://" + addr
	tok := pairTestBridge(t, baseURL, "CHB-SHUTDOWNTEST1234567890")

	rSess := bridgeHTTPReq(t, baseURL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"fake","action":"topology_qa","context":{"schema":"controlhub.agent-context/v1","kind":"topology"}}`)
	var sessInfo struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(rSess.Body).Decode(&sessInfo)
	rSess.Body.Close()

	sseResp := bridgeHTTPReq(t, baseURL, http.MethodGet, "/v1/sessions/"+sessInfo.SessionID+"/events", tok, "")
	defer sseResp.Body.Close()

	evCh := make(chan sseMessage, 16)
	go streamSSEMessages(sseResp.Body, evCh)

	// Wait until session.ready proves the SSE stream is subscribed before shutting down.
	select {
	case ev := <-evCh:
		if ev.Event != string(EventSessionReady) {
			t.Fatalf("first event = %q, want session.ready", ev.Event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session.ready")
	}

	// Trigger graceful shutdown.
	cancel()

	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("ListenAndServe shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ListenAndServe shutdown")
	}

	var msgs []sseMessage
	sawClosed := false
	for m := range evCh {
		msgs = append(msgs, m)
		if m.Event == string(EventSessionClosed) {
			sawClosed = true
		}
	}
	if !sawClosed {
		t.Fatalf("expected session.closed event on graceful shutdown, got %+v", msgs)
	}
}

func TestEventHubReplayEvictionCapAndTruncation(t *testing.T) {
	hub := NewEventHub(4)
	defer hub.Close()

	for i := 1; i <= 6; i++ {
		hub.Publish(BridgeEvent{SessionID: "s1", Type: EventMessageDelta, Payload: json.RawMessage(`{"delta":"x"}`)})
	}

	// Future afterSeq rejected with ErrBadRequest.
	if _, _, _, err := hub.Subscribe(7); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("afterSeq=7 err = %v, want ErrBadRequest", err)
	}
	// Evicted afterSeq rejected with ErrReplayGap (buffer holds seq 3..6).
	if _, _, _, err := hub.Subscribe(1); !errors.Is(err, ErrReplayGap) {
		t.Fatalf("afterSeq=1 err = %v, want ErrReplayGap", err)
	}
	// Boundary afterSeq=2 replays 3..6 cleanly.
	replay, sub1, closed, err := hub.Subscribe(2)
	if err != nil || closed || len(replay) != 4 || replay[0].Seq != 3 || replay[3].Seq != 6 {
		t.Fatalf("afterSeq=2 = (len=%d closed=%v err=%v)", len(replay), closed, err)
	}

	// Oversized payload is truncated rather than breaking buffer accounting.
	huge := `{"delta":"` + strings.Repeat("a", defaultEventRingBytes+128) + `"}`
	ev, ok := hub.Publish(BridgeEvent{SessionID: "s1", Type: EventMessageDelta, Payload: json.RawMessage(huge)})
	if !ok || string(ev.Payload) != `{"truncated":true}` {
		t.Fatalf("oversized publish = (%s, %v), want truncated", string(ev.Payload), ok)
	}

	// Slow subscriber eviction: fill sub1 channel without reading -> evicted without blocking Publish.
	for i := 0; i < defaultSSESubscriberBatch+8; i++ {
		hub.Publish(BridgeEvent{SessionID: "s1", Type: EventMessageDelta, Payload: json.RawMessage(`{"delta":"y"}`)})
	}
	if !sub1.evicted.Load() {
		t.Fatal("expected unread subscriber to be marked evicted")
	}
	hub.Unsubscribe(sub1)

	// 4-subscriber cap enforced; 5th gets ErrRateLimited; unsubscribe frees slot.
	var subs []*eventSubscription
	for i := 0; i < maxSubscribersPerSession; i++ {
		_, s, _, err := hub.Subscribe(0)
		if err != nil {
			t.Fatalf("sub %d failed: %v", i, err)
		}
		subs = append(subs, s)
	}
	if _, _, _, err := hub.Subscribe(0); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("5th sub err = %v, want ErrRateLimited", err)
	}
	hub.Unsubscribe(subs[0])
	_, replacement, _, err := hub.Subscribe(0)
	if err != nil {
		t.Fatalf("sub after unsubscribe failed: %v", err)
	}
	hub.Unsubscribe(replacement)
	for _, s := range subs[1:] {
		hub.Unsubscribe(s)
	}
}

func TestSessionManagerCrossAuthIsolationTimeoutCancelAndDefaults(t *testing.T) {
	approvalDecCh := make(chan ApprovalDecision, 2)
	approvalErrCh := make(chan error, 2)
	var handle *fakeHandle

	rt := &fakeRuntime{
		id: "fake", displayName: "Fake", available: true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			h := &fakeHandle{cb: cb, sessionID: req.SessionID}
			h.startTurnFn = func(_ context.Context, treq TurnStartRequest) (string, error) {
				go func() {
					if treq.Prompt == "timeout_only_always" {
						dec, err := cb.RequestApproval(context.Background(), ApprovalRequest{
							TurnID: treq.TurnID, Kind: ApprovalKindPermission, Title: "Always-only",
							Options: []ApprovalOption{{OptionID: "raw_always", Name: "Always", Kind: "allow_always"}},
						})
						approvalDecCh <- dec
						approvalErrCh <- err
					} else {
						dec, err := cb.RequestApproval(context.Background(), ApprovalRequest{
							TurnID: treq.TurnID, Kind: ApprovalKindCommand, Title: "Block until cancel",
						})
						approvalDecCh <- dec
						approvalErrCh <- err
					}
					cb.Emit(BridgeEvent{
						SessionID: req.SessionID, TurnID: treq.TurnID, Type: EventTurnCompleted,
						Payload: mustMarshalPayload(map[string]any{"turnId": treq.TurnID, "stopReason": "end_turn"}),
					})
				}()
				return "rt_" + treq.Prompt, nil
			}
			handle = h
			return h, nil
		},
	}

	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:        []Runtime{rt},
		Workspaces:      &WorkspaceRegistry{},
		ApprovalTimeout: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "test_done")

	info, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_owner",
		AdapterID:     "fake",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Cross-auth caller MUST get ErrSessionNotFound on every operation.
	if _, err := mgr.StartTurn(context.Background(), "auth_other", info.SessionID, TurnStartRequest{Prompt: "hi"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("cross-auth StartTurn = %v, want ErrSessionNotFound", err)
	}
	if _, err := mgr.CancelTurn(context.Background(), "auth_other", info.SessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("cross-auth CancelTurn = %v, want ErrSessionNotFound", err)
	}
	if _, err := mgr.ResolveApproval("auth_other", info.SessionID, "appr_1", ApprovalDecision{Decision: ApprovalApprove}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("cross-auth ResolveApproval = %v, want ErrSessionNotFound", err)
	}
	if _, _, _, _, err := mgr.SubscribeEvents("auth_other", info.SessionID, 0); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("cross-auth SubscribeEvents = %v, want ErrSessionNotFound", err)
	}
	if err := mgr.DeleteSession(context.Background(), "auth_other", info.SessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("cross-auth DeleteSession = %v, want ErrSessionNotFound", err)
	}

	// Turn 1: only allow_always offered -> default approve rejected (400), then approval times out fail-closed (cancel).
	_, sub, _, hub, err := mgr.SubscribeEvents("auth_owner", info.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)

	if _, err := mgr.StartTurn(context.Background(), "auth_owner", info.SessionID, TurnStartRequest{Prompt: "timeout_only_always"}); err != nil {
		t.Fatal(err)
	}
	var apprID string
	deadline := time.After(2 * time.Second)
	for apprID == "" {
		select {
		case ev := <-sub.ch:
			if ev.Type == EventApprovalRequested {
				var p struct {
					ApprovalID string `json:"approvalId"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				apprID = p.ApprovalID
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval.requested")
		}
	}
	if _, err := mgr.ResolveApproval("auth_owner", info.SessionID, apprID, ApprovalDecision{Decision: ApprovalApprove}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("default approve with only allow_always = %v, want ErrBadRequest", err)
	}

	// Let approval time out -> must fail closed with ApprovalCancel + ErrApprovalTimeout.
	select {
	case dec := <-approvalDecCh:
		if dec.Decision != ApprovalCancel {
			t.Fatalf("timeout decision = %+v, want cancel", dec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for approval timeout")
	}
	if err := <-approvalErrCh; !errors.Is(err, ErrApprovalTimeout) {
		t.Fatalf("timeout err = %v, want ErrApprovalTimeout", err)
	}
	// Wait for turn.completed before starting Turn 2.
	for {
		select {
		case ev := <-sub.ch:
			if ev.Type == EventTurnCompleted {
				goto turn2
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn 1 completion")
		}
	}

turn2:
	// Turn 2: CancelTurn cancels pending approval and delegates to handle.CancelTurn.
	if _, err := mgr.StartTurn(context.Background(), "auth_owner", info.SessionID, TurnStartRequest{Prompt: "wait_cancel"}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-sub.ch:
			if ev.Type == EventApprovalRequested {
				goto doCancel
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn 2 approval")
		}
	}

doCancel:
	canceled, err := mgr.CancelTurn(context.Background(), "auth_owner", info.SessionID)
	if err != nil || !canceled {
		t.Fatalf("CancelTurn = (%v, %v), want (true, nil)", canceled, err)
	}
	if dec := <-approvalDecCh; dec.Decision != ApprovalCancel {
		t.Fatalf("canceled approval decision = %+v, want cancel", dec)
	}
	if err := <-approvalErrCh; !errors.Is(err, ErrApprovalCanceled) {
		t.Fatalf("canceled approval err = %v, want ErrApprovalCanceled", err)
	}
	handle.mu.Lock()
	cancelCalls := len(handle.canceledTurns)
	handle.mu.Unlock()
	if cancelCalls != 1 {
		t.Fatalf("handle.CancelTurn calls = %d, want 1", cancelCalls)
	}
}

func TestServerMalformedAfterSeqRejected(t *testing.T) {
	rt := &fakeRuntime{id: "fake", displayName: "Fake", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-AFTERSEQTEST123456789",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		_ = srv.Close(context.Background())
		ts.Close()
	}()
	tok := pairTestBridge(t, ts.URL, "CHB-AFTERSEQTEST123456789")
	rSess := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"fake","action":"query_assist","context":{"schema":"controlhub.agent-context/v1","kind":"query_error"}}`)
	var sessInfo struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(rSess.Body).Decode(&sessInfo)
	rSess.Body.Close()

	for _, qs := range []string{"?afterSeq=abc", "?afterSeq=-1", "?afterSeq=", "?afterSeq=1&afterSeq=2", "?afterSeq=999"} {
		resp := bridgeHTTPReq(t, ts.URL, http.MethodGet, "/v1/sessions/"+sessInfo.SessionID+"/events"+qs, tok, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /events%s status = %d, want 400", qs, resp.StatusCode)
		}
	}
}

type rescanFakeRuntime struct {
	mu          sync.Mutex
	id          string
	displayName string
	available   bool
	cliVersion  string
	rescanCount int
	onRescan    func()
	lastStart   SessionStartRequest
}

func (r *rescanFakeRuntime) ID() string          { return r.id }
func (r *rescanFakeRuntime) DisplayName() string { return r.displayName }
func (r *rescanFakeRuntime) Available() (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.available {
		return false, "not installed"
	}
	return true, ""
}
func (r *rescanFakeRuntime) DescribeAdapter() AdapterInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	info := AdapterInfo{
		ID:                      r.id,
		DisplayName:             r.displayName,
		Available:               r.available,
		CLIVersion:              r.cliVersion,
		SupportsModelSelection:  true,
		SupportsEffort:          true,
		SupportsEphemeralToggle: true,
	}
	if !r.available {
		info.UnavailableReason = "not installed"
	}
	return info
}
func (r *rescanFakeRuntime) Rescan(_ context.Context) {
	r.mu.Lock()
	r.rescanCount++
	fn := r.onRescan
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}
func (r *rescanFakeRuntime) StartSession(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
	r.mu.Lock()
	r.lastStart = req
	r.mu.Unlock()
	return &fakeHandle{cb: cb, sessionID: req.SessionID}, nil
}

func TestServerHealthRescanSessionOptionsAndPersistentPairingHTTP(t *testing.T) {
	stateDir := t.TempDir()
	rt := &rescanFakeRuntime{
		id:          "codex",
		displayName: "Codex app-server",
		available:   false,
	}
	rt.onRescan = func() {
		rt.mu.Lock()
		rt.available = true
		rt.cliVersion = "codex-cli 0.177.3"
		rt.mu.Unlock()
	}

	makeServer := func(pairCode string) (*Server, *httptest.Server) {
		srv, err := NewServer(Config{
			AllowedOrigins:    []string{"http://localhost:3000", "https://console.internal"},
			Runtimes:          []Runtime{rt},
			PairingCode:       pairCode,
			PersistentPairing: true,
			StateDir:          stateDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		return srv, httptest.NewServer(srv.Handler())
	}

	srv1, ts1 := makeServer("CHB-RESCANPERSISTTEST12345")

	// 1. GET /v1/health exposes version.Tag(), persistentPairing=true, and adapters metadata.
	hResp, err := http.Get(ts1.URL + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	var health HealthResponse
	if err := json.NewDecoder(hResp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	hResp.Body.Close()
	if !health.OK || health.BridgeVersion != version.Tag() || !health.PersistentPairing || len(health.Adapters) != 1 || health.Adapters[0].Available {
		t.Fatalf("unexpected /v1/health response: %+v", health)
	}

	// 2. Pair from http://localhost:3000 -> persistent=true.
	pairResp := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/pair", "", `{"pairingCode":"CHB-RESCANPERSISTTEST12345"}`)
	var pairOut struct {
		SessionToken       string             `json:"sessionToken"`
		IdleTimeoutSeconds int64              `json:"idleTimeoutSeconds"`
		Persistent         bool               `json:"persistent"`
		Capabilities       BridgeCapabilities `json:"capabilities"`
	}
	if err := json.NewDecoder(pairResp.Body).Decode(&pairOut); err != nil {
		t.Fatal(err)
	}
	pairResp.Body.Close()
	if !pairOut.Persistent || pairOut.SessionToken == "" || pairOut.IdleTimeoutSeconds != int64(DefaultPersistentIdleTTL/time.Second) {
		t.Fatalf("unexpected /v1/pair response: %+v", pairOut)
	}
	tok := pairOut.SessionToken

	// 3. POST /v1/rescan requires auth; authenticated call re-probes live and returns fresh capabilities!
	rUnauth := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/rescan", "", "")
	rUnauth.Body.Close()
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /v1/rescan = %d, want 401", rUnauth.StatusCode)
	}

	rRescan := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/rescan", tok, "")
	if rRescan.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(rRescan.Body)
		rRescan.Body.Close()
		t.Fatalf("POST /v1/rescan = %d body=%s", rRescan.StatusCode, string(b))
	}
	var caps BridgeCapabilities
	if err := json.NewDecoder(rRescan.Body).Decode(&caps); err != nil {
		t.Fatal(err)
	}
	rRescan.Body.Close()
	if len(caps.Adapters) != 1 || !caps.Adapters[0].Available || caps.Adapters[0].CLIVersion != "codex-cli 0.177.3" {
		t.Fatalf("unexpected rescan capabilities: %+v", caps)
	}

	// 4. POST /v1/sessions validates model & effort and forwards ephemeral=false.
	rBadEffort := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"codex","action":"query_assist","effort":"turbo","context":{"schema":"controlhub.agent-context/v1","kind":"query_error"}}`)
	rBadEffort.Body.Close()
	if rBadEffort.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid effort status = %d, want 400", rBadEffort.StatusCode)
	}
	rBadModel := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"codex","action":"query_assist","model":"--inject","context":{"schema":"controlhub.agent-context/v1","kind":"query_error"}}`)
	rBadModel.Body.Close()
	if rBadModel.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid model status = %d, want 400", rBadModel.StatusCode)
	}

	rSess := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"codex","action":"query_assist","model":"gpt-5.4","effort":"high","ephemeral":false,"context":{"schema":"controlhub.agent-context/v1","kind":"query_error"}}`)
	rSess.Body.Close()
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("valid session with options status = %d, want 201", rSess.StatusCode)
	}
	rt.mu.Lock()
	last := rt.lastStart
	rt.mu.Unlock()
	if last.Model != "gpt-5.4" || last.Effort != "high" || last.Ephemeral == nil || *last.Ephemeral != false || !last.EphemeralWorkspace {
		t.Fatalf("runtime received unexpected SessionStartRequest: %+v", last)
	}

	// 5. Simulate bridge restart -> same token works on http://localhost:3000, rejected on https://console.internal!
	_ = srv1.Close(context.Background())
	ts1.Close()

	srv2, ts2 := makeServer("CHB-RESCANPERSISTTEST99999")
	rAlive := bridgeHTTPReq(t, ts2.URL, http.MethodGet, "/v1/capabilities", tok, "")
	rAlive.Body.Close()
	if rAlive.StatusCode != http.StatusOK {
		t.Fatalf("reloaded token on paired origin status = %d, want 200", rAlive.StatusCode)
	}

	wrongOriginReq, _ := http.NewRequest(http.MethodGet, ts2.URL+"/v1/capabilities", nil)
	wrongOriginReq.Header.Set("Origin", "https://console.internal")
	wrongOriginReq.Header.Set("Authorization", "Bearer "+tok)
	rWrongOrigin, err := http.DefaultClient.Do(wrongOriginReq)
	if err != nil {
		t.Fatal(err)
	}
	rWrongOrigin.Body.Close()
	if rWrongOrigin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reloaded token on different allowlisted origin status = %d, want 401", rWrongOrigin.StatusCode)
	}

	// 6. DELETE /v1/auth/session revokes from memory AND disk, persisting revocation across restart.
	rDel := bridgeHTTPReq(t, ts2.URL, http.MethodDelete, "/v1/auth/session", tok, "")
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/auth/session = %d, want 204", rDel.StatusCode)
	}
	_ = srv2.Close(context.Background())
	ts2.Close()

	srv3, ts3 := makeServer("CHB-RESCANPERSISTTEST88888")
	defer func() {
		_ = srv3.Close(context.Background())
		ts3.Close()
	}()
	rRevoked := bridgeHTTPReq(t, ts3.URL, http.MethodGet, "/v1/capabilities", tok, "")
	rRevoked.Body.Close()
	if rRevoked.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token after restart status = %d, want 401", rRevoked.StatusCode)
	}
}

func TestDeleteAuthSessionPersistentStoreFailureAndRecovery(t *testing.T) {
	stateDir := t.TempDir()
	rt := &rescanFakeRuntime{
		id:          "codex",
		displayName: "Codex app-server",
		available:   true,
	}

	makeServer := func(pairCode string) (*Server, *httptest.Server) {
		srv, err := NewServer(Config{
			AllowedOrigins:    []string{"http://localhost:3000", "https://console.internal"},
			Runtimes:          []Runtime{rt},
			PairingCode:       pairCode,
			PersistentPairing: true,
			StateDir:          stateDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		return srv, httptest.NewServer(srv.Handler())
	}

	srv1, ts1 := makeServer("CHB-REVOKEFAILTEST123456")
	pairResp := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/pair", "", `{"pairingCode":"CHB-REVOKEFAILTEST123456"}`)
	var pairOut struct {
		SessionToken string `json:"sessionToken"`
	}
	if err := json.NewDecoder(pairResp.Body).Decode(&pairOut); err != nil {
		t.Fatal(err)
	}
	pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK || pairOut.SessionToken == "" {
		t.Fatalf("pair failed: status=%d", pairResp.StatusCode)
	}
	tok := pairOut.SessionToken

	// Inject persistent store save failure on DELETE /v1/auth/session.
	srv1.auth.mu.Lock()
	srv1.auth.savePersistentHook = func() error {
		return errors.New("injected disk full")
	}
	srv1.auth.mu.Unlock()

	rFail := bridgeHTTPReq(t, ts1.URL, http.MethodDelete, "/v1/auth/session", tok, "")
	failBody, _ := io.ReadAll(rFail.Body)
	rFail.Body.Close()
	if rFail.StatusCode != http.StatusInternalServerError || !strings.Contains(string(failBody), `"internal_error"`) {
		t.Fatalf("DELETE /v1/auth/session with store failure = %d body=%s, want 500 internal_error", rFail.StatusCode, string(failBody))
	}

	// Token must be immediately unusable in memory even though durable persistence failed.
	rCaps := bridgeHTTPReq(t, ts1.URL, http.MethodGet, "/v1/capabilities", tok, "")
	rCaps.Body.Close()
	if rCaps.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v1/capabilities after failed durable revoke = %d, want 401", rCaps.StatusCode)
	}

	// Retrying DELETE with the wrong origin must still be rejected.
	wrongOriginDel, _ := http.NewRequest(http.MethodDelete, ts1.URL+"/v1/auth/session", nil)
	wrongOriginDel.Header.Set("Origin", "https://console.internal")
	wrongOriginDel.Header.Set("Authorization", "Bearer "+tok)
	rWrongDel, err := http.DefaultClient.Do(wrongOriginDel)
	if err != nil {
		t.Fatal(err)
	}
	rWrongDel.Body.Close()
	if rWrongDel.StatusCode != http.StatusUnauthorized {
		t.Fatalf("retry DELETE with wrong origin = %d, want 401", rWrongDel.StatusCode)
	}

	// Resolve storage failure and retry DELETE /v1/auth/session -> succeeds durably with 204!
	srv1.auth.mu.Lock()
	srv1.auth.savePersistentHook = nil
	srv1.auth.mu.Unlock()

	rRetry := bridgeHTTPReq(t, ts1.URL, http.MethodDelete, "/v1/auth/session", tok, "")
	rRetry.Body.Close()
	if rRetry.StatusCode != http.StatusNoContent {
		t.Fatalf("retry DELETE /v1/auth/session after storage recovery = %d, want 204", rRetry.StatusCode)
	}

	// Subsequent DELETE after durable completion returns 401.
	rAfter := bridgeHTTPReq(t, ts1.URL, http.MethodDelete, "/v1/auth/session", tok, "")
	rAfter.Body.Close()
	if rAfter.StatusCode != http.StatusUnauthorized {
		t.Fatalf("DELETE /v1/auth/session after durable completion = %d, want 401", rAfter.StatusCode)
	}

	_ = srv1.Close(context.Background())
	ts1.Close()

	// Restart bridge -> revoked token must NOT resurrect from paired-tokens.json!
	srv2, ts2 := makeServer("CHB-REVOKEFAILTEST999999")
	defer func() {
		_ = srv2.Close(context.Background())
		ts2.Close()
	}()
	rRestart := bridgeHTTPReq(t, ts2.URL, http.MethodGet, "/v1/capabilities", tok, "")
	rRestart.Body.Close()
	if rRestart.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token after restart = %d, want 401", rRestart.StatusCode)
	}
}

func TestClassifyRuntimeLogReasonClosedSet(t *testing.T) {
	var syntaxErr error
	syntaxErr = json.Unmarshal([]byte("{"), &struct{}{})
	var typeErr error
	typeErr = json.Unmarshal([]byte(`{"id":123}`), &struct {
		ID string `json:"id"`
	}{})

	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "deadline_exceeded", err: fmt.Errorf("wrapped: %w", context.DeadlineExceeded), want: "timeout"},
		{name: "os_deadline_exceeded", err: fmt.Errorf("wrapped: %w", os.ErrDeadlineExceeded), want: "timeout"},
		{name: "canceled", err: fmt.Errorf("wrapped: %w", context.Canceled), want: "canceled"},
		{name: "transport_closed", err: fmt.Errorf("wrapped: %w", errTransportClosed), want: "transport_closed"},
		{name: "session_closed", err: fmt.Errorf("wrapped: %w", ErrSessionClosed), want: "transport_closed"},
		{name: "adapter_unavailable", err: fmt.Errorf("wrapped: %w", ErrAdapterUnavailable), want: "adapter_unavailable"},
		{name: "rpc_protocol", err: fmt.Errorf("wrapped: %w", errRPCProtocol), want: "protocol_error"},
		{name: "rpc_line_too_long", err: fmt.Errorf("wrapped: %w", errRPCLineTooLong), want: "protocol_error"},
		{name: "json_syntax_error", err: fmt.Errorf("decode result: %w", syntaxErr), want: "protocol_error"},
		{name: "json_type_error", err: fmt.Errorf("decode result: %w", typeErr), want: "protocol_error"},
		{name: "bad_request", err: fmt.Errorf("wrapped: %w", ErrBadRequest), want: "invalid_request"},
		{name: "runtime_rejected", err: fmt.Errorf("pi prompt failed: %w", errRuntimeRejected), want: "runtime_rejected"},
		{name: "jsonrpc_error", err: fmt.Errorf("codex turn/start failed: %w", &rpcError{Code: -32603, Message: "echoed prompt text"}), want: "runtime_rejected"},
		{name: "free_form_error", err: errors.New("arbitrary uncategorized runtime error"), want: "internal_error"},
		{name: "nil_error", err: nil, want: "internal_error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyRuntimeLogReason(tc.err); got != tc.want {
				t.Fatalf("classifyRuntimeLogReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestServerDiagnosticLoggingRedactsSecretsPromptsAndCoversLifecycle(t *testing.T) {
	fakeMCP, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const (
		pairingCode     = "CHB-DIAGLOGSECRETPAIRCODE12"
		secretToken     = "chmp_diag_log_secret_token_888777"
		secretURL       = "https://secret-controlhub.internal:9443"
		unknownAdapter  = "bearer-unknown-adapter-xyz"
		shortPrompt     = "z!q"
		partialPrompt   = "SELECT * FROM payroll_secrets WHERE ssn = '123-45-6789'"
		tokenPromptTail = "prod_ledger_tail_99"
		tokenPrompt     = "inspect " + secretToken + " on " + tokenPromptTail
		timeoutPrompt   = "timeout_prompt_secret_marker"
	)

	var logMu sync.Mutex
	var logLines []string
	captureLog := func(format string, args ...any) {
		logMu.Lock()
		logLines = append(logLines, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	snapshotLogs := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return strings.Join(logLines, "\n")
	}

	var mu sync.Mutex
	failNextStart := true
	turnAttempt := 0
	var activeHandle *fakeHandle
	rt := &fakeRuntime{
		id:          "pi",
		displayName: "Pi Coding Agent",
		available:   true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			mu.Lock()
			shouldFail := failNextStart
			failNextStart = false
			mu.Unlock()
			if shouldFail {
				return nil, fmt.Errorf("pi get_state handshake failed: %w: raw_handshake_detail url=%s token=%s pair=%s",
					errRuntimeRejected, secretURL, secretToken, pairingCode)
			}
			h := &fakeHandle{
				cb:        cb,
				sessionID: req.SessionID,
				startTurnFn: func(_ context.Context, treq TurnStartRequest) (string, error) {
					mu.Lock()
					turnAttempt++
					attempt := turnAttempt
					mu.Unlock()
					switch attempt {
					case 1:
						// Short 3-byte prompt echoed verbatim.
						return "", fmt.Errorf("runtime echoed short prompt %s", treq.Prompt)
					case 2:
						// Partial prompt substring echoed.
						return "", errors.New("rejected near payroll_secrets")
					case 3:
						// Token-bearing prompt echoed via JSON-RPC error (where token redaction would break full-prompt matching).
						return "", fmt.Errorf("codex turn/start failed: %w", &rpcError{Code: -32000, Message: "echoed: " + treq.Prompt})
					default:
						// Timeout wrapping prompt text.
						return "", fmt.Errorf("timed out on %s: %w", treq.Prompt, context.DeadlineExceeded)
					}
				},
			}
			mu.Lock()
			activeHandle = h
			mu.Unlock()
			return h, nil
		},
	}

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{"http://localhost:3000"},
		Runtimes:          []Runtime{rt},
		MCPBin:            fakeMCP,
		PairingCode:       pairingCode,
		PersistentPairing: true,
		StateDir:          t.TempDir(),
		Logf:              captureLog,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		_ = srv.Close(context.Background())
		ts.Close()
	}()

	tok := pairTestBridge(t, ts.URL, pairingCode)

	// 1. Unknown adapter logs adapter=unknown + bounded reason=invalid_request and never logs raw request adapter string.
	rUnknown := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"`+unknownAdapter+`","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
	rUnknown.Body.Close()
	if rUnknown.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown adapter = %d, want 400", rUnknown.StatusCode)
	}

	// 2. Invalid MCP configure logs rejection with bounded reason without leaking secret token/URL.
	rBadMCP := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/mcp/configure", tok,
		`{"mcpUrl":"http://evil.example","personalToken":"`+secretToken+`","allowInsecureLoopback":true}`)
	rBadMCP.Body.Close()
	if rBadMCP.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad mcp configure = %d, want 400", rBadMCP.StatusCode)
	}

	// 3. Valid MCP configure logs event without leaking secret token/URL.
	rOKMCP := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/mcp/configure", tok,
		`{"mcpUrl":"`+secretURL+`","personalToken":"`+secretToken+`","allowInsecureLoopback":false}`)
	rOKMCP.Body.Close()
	if rOKMCP.StatusCode != http.StatusOK {
		t.Fatalf("valid mcp configure = %d, want 200", rOKMCP.StatusCode)
	}

	// 4. Session start failure logs known adapter + bounded reason without raw runtime error detail.
	rFailSess := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
	rFailSess.Body.Close()
	if rFailSess.StatusCode != http.StatusInternalServerError {
		t.Fatalf("failing session start = %d, want 500", rFailSess.StatusCode)
	}

	// 5. Next session succeeds -> turn start fails for short (3-byte), partial, token-bearing, and timeout prompts.
	rOKSess := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
	var sessOut struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(rOKSess.Body).Decode(&sessOut)
	rOKSess.Body.Close()
	if rOKSess.StatusCode != http.StatusCreated || sessOut.SessionID == "" {
		t.Fatalf("session create = %d (%+v)", rOKSess.StatusCode, sessOut)
	}

	for _, prompt := range []string{shortPrompt, partialPrompt, tokenPrompt, timeoutPrompt} {
		rFailTurn := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions/"+sessOut.SessionID+"/turns", tok,
			fmt.Sprintf(`{"prompt":%q}`, prompt))
		rFailTurn.Body.Close()
		if rFailTurn.StatusCode != http.StatusInternalServerError {
			t.Fatalf("failing turn start for %q = %d, want 500", prompt, rFailTurn.StatusCode)
		}
	}

	// 6. Unexpected runtime exit logs session + adapter + reason=transport_closed.
	mu.Lock()
	h := activeHandle
	mu.Unlock()
	h.TriggerCrash()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(snapshotLogs(), "runtime process exited unexpectedly") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 7. DELETE /v1/mcp/configure logs cleared event.
	rDelMCP := bridgeHTTPReq(t, ts.URL, http.MethodDelete, "/v1/mcp/configure", tok, "")
	rDelMCP.Body.Close()
	if rDelMCP.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /v1/mcp/configure = %d, want 200", rDelMCP.StatusCode)
	}

	logs := snapshotLogs()
	for _, want := range []string{
		"session start failed: adapter=unknown action=console_assistant code=bad_request reason=invalid_request",
		"mcp configure rejected: code=bad_request reason=invalid_mcp_url",
		"mcp configured: tools=42",
		"session start failed: session=",
		"adapter=pi action=console_assistant mcp=true code=internal_error reason=runtime_rejected",
		"turn start failed: session=",
		"adapter=pi turn=",
		"reason=internal_error",
		"reason=runtime_rejected",
		"reason=timeout",
		"runtime process exited unexpectedly: session=",
		"reason=transport_closed",
		"mcp cleared: persistedRemoved=true",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("diagnostic logs missing %q:\n%s", want, logs)
		}
	}
	for _, forbidden := range []string{
		pairingCode,
		secretToken,
		secretURL,
		tok,
		unknownAdapter,
		"raw_handshake_detail",
		"pi get_state handshake failed",
		shortPrompt,
		partialPrompt,
		"payroll_secrets",
		"123-45-6789",
		tokenPrompt,
		tokenPromptTail,
		timeoutPrompt,
	} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("diagnostic logs leaked sensitive/raw value %q:\n%s", forbidden, logs)
		}
	}
}

func TestServerRejectsDuplicateSubjectKeysOnSessionAndTurnContext(t *testing.T) {
	rt := &fakeRuntime{id: "pi", displayName: "Pi Coding Agent", available: true}
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		Runtimes:       []Runtime{rt},
		PairingCode:    "CHB-DUPSUBJECTTESTCODE1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		_ = srv.Close(context.Background())
		ts.Close()
	}()

	tok := pairTestBridge(t, ts.URL, "CHB-DUPSUBJECTTESTCODE1234")

	dupContexts := []struct {
		name string
		raw  string
	}{
		{name: "null_then_object", raw: `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":null,"subject":{}}`},
		{name: "object_then_null", raw: `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{},"subject":null}`},
		{name: "case_folded_null_then_object", raw: `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","Subject":null,"subject":{}}`},
		{name: "secret_then_empty_object", raw: `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"password":"secret"},"subject":{}}`},
	}

	// 1. Session creation rejects duplicate top-level subject in both orders.
	for _, tc := range dupContexts {
		t.Run("session_create_"+tc.name, func(t *testing.T) {
			resp := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
				`{"adapter":"pi","action":"console_assistant","context":`+tc.raw+`}`)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("POST /v1/sessions (%s) = %d body=%s, want 400", tc.name, resp.StatusCode, string(body))
			}
		})
	}

	// 2. Session creation accepts omitted subject.
	rCreate := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
	var created struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(rCreate.Body).Decode(&created)
	rCreate.Body.Close()
	if rCreate.StatusCode != http.StatusCreated || created.SessionID == "" {
		t.Fatalf("POST /v1/sessions omitted subject = %d (%+v), want 201", rCreate.StatusCode, created)
	}

	// 3. Turn context updates reject duplicate top-level subject in both orders.
	for _, tc := range dupContexts {
		t.Run("turn_update_"+tc.name, func(t *testing.T) {
			resp := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions/"+created.SessionID+"/turns", tok,
				`{"prompt":"explain page","context":`+tc.raw+`}`)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("POST /v1/sessions/{id}/turns (%s) = %d body=%s, want 400", tc.name, resp.StatusCode, string(body))
			}
		})
	}

	// 4. Turn context update accepts omitted subject.
	rTurnOK := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions/"+created.SessionID+"/turns", tok,
		`{"prompt":"explain page","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
	turnBody, _ := io.ReadAll(rTurnOK.Body)
	rTurnOK.Body.Close()
	if rTurnOK.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /v1/sessions/{id}/turns omitted subject = %d body=%s, want 202", rTurnOK.StatusCode, string(turnBody))
	}
}
