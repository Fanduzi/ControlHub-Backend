package agentbridge

import "sync"

type eventSubscription struct {
	ch chan BridgeEvent
}

// EventHub maintains a per-session monotonically sequenced bounded ring buffer
// and fans out live BridgeEvents to SSE subscribers without replay/live races.
type EventHub struct {
	mu     sync.Mutex
	ring   []BridgeEvent
	start  int
	count  int
	seq    uint64
	closed bool
	subs   map[*eventSubscription]struct{}
}

// NewEventHub constructs an EventHub retaining up to capacity recent events.
func NewEventHub(capacity int) *EventHub {
	if capacity <= 0 {
		capacity = DefaultEventBufferSize
	}
	return &EventHub{
		ring: make([]BridgeEvent, capacity),
		subs: make(map[*eventSubscription]struct{}),
	}
}

// Publish assigns the next monotonic seq, stores the event in the ring buffer,
// and delivers it non-blockingly to all active subscribers.
func (h *EventHub) Publish(ev BridgeEvent) (BridgeEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return BridgeEvent{}, false
	}

	h.seq++
	ev.Seq = h.seq
	if h.count < len(h.ring) {
		h.ring[(h.start+h.count)%len(h.ring)] = ev
		h.count++
	} else {
		h.ring[h.start] = ev
		h.start = (h.start + 1) % len(h.ring)
	}

	for sub := range h.subs {
		select {
		case sub.ch <- ev:
		default:
			// Slow consumer: disconnect it so the client can reconnect with afterSeq.
			delete(h.subs, sub)
			close(sub.ch)
		}
	}
	return ev, true
}

// Subscribe atomically snapshots buffered events with seq > afterSeq and, if
// the hub is still open, registers a live subscriber channel so zero events can
// be missed or duplicated across the replay/live boundary.
func (h *EventHub) Subscribe(afterSeq uint64) (replay []BridgeEvent, sub *eventSubscription, closed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for i := 0; i < h.count; i++ {
		ev := h.ring[(h.start+i)%len(h.ring)]
		if ev.Seq > afterSeq {
			replay = append(replay, ev)
		}
	}
	if h.closed {
		return replay, nil, true
	}

	subBuf := len(h.ring)
	if subBuf < 64 {
		subBuf = 64
	}
	sub = &eventSubscription{
		ch: make(chan BridgeEvent, subBuf),
	}
	h.subs[sub] = struct{}{}
	return replay, sub, false
}

// Unsubscribe detaches a live subscriber and closes its channel.
func (h *EventHub) Unsubscribe(sub *eventSubscription) {
	if sub == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[sub]; ok {
		delete(h.subs, sub)
		close(sub.ch)
	}
}

// Close marks the hub closed and closes all live subscriber channels after any
// already-buffered events (such as session.closed) have been enqueued.
func (h *EventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for sub := range h.subs {
		delete(h.subs, sub)
		close(sub.ch)
	}
}
