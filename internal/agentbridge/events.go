package agentbridge

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	maxEvents   int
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

	isTerminalClose := ev.Type == EventSessionClosed
	for sub := range h.subs {
		if sub.evicted.Load() {
			continue
		}
		if !isTerminalClose {
			// Enforce ordinary item and byte caps strictly on non-terminal
			// events so the extra channel slot remains reserved for terminal
			// EventSessionClosed without evicting a full subscriber's backlog.
			if (sub.maxEvents > 0 && len(sub.ch) >= sub.maxEvents) || sub.queuedBytes+evSize > h.maxBytes {
				// Slow consumer exceeded item or byte budget: signal immediate
				// eviction without freeing its subscriber slot until the SSE
				// handler's Unsubscribe runs.
				sub.evicted.Store(true)
				sub.closeStop()
				continue
			}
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

// MaxEventBytes reports the maximum serialized size of a single BridgeEvent
// accepted by Publish before payload truncation would occur.
func (h *EventHub) MaxEventBytes() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxBytes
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
		// Allocate subBuf + 1 slots: ordinary events enforce subBuf while the
		// final slot is reserved strictly for terminal EventSessionClosed.
		ch:        make(chan BridgeEvent, subBuf+1),
		stopCh:    make(chan struct{}),
		maxEvents: subBuf,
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

type streamRedactorState struct {
	buf            string
	redactedPrefix int
}

// streamRedactor redacts all configured secrets across delta chunk boundaries
// by keeping bounded per-stream buffers (and any active overlapping redaction
// prefix length) and emitting text once no overlapping secret could still extend.
type streamRedactor struct {
	redactor secretRedactor
	streams  map[string]streamRedactorState
}

func newStreamRedactor(redactor secretRedactor) *streamRedactor {
	return &streamRedactor{
		redactor: redactor,
		streams:  make(map[string]streamRedactorState),
	}
}

// Delta returns redacted text safe to emit now while preserving bounded
// holdback for partial secret prefixes and active overlapping redaction spans.
func (r *streamRedactor) Delta(key, chunk string) string {
	st := r.streams[key]
	emit, rem, nextPrefix := r.redactor.scanStreamWithPrefix(st.buf+chunk, st.redactedPrefix, false)
	if rem == "" {
		delete(r.streams, key)
	} else {
		r.streams[key] = streamRedactorState{
			buf:            strings.Clone(rem),
			redactedPrefix: nextPrefix,
		}
	}
	return emit
}

// Flush releases any withheld tail for key (call on turn/item completion).
func (r *streamRedactor) Flush(key string) string {
	if r == nil {
		return ""
	}
	st, ok := r.streams[key]
	delete(r.streams, key)
	if !ok || st.buf == "" {
		return ""
	}
	emit, _, _ := r.redactor.scanStreamWithPrefix(st.buf, st.redactedPrefix, true)
	return emit
}

type streamFlushEntry struct {
	Key  string
	Text string
}

// FlushPrefix releases every withheld tail whose key starts with prefix in
// deterministic key-sorted order.
func (r *streamRedactor) FlushPrefix(prefix string) []streamFlushEntry {
	if r == nil || len(r.streams) == 0 {
		return nil
	}
	var out []streamFlushEntry
	for key, st := range r.streams {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			delete(r.streams, key)
			if st.buf != "" {
				if text, _, _ := r.redactor.scanStreamWithPrefix(st.buf, st.redactedPrefix, true); text != "" {
					out = append(out, streamFlushEntry{Key: key, Text: text})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b streamFlushEntry) int {
		return cmp.Compare(a.Key, b.Key)
	})
	return out
}

// Reset discards all buffered stream tails so keys cannot leak across turns or
// after session close.
func (r *streamRedactor) Reset() {
	if r == nil {
		return
	}
	clear(r.streams)
}

const (
	defaultOrderedEmitterMaxStreamingItems = 2048
	defaultOrderedEmitterMaxStreamingBytes = 4 * 1024 * 1024 // 4 MiB
	maxAdmittedToolLifecyclePerTurn        = 256

	toolCallIDHashPrefix         = "tool_sha256:"
	maxToolLifecycleIDBytes      = 128
	maxToolLifecycleNameBytes    = 128
	maxToolLifecycleTitleBytes   = 256
	maxToolLifecycleKindBytes    = 64
	maxToolLifecycleSummaryBytes = 1024
	maxToolLifecycleStatusBytes  = 64
)

type sanitizedToolLifecycle struct {
	ToolCallID string
	Name       string
	Title      string
	Kind       string
	Status     string
	Summary    string
}

func containsSecretRawOrJSON(redactor secretRedactor, s string) bool {
	if redactor.empty() || s == "" {
		return false
	}
	if redactor.containsMatch(s) {
		return true
	}
	if b, err := json.Marshal(s); err == nil && len(b) >= 2 {
		escaped := string(b[1 : len(b)-1])
		if escaped != s && redactor.containsMatch(escaped) {
			return true
		}
	}
	return false
}

// correlateToolCallID maps any raw runtime tool call ID injectively onto a
// bounded (<= maxToolLifecycleIDBytes) SSE correlation ID without ever leaking
// a configured secret. IDs within maxToolLifecycleIDBytes that do NOT begin
// with toolCallIDHashPrefix and contain NO configured secret (raw or JSON-escaped)
// are preserved verbatim; oversized IDs, IDs starting with the reserved prefix,
// and any ID containing a configured secret are hashed via full 32-byte SHA-256
// ("tool_sha256:<64-hex>", 76 bytes), keeping verbatim and hashed namespaces
// strictly disjoint and preventing downstream "[REDACTED]" collisions.
func correlateToolCallID(redactor secretRedactor, rawID string) string {
	if rawID == "" {
		return ""
	}
	if len(rawID) <= maxToolLifecycleIDBytes &&
		!strings.HasPrefix(rawID, toolCallIDHashPrefix) &&
		!containsSecretRawOrJSON(redactor, rawID) {
		return strings.Clone(rawID)
	}
	sum := sha256.Sum256([]byte(rawID))
	return toolCallIDHashPrefix + hex.EncodeToString(sum[:])
}

// sanitizeToolLifecyclePayload scrubs EVERY textual tool lifecycle field with
// redactor strictly BEFORE truncating to its per-field UTF-8 byte cap, and maps
// rawID injectively via correlateToolCallID BEFORE EnqueueCritical /
// EnqueueStreaming so multi-MB fields can never inflate queues, trigger SSE
// oversized-payload replacement, leak secrets in IDs, or slice a secret across
// a truncation boundary.
func sanitizeToolLifecyclePayload(redactor secretRedactor, rawID, name, title, kind, status, summary string) sanitizedToolLifecycle {
	return sanitizedToolLifecycle{
		ToolCallID: correlateToolCallID(redactor, rawID),
		Name:       truncateUTF8Bytes(redactor.scrubString(name), maxToolLifecycleNameBytes),
		Title:      truncateUTF8Bytes(redactor.scrubString(title), maxToolLifecycleTitleBytes),
		Kind:       truncateUTF8Bytes(redactor.scrubString(kind), maxToolLifecycleKindBytes),
		Status:     truncateUTF8Bytes(redactor.scrubString(status), maxToolLifecycleStatusBytes),
		Summary:    truncateUTF8Bytes(redactor.scrubString(summary), maxToolLifecycleSummaryBytes),
	}
}

func isToolAdmittedLocked(m map[[32]byte]bool, toolCallID string) bool {
	if toolCallID == "" || m == nil {
		return false
	}
	_, exists := m[sha256.Sum256([]byte(toolCallID))]
	return exists
}

// admitToolStartLocked bounds per-turn critical tool.started / tool.completed
// lifecycle tracking to at most maxAdmittedToolLifecyclePerTurn (256) distinct
// tool IDs stored as 32-byte SHA-256 digests (<= 8 KiB/turn). Returns true once
// per admitted tool ID; duplicates and tools past the cap return false.
func admitToolStartLocked(m *map[[32]byte]bool, toolCallID string) bool {
	if toolCallID == "" {
		return false
	}
	digest := sha256.Sum256([]byte(toolCallID))
	if *m == nil {
		*m = make(map[[32]byte]bool)
	}
	if _, exists := (*m)[digest]; exists {
		return false
	}
	if len(*m) >= maxAdmittedToolLifecyclePerTurn {
		return false
	}
	(*m)[digest] = false
	return true
}

// admitToolCompleteLocked admits a matching tool.completed for an open admitted
// tool (or a standalone tool.completed while under the 256-per-turn cap),
// retaining the completed digest in the map so total distinct tools per turn
// can never exceed maxAdmittedToolLifecyclePerTurn.
func admitToolCompleteLocked(m *map[[32]byte]bool, toolCallID string) bool {
	if toolCallID == "" {
		return false
	}
	digest := sha256.Sum256([]byte(toolCallID))
	if *m == nil {
		*m = make(map[[32]byte]bool)
	}
	if completed, exists := (*m)[digest]; exists {
		if completed {
			return false
		}
		(*m)[digest] = true
		return true
	}
	if len(*m) >= maxAdmittedToolLifecyclePerTurn {
		return false
	}
	(*m)[digest] = true
	return true
}

type orderedEmitItem struct {
	fn          func()
	done        chan struct{}
	streaming   bool
	approxBytes int
}

// orderedEventEmitter dispatches adapter EventSink callbacks in strict FIFO
// order on a single on-demand background goroutine so stdout readLoop never
// invokes user callbacks synchronously (preventing deadlock if a streaming or
// terminal Emit callback calls handle.Close()). The worker goroutine exits
// automatically when the queue empties, so zero-value handles never leak
// goroutines.
//
// Non-terminal streaming callbacks (EnqueueStreaming) are strictly bounded by
// both item count (default 2048) and aggregate queued payload bytes (default
// 4 MiB) and drop cleanly once either cap is reached so a slow sink cannot
// cause unbounded memory growth. Critical lifecycle/terminal callbacks
// (EnqueueCritical: turn.started, approvals, turn.completed, turn.failed,
// turn.cancelled, session.closed, retirement) always bypass the streaming drop
// cap so causal ordering and terminal delivery are never lost.
//
// Lock hierarchy: e.mu is strictly a leaf lock (never invokes fn or acquires
// any adapter mutex while held).
type orderedEventEmitter struct {
	mu                sync.Mutex
	queue             []orderedEmitItem
	streamingItems    int
	streamingBytes    int
	maxStreamingItems int // 0 => defaultOrderedEmitterMaxStreamingItems
	maxStreamingBytes int // 0 => defaultOrderedEmitterMaxStreamingBytes
	droppedStreaming  uint64
	running           bool
	lastCh            chan struct{}
}

// EnqueueStreaming appends a non-terminal streaming callback bounded by item
// and byte budgets. Returns (done, true) if queued, or (closedDone, false) if
// dropped because either cap would be exceeded. Safe to invoke while holding an
// adapter mutex because it never blocks or invokes fn synchronously.
func (e *orderedEventEmitter) EnqueueStreaming(approxBytes int, fn func()) (chan struct{}, bool) {
	done := make(chan struct{})
	if fn == nil {
		close(done)
		return done, true
	}
	if approxBytes < 1 {
		approxBytes = 1
	}
	e.mu.Lock()
	maxItems := e.maxStreamingItems
	if maxItems <= 0 {
		maxItems = defaultOrderedEmitterMaxStreamingItems
	}
	maxBytes := e.maxStreamingBytes
	if maxBytes <= 0 {
		maxBytes = defaultOrderedEmitterMaxStreamingBytes
	}
	if e.streamingItems+1 > maxItems || e.streamingBytes+approxBytes > maxBytes {
		e.droppedStreaming++
		e.mu.Unlock()
		close(done)
		return done, false
	}
	e.streamingItems++
	e.streamingBytes += approxBytes
	e.queue = append(e.queue, orderedEmitItem{
		fn:          fn,
		done:        done,
		streaming:   true,
		approxBytes: approxBytes,
	})
	e.lastCh = done
	startWorker := !e.running
	if startWorker {
		e.running = true
	}
	e.mu.Unlock()
	if startWorker {
		go e.drain()
	}
	return done, true
}

// EnqueueCritical appends a critical lifecycle or terminal callback to the FIFO
// queue, bypassing streaming drop caps so terminal/lifecycle events are never
// dropped. Safe to invoke while holding an adapter mutex because it never
// blocks or invokes fn synchronously.
func (e *orderedEventEmitter) EnqueueCritical(fn func()) chan struct{} {
	done := make(chan struct{})
	if fn == nil {
		close(done)
		return done
	}
	e.mu.Lock()
	e.queue = append(e.queue, orderedEmitItem{fn: fn, done: done})
	e.lastCh = done
	startWorker := !e.running
	if startWorker {
		e.running = true
	}
	e.mu.Unlock()
	if startWorker {
		go e.drain()
	}
	return done
}

func (e *orderedEventEmitter) drain() {
	for {
		e.mu.Lock()
		if len(e.queue) == 0 {
			e.running = false
			e.mu.Unlock()
			return
		}
		item := e.queue[0]
		e.queue[0] = orderedEmitItem{}
		e.queue = e.queue[1:]
		if item.streaming {
			e.streamingItems--
			e.streamingBytes -= item.approxBytes
			if e.streamingItems < 0 {
				e.streamingItems = 0
			}
			if e.streamingBytes < 0 {
				e.streamingBytes = 0
			}
		}
		if len(e.queue) == 0 {
			e.queue = nil
		} else if cap(e.queue) > 64 && len(e.queue)*4 < cap(e.queue) {
			compacted := make([]orderedEmitItem, len(e.queue))
			copy(compacted, e.queue)
			e.queue = compacted
		}
		e.mu.Unlock()

		func() {
			defer close(item.done)
			item.fn()
		}()
	}
}

// LastDone returns the completion channel for the most recently enqueued
// callback, or nil if no callback has been enqueued yet.
func (e *orderedEventEmitter) LastDone() <-chan struct{} {
	e.mu.Lock()
	ch := e.lastCh
	e.mu.Unlock()
	return ch
}

// WaitDrained blocks until all callbacks enqueued prior to this call (and any
// queued while draining) have completed. NEVER call WaitDrained from
// handle.Close() because an Emit callback may invoke handle.Close() synchronously.
func (e *orderedEventEmitter) WaitDrained() {
	for {
		e.mu.Lock()
		ch := e.lastCh
		e.mu.Unlock()
		if ch == nil {
			return
		}
		<-ch
		e.mu.Lock()
		if e.lastCh == ch && len(e.queue) == 0 {
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
	}
}
