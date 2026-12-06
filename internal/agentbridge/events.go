package agentbridge

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
)

const (
	maxSubscribersPerSession  = 4
	defaultEventRingBytes     = 2 << 20
	defaultSSESubscriberBatch = 64
)

type eventSubscription struct {
	ch       chan BridgeEvent
	chOnce   sync.Once
	stopCh   chan struct{}
	stopOnce sync.Once
	evicted  atomic.Bool
}

func (s *eventSubscription) closeCh()   { s.chOnce.Do(func() { close(s.ch) }) }
func (s *eventSubscription) closeStop() { s.stopOnce.Do(func() { close(s.stopCh) }) }

// EventHub maintains a per-session monotonically sequenced bounded ring buffer
// and fans out live BridgeEvents to SSE subscribers without replay/live races.
type EventHub struct {
	mu       sync.Mutex
	ring     []BridgeEvent
	start    int
	count    int
	seq      uint64
	maxBytes int
	bytes    int
	closed   bool
	subs     map[*eventSubscription]struct{}
}

func NewEventHub(capacity int) *EventHub {
	if capacity <= 0 {
		capacity = DefaultEventBufferSize
	}
	return &EventHub{
		ring:     make([]BridgeEvent, capacity),
		maxBytes: defaultEventRingBytes,
		subs:     make(map[*eventSubscription]struct{}),
	}
}

func bridgeEventSize(ev BridgeEvent) int {
	return len(ev.Payload) + len(ev.TurnID) + len(ev.SessionID) + len(ev.Type) + 64
}

func (h *EventHub) Publish(ev BridgeEvent) (BridgeEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return BridgeEvent{}, false
	}
	if bridgeEventSize(ev) > h.maxBytes {
		ev.Payload = json.RawMessage(`{"truncated":true}`)
	}
	h.seq++
	ev.Seq = h.seq
	h.bytes += bridgeEventSize(ev)
	if h.count == len(h.ring) {
		h.bytes -= bridgeEventSize(h.ring[h.start])
		h.start = (h.start + 1) % len(h.ring)
		h.count--
	}
	h.ring[(h.start+h.count)%len(h.ring)] = ev
	h.count++
	for h.count > 1 && h.bytes > h.maxBytes {
		h.bytes -= bridgeEventSize(h.ring[h.start])
		h.ring[h.start] = BridgeEvent{}
		h.start = (h.start + 1) % len(h.ring)
		h.count--
	}
	for sub := range h.subs {
		if sub.evicted.Load() {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			sub.evicted.Store(true)
			sub.closeStop()
		}
	}
	return ev, true
}

func (h *EventHub) IsClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *EventHub) Subscribe(afterSeq uint64) (replay []BridgeEvent, sub *eventSubscription, closed bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if afterSeq > h.seq {
		return nil, nil, false, fmt.Errorf("%w: afterSeq %d exceeds current sequence %d", ErrBadRequest, afterSeq, h.seq)
	}
	if h.count > 0 && afterSeq > 0 && afterSeq+1 < h.ring[h.start].Seq {
		return nil, nil, true, ErrReplayGap
	}
	for i := 0; i < h.count; i++ {
		if ev := h.ring[(h.start+i)%len(h.ring)]; ev.Seq > afterSeq {
			replay = append(replay, ev)
		}
	}
	if h.closed {
		return replay, nil, true, nil
	}
	if len(h.subs) >= maxSubscribersPerSession {
		return nil, nil, false, ErrRateLimited
	}
	sub = &eventSubscription{
		ch:     make(chan BridgeEvent, max(len(h.ring), defaultSSESubscriberBatch)),
		stopCh: make(chan struct{}),
	}
	h.subs[sub] = struct{}{}
	return replay, sub, false, nil
}

func (h *EventHub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *EventHub) Unsubscribe(sub *eventSubscription) {
	if sub == nil {
		return
	}
	h.mu.Lock()
	delete(h.subs, sub)
	sub.closeStop()
	sub.closeCh()
	h.mu.Unlock()
}

func (h *EventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for sub := range h.subs {
		sub.closeCh()
	}
}

type deltaPayload struct {
	Delta string `json:"delta"`
}

func emitTurnStarted(cb SessionCallbacks, sessionID, turnID string) {
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: EventTurnStarted,
		Payload: mustMarshalPayload(map[string]any{"turnId": turnID}),
	})
}

func emitDelta(cb SessionCallbacks, sessionID, turnID string, typ EventType, source, delta string) {
	if delta == "" {
		return
	}
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: typ, StreamSource: source,
		Payload: mustMarshalPayload(deltaPayload{Delta: delta}),
	})
}

func emitToolStarted(cb SessionCallbacks, r secretRedactor, sessionID, turnID, id, name, title, kind string) {
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: EventToolStarted,
		Payload: mustMarshalPayload(struct {
			ToolCallID string `json:"toolCallId"`
			Name       string `json:"name"`
			Title      string `json:"title,omitempty"`
			Kind       string `json:"kind,omitempty"`
		}{
			truncateText(r.scrubString(id), 128), truncateText(r.scrubString(name), 128),
			truncateText(r.scrubString(title), 256), truncateText(r.scrubString(kind), 64),
		}),
	})
}

func emitToolProgress(cb SessionCallbacks, r secretRedactor, sessionID, turnID, id, msg string) {
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: EventToolProgress,
		Payload: mustMarshalPayload(struct {
			ToolCallID string `json:"toolCallId"`
			Message    string `json:"message"`
		}{truncateText(r.scrubString(id), 128), truncateText(r.scrubString(msg), 512)}),
	})
}

func emitToolCompleted(cb SessionCallbacks, r secretRedactor, sessionID, turnID, id, name, status, summary string) {
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: EventToolCompleted,
		Payload: mustMarshalPayload(struct {
			ToolCallID string `json:"toolCallId"`
			Name       string `json:"name,omitempty"`
			Status     string `json:"status"`
			Summary    string `json:"summary,omitempty"`
		}{
			truncateText(r.scrubString(id), 128), truncateText(r.scrubString(name), 128),
			status, truncateText(r.scrubString(summary), 512),
		}),
	})
}

func emitTurnCompleted(cb SessionCallbacks, sessionID, turnID, stopReason string) {
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: EventTurnCompleted,
		Payload: mustMarshalPayload(struct {
			TurnID     string `json:"turnId"`
			StopReason string `json:"stopReason,omitempty"`
		}{turnID, stopReason}),
	})
}

func emitTurnFailed(cb SessionCallbacks, sessionID, turnID, code, msg string) {
	cb.Emit(BridgeEvent{
		SessionID: sessionID, TurnID: turnID, Type: EventTurnFailed,
		Payload: mustMarshalPayload(map[string]any{"turnId": turnID, "code": code, "message": msg}),
	})
}

func flushStreamEvents(sessionID, turnID string, sr *streamRedactor) []BridgeEvent {
	var out []BridgeEvent
	for _, e := range sr.FlushPrefix("reasoning") {
		out = append(out, BridgeEvent{
			SessionID: sessionID, TurnID: turnID, Type: EventReasoningDelta,
			StreamSource: e.Key, Payload: mustMarshalPayload(deltaPayload{Delta: e.Text}),
		})
	}
	if tail := sr.Flush("message"); tail != "" {
		out = append(out, BridgeEvent{
			SessionID: sessionID, TurnID: turnID, Type: EventMessageDelta,
			StreamSource: "message", Payload: mustMarshalPayload(deltaPayload{Delta: tail}),
		})
	}
	sr.Reset()
	return out
}
