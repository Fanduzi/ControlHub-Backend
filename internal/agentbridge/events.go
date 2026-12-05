package agentbridge

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

const (
	maxSubscribersPerSession  = 4
	defaultEventRingBytes     = 2 << 20
	defaultSSESubscriberBatch = 64
)

type eventSubscription struct {
	ch          chan BridgeEvent
	chOnce      sync.Once
	stopCh      chan struct{}
	stopOnce    sync.Once
	evicted     atomic.Bool
	queuedBytes int
}

func (s *eventSubscription) closeCh() {
	s.chOnce.Do(func() {
		close(s.ch)
	})
}

func (s *eventSubscription) closeStop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
}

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
	closedCh chan struct{}
}

// NewEventHub constructs an EventHub retaining up to capacity recent events.
func NewEventHub(capacity int) *EventHub {
	if capacity <= 0 {
		capacity = DefaultEventBufferSize
	}
	return &EventHub{
		ring:     make([]BridgeEvent, capacity),
		maxBytes: defaultEventRingBytes,
		subs:     make(map[*eventSubscription]struct{}),
		closedCh: make(chan struct{}),
	}
}

func bridgeEventSize(ev BridgeEvent) int {
	return len(ev.Payload) + len(ev.TurnID) + len(ev.SessionID) + len(ev.Type) + 64
}

// Publish assigns the next monotonic seq, enforces the single-event and total
// ring byte budgets, stores the event in the ring buffer, and delivers it
// non-blockingly to subscribers within each subscriber's retained byte budget.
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
	evSize := bridgeEventSize(ev)
	h.storeLocked(ev)

	for sub := range h.subs {
		if sub.evicted.Load() {
			continue
		}
		if sub.queuedBytes+evSize > h.maxBytes {
			// Slow consumer exceeded byte budget: signal immediate eviction without
			// freeing its subscriber slot until the SSE handler's Unsubscribe runs.
			sub.evicted.Store(true)
			sub.closeStop()
			continue
		}
		select {
		case sub.ch <- ev:
			sub.queuedBytes += evSize
		default:
			// Slow consumer filled channel capacity: evict immediately without
			// freeing the slot until the SSE handler exits and calls Unsubscribe.
			sub.evicted.Store(true)
			sub.closeStop()
		}
	}
	return ev, true
}

// AckRead credits back the byte budget for one event dequeued by an SSE subscriber.
func (h *EventHub) AckRead(sub *eventSubscription, ev BridgeEvent) {
	if sub == nil {
		return
	}
	evSize := bridgeEventSize(ev)
	h.mu.Lock()
	if _, ok := h.subs[sub]; ok {
		sub.queuedBytes -= evSize
		if sub.queuedBytes < 0 {
			sub.queuedBytes = 0
		}
	}
	h.mu.Unlock()
}

// IsClosed reports whether the EventHub has been closed.
func (h *EventHub) IsClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *EventHub) storeLocked(ev BridgeEvent) {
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
}

// Subscribe atomically snapshots buffered events with seq > afterSeq and, if
// the hub is still open, registers a live subscriber channel so zero events can
// be missed or duplicated across the replay/live boundary.
// It fails closed with ErrBadRequest if afterSeq > currentSeq, ErrReplayGap if
// afterSeq predates evicted events, or ErrRateLimited if subscriber cap is hit.
func (h *EventHub) Subscribe(afterSeq uint64) (replay []BridgeEvent, sub *eventSubscription, closed bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if afterSeq > h.seq {
		return nil, nil, false, fmt.Errorf("%w: afterSeq %d exceeds current sequence %d", ErrBadRequest, afterSeq, h.seq)
	}
	if h.count > 0 {
		oldest := h.ring[h.start].Seq
		if afterSeq > 0 && afterSeq+1 < oldest {
			return nil, nil, true, ErrReplayGap
		}
	}
	for i := 0; i < h.count; i++ {
		ev := h.ring[(h.start+i)%len(h.ring)]
		if ev.Seq > afterSeq {
			replay = append(replay, ev)
		}
	}
	if h.closed {
		return replay, nil, true, nil
	}
	if len(h.subs) >= maxSubscribersPerSession {
		return nil, nil, false, ErrRateLimited
	}

	subBuf := len(h.ring)
	if subBuf < defaultSSESubscriberBatch {
		subBuf = defaultSSESubscriberBatch
	}
	sub = &eventSubscription{
		ch:     make(chan BridgeEvent, subBuf),
		stopCh: make(chan struct{}),
	}
	h.subs[sub] = struct{}{}
	return replay, sub, false, nil
}

// SubscriberCount reports current live subscriber count (used by tests).
func (h *EventHub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Unsubscribe detaches a live subscriber, freeing its subscriber slot and
// closing its channels.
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

// Close marks the hub closed and closes all live subscriber event channels
// after any already-buffered events (such as session.closed) have been enqueued
// so handlers drain cleanly through the terminal session.closed event.
func (h *EventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	close(h.closedCh)
	for sub := range h.subs {
		sub.closeCh()
	}
}

// streamRedactor redacts all configured secrets across delta chunk boundaries
// by withholding a trailing window of maxSecretLen-1 bytes until the next chunk.
type streamRedactor struct {
	redactor secretRedactor
	keep     int
	streams  map[string]string
}

func newStreamRedactor(redactor secretRedactor) *streamRedactor {
	keep := redactor.maxLen - 1
	if keep < 0 {
		keep = 0
	}
	return &streamRedactor{
		redactor: redactor,
		keep:     keep,
		streams:  make(map[string]string),
	}
}

// Delta returns redacted text safe to emit now, scrubbing across chunk
// boundaries BEFORE slicing the trailing window and respecting UTF-8 rune edges.
func (r *streamRedactor) Delta(key, chunk string) string {
	if r.keep == 0 {
		return r.redactor.scrubString(chunk)
	}
	buf := r.redactor.scrubString(r.streams[key] + chunk)
	if len(buf) <= r.keep {
		r.streams[key] = buf
		return ""
	}
	flushLen := len(buf) - r.keep
	for flushLen > 0 && !utf8.RuneStart(buf[flushLen]) {
		flushLen--
	}
	if flushLen <= 0 {
		r.streams[key] = buf
		return ""
	}
	out := buf[:flushLen]
	r.streams[key] = buf[flushLen:]
	return out
}

// Flush releases any withheld tail for key (call on turn/item completion).
func (r *streamRedactor) Flush(key string) string {
	buf := r.streams[key]
	delete(r.streams, key)
	if buf == "" {
		return ""
	}
	return r.redactor.scrubString(buf)
}

// FlushPrefix releases every withheld tail whose key starts with prefix.
func (r *streamRedactor) FlushPrefix(prefix string) map[string]string {
	out := make(map[string]string)
	for key, buf := range r.streams {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			delete(r.streams, key)
			if buf != "" {
				out[key] = r.redactor.scrubString(buf)
			}
		}
	}
	return out
}
