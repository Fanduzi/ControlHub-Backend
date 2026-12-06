package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	maxJSONRPCLineBytes         = 4 << 20 // 4 MiB max NDJSON line size
	maxStderrCaptureBytes       = 8 << 10 // 8 KiB bounded stderr tail
	maxOutboundFrames           = 64      // bounded writer queue depth
	defaultRPCInitTimeout       = 15 * time.Second
	defaultShutdownGrace        = 2 * time.Second
	maxConcurrentServerRequests = 16
)

var (
	errLineTooLong              = errors.New("jsonrpc line exceeds maximum allowed size")
	errInvalidJSONRPCVersion    = errors.New("unsupported jsonrpc version")
	errMalformedRPCResponse     = errors.New("malformed json-rpc response")
	errDuplicateRPCRequestID    = errors.New("duplicate in-flight json-rpc server request id")
	errTransportClosed          = errors.New("stdio json-rpc transport closed")
	errWriteQueueFull           = errors.New("stdio json-rpc outbound queue is full")
	approvalReplyEnqueueTimeout = 5 * time.Second
)

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

type rpcWireMessage struct {
	JSONRPC json.RawMessage `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

type rpcRequestMetaKey struct{}
type rpcRequestSeqKey struct{}
type rpcResponderKey struct{}
type rpcReplyHandleKey struct{}

type rpcRespondFunc func(ctx context.Context, result any, rErr *rpcError) error

// rpcSendReservation represents one pre-reserved slot in stdioRPCClient.outCh
// so callers can perform an atomic state check + non-blocking enqueue under
// their own mutex without risking deadlock against writeLoop or readLoop.
type rpcSendReservation struct {
	client   *stdioRPCClient
	fallback bool
	released atomic.Bool
}

// Release returns an unused send reservation token. Safe to call multiple times
// or on a nil reservation (no-op once consumed by EnqueueReserved).
func (r *rpcSendReservation) Release() {
	if r == nil || !r.released.CompareAndSwap(false, true) {
		return
	}
	if r.fallback {
		r.client.sendMu.Lock()
		if r.client.fallbackReserved > 0 {
			r.client.fallbackReserved--
		}
		r.client.sendMu.Unlock()
		return
	}
	r.client.returnSendSlot()
}

type rpcReplyHandle interface {
	Reserve(ctx context.Context) (*rpcSendReservation, error)
	SendReserved(ctx context.Context, res *rpcSendReservation, result any, rErr *rpcError) error
	Send(ctx context.Context, result any, rErr *rpcError) error
}

type rpcWriteFrame struct {
	data         []byte
	releaseReqID string
}

type inFlightReqEntry struct {
	flushing  bool
	flushedCh chan struct{}
	closeOnce sync.Once
}

func (e *inFlightReqEntry) closeFlushed() {
	if e != nil && e.flushedCh != nil {
		e.closeOnce.Do(func() {
			close(e.flushedCh)
		})
	}
}

type stdioRPCReplyHandle struct {
	client   *stdioRPCClient
	rawID    json.RawMessage
	idKey    string
	replied  *atomic.Bool
	enqueued *atomic.Bool
}

func (h *stdioRPCReplyHandle) Reserve(ctx context.Context) (*rpcSendReservation, error) {
	return h.client.ReserveSend(ctx)
}

func (h *stdioRPCReplyHandle) SendReserved(ctx context.Context, res *rpcSendReservation, result any, rErr *rpcError) error {
	defer res.Release()
	if !h.replied.CompareAndSwap(false, true) {
		return nil
	}
	var frame []byte
	var err error
	if rErr != nil {
		frame, err = h.client.marshalReplyError(h.rawID, rErr.Code, rErr.Message)
	} else {
		frame, err = h.client.marshalReplyResult(h.rawID, result)
	}
	if err != nil {
		return err
	}
	err = h.client.enqueueReservedWithRelease(ctx, res, frame, h.idKey)
	if err == nil && h.enqueued != nil {
		h.enqueued.Store(true)
	}
	return err
}

func (h *stdioRPCReplyHandle) Send(ctx context.Context, result any, rErr *rpcError) error {
	if !h.replied.CompareAndSwap(false, true) {
		return nil
	}
	var err error
	if rErr != nil {
		err = h.client.replyErrorCtxWithRelease(ctx, h.rawID, h.idKey, rErr.Code, rErr.Message)
	} else {
		err = h.client.replyResultCtxWithRelease(ctx, h.rawID, h.idKey, result)
	}
	if err == nil && h.enqueued != nil {
		h.enqueued.Store(true)
	}
	return err
}

func rpcReplyHandleFromCtx(ctx context.Context) rpcReplyHandle {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(rpcReplyHandleKey{}).(rpcReplyHandle)
	return h
}

func rpcRequestMeta(ctx context.Context) any {
	if ctx == nil {
		return nil
	}
	return ctx.Value(rpcRequestMetaKey{})
}

func rpcRequestSeq(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	seq, ok := ctx.Value(rpcRequestSeqKey{}).(uint64)
	return seq, ok
}

func rpcResponder(ctx context.Context) rpcRespondFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(rpcResponderKey{}).(rpcRespondFunc)
	return fn
}

type rpcRequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *rpcError)
type rpcNotificationHandler func(method string, params json.RawMessage)
type rpcNotificationSeqHandler func(seq uint64, method string, params json.RawMessage)

type stdioRPCConfig struct {
	Command              string
	Args                 []string
	Dir                  string
	Env                  []string
	Redactor             secretRedactor
	ShutdownGrace        time.Duration
	MaxLineBytes         int
	AllowOmitted         bool // Codex omits "jsonrpc" key; ACP requires strict "2.0".
	OnNotification       rpcNotificationHandler
	OnNotificationSeq    rpcNotificationSeqHandler // Optional receive-sequence-aware notification callback.
	OnRequestPrepare     func(method string) any   // Runs synchronously in stdout reader before goroutine spawn.
	OnRequest            rpcRequestHandler
	OnExit               func(err error)
	StartWatcherOverride func(pid int) (<-chan bool, func(), bool) // Optional test hook overriding startLeaderExitWatcher.
}

// stdioRPCClient manages a single direct child subprocess speaking NDJSON
// JSON-RPC 2.0 over stdin/stdout, with bounded redacted stderr capture and
// POSIX-safe Unix process-group teardown that reaps the leader only after the
// entire process group is dead.
type stdioRPCClient struct {
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	stdoutRead    io.Closer
	stderrRead    io.Closer
	redactor      secretRedactor
	shutdownGrace time.Duration
	maxLineBytes  int
	allowOmitted  bool
	stderrBuf     *redactedTailBuffer

	onNotification    rpcNotificationHandler
	onNotificationSeq rpcNotificationSeqHandler
	onRequestPrepare  func(method string) any
	onRequest         rpcRequestHandler
	onExit            func(err error)

	writeCh          chan rpcWriteFrame
	outCh            chan []byte
	sendSlots        chan struct{}
	sendMu           sync.Mutex
	fallbackReserved int
	writeErr         error

	nextID  atomic.Int64
	recvSeq atomic.Uint64

	mu              sync.Mutex
	closing         bool
	explicitClose   bool
	transportFailed bool
	closed          bool
	exitErr         error
	pending         map[string]chan rpcCallResult
	drainedPending  map[string]struct{}
	inFlightReqIDs  map[string]*inFlightReqEntry
	clientCtx       context.Context
	clientCancel    context.CancelFunc
	reqSem          chan struct{}
	reqWG           sync.WaitGroup

	closingCh                 chan struct{}
	closingChOnce             sync.Once
	stdinCloseOnce            sync.Once
	stdinCloseDone            chan struct{}
	writerDone                chan struct{}
	readDone                  chan struct{}
	stderrDone                chan struct{}
	stopWatch                 func()
	watchDone                 chan struct{}
	useFallbackWait           bool
	fallbackWaitDone          chan struct{}
	fallbackWaitErr           error
	done                      chan struct{} // closed once teardown finishes reaping and draining
	teardownOnce              sync.Once
	exitOnce                  sync.Once
	writerWG                  sync.WaitGroup
	beforeStartCallCommitLock func() // Optional test hook invoked right before c.mu.Lock in startCallReserved.
	beforeEnqueueReservedLock func() // Optional test hook invoked right before c.mu.Lock in EnqueueReserved.
	beforeTerminateChild      func() // Optional test hook invoked in teardown right before terminateAndReapChild.
}

func startStdioRPCClient(cfg stdioRPCConfig) (*stdioRPCClient, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("subprocess command must not be empty")
	}
	maxLine := cfg.MaxLineBytes
	if maxLine <= 0 {
		maxLine = maxJSONRPCLineBytes
	}
	grace := cfg.ShutdownGrace
	if grace <= 0 {
		grace = defaultShutdownGrace
	}

	// Explicit pipes: the parent closes its child-side ends right after Start so
	// cmd.Wait can run immediately instead of waiting for inherited pipe EOF.
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open child stdin pipe: %w", err)
	}
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		return nil, fmt.Errorf("open child stdout pipe: %w", err)
	}
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, fmt.Errorf("open child stderr pipe: %w", err)
	}

	// Launch directly without any shell invocation.
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	cmd.Stdin = stdinRead
	cmd.Stdout = stdoutWrite
	cmd.Stderr = stderrWrite
	configureChildProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{stdinRead, stdinWrite, stdoutRead, stdoutWrite, stderrRead, stderrWrite} {
			_ = f.Close()
		}
		return nil, fmt.Errorf("start subprocess: %s", cfg.Redactor.scrubString(err.Error()))
	}
	if err := attachChildProcessGroup(cmd); err != nil {
		for _, f := range []*os.File{stdinRead, stdinWrite, stdoutRead, stdoutWrite, stderrRead, stderrWrite} {
			_ = f.Close()
		}
		return nil, fmt.Errorf("attach subprocess process group: %s", cfg.Redactor.scrubString(err.Error()))
	}
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()
	_ = stderrWrite.Close()

	clientCtx, clientCancel := context.WithCancel(context.Background())
	c := &stdioRPCClient{
		cmd:               cmd,
		stdin:             stdinWrite,
		stdoutRead:        stdoutRead,
		stderrRead:        stderrRead,
		redactor:          cfg.Redactor,
		shutdownGrace:     grace,
		maxLineBytes:      maxLine,
		allowOmitted:      cfg.AllowOmitted,
		stderrBuf:         newRedactedTailBuffer(maxStderrCaptureBytes, cfg.Redactor),
		onNotification:    cfg.OnNotification,
		onNotificationSeq: cfg.OnNotificationSeq,
		onRequestPrepare:  cfg.OnRequestPrepare,
		onRequest:         cfg.OnRequest,
		onExit:            cfg.OnExit,
		writeCh:           make(chan rpcWriteFrame, maxOutboundFrames),
		sendSlots:         makeSendSlots(maxOutboundFrames),
		pending:           make(map[string]chan rpcCallResult),
		inFlightReqIDs:    make(map[string]*inFlightReqEntry),
		clientCtx:         clientCtx,
		clientCancel:      clientCancel,
		reqSem:            make(chan struct{}, maxConcurrentServerRequests),
		closingCh:         make(chan struct{}),
		stdinCloseDone:    make(chan struct{}),
		writerDone:        make(chan struct{}),
		readDone:          make(chan struct{}),
		stderrDone:        make(chan struct{}),
		watchDone:         make(chan struct{}),
		done:              make(chan struct{}),
	}

	// Complete ALL lifecycle bookkeeping (leader-exit watcher wiring and writer
	// WaitGroup registration) BEFORE launching any worker goroutine that could
	// observe an immediate child exit and invoke teardown().
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	watcherFn := startLeaderExitWatcher
	if cfg.StartWatcherOverride != nil {
		watcherFn = cfg.StartWatcherOverride
	}
	watchCh, stopWatch, watchSupported := watcherFn(pid)
	c.stopWatch = stopWatch
	if !watchSupported || watchCh == nil {
		close(c.watchDone)
		c.useFallbackWait = true
		c.fallbackWaitDone = make(chan struct{})
	}
	c.writerWG.Add(1)

	go c.writeLoop()

	go func() {
		defer close(c.stderrDone)
		defer c.stderrBuf.Close()
		defer func() { _ = stderrRead.Close() }()
		_, _ = io.Copy(c.stderrBuf, stderrRead)
	}()

	if watchSupported && watchCh != nil {
		go func() {
			defer close(c.watchDone)
			select {
			case exited := <-watchCh:
				if exited {
					// Give readLoop a short bounded window to drain any already-buffered
					// stdout frames (e.g. an invalid-jsonrpc-version reply flushed right
					// before exit) before stamping errTransportClosed.
					drainTimer := time.NewTimer(50 * time.Millisecond)
					select {
					case <-c.readDone:
					case <-c.closingCh:
					case <-drainTimer.C:
					}
					drainTimer.Stop()
					// Leader exited unexpectedly (even if an idle descendant still holds
					// stdout/stderr open). Fail transport and tear down the full PGID.
					c.failTransport(errTransportClosed)
					go c.teardown(context.Background(), false, errTransportClosed)
				}
			case <-c.closingCh:
			}
		}()
	} else if c.useFallbackWait {
		// Single-owner fallback exit monitor when startLeaderExitWatcher is
		// unavailable or failed: this goroutine exclusively owns cmd.Wait() so
		// leader exit still triggers teardown even if a descendant holds stdout
		// open, while teardown uses Go stdlib Process.Signal/Kill (internally
		// serialized against cmd.Wait) and joins <-c.fallbackWaitDone.
		go func() {
			waitErr := c.cmd.Wait()
			releaseChildProcessGroup(c.cmd)
			c.mu.Lock()
			c.fallbackWaitErr = waitErr
			c.mu.Unlock()
			close(c.fallbackWaitDone)

			select {
			case <-c.closingCh:
				return
			default:
			}
			drainTimer := time.NewTimer(50 * time.Millisecond)
			select {
			case <-c.readDone:
			case <-c.closingCh:
			case <-drainTimer.C:
			}
			drainTimer.Stop()
			select {
			case <-c.closingCh:
				return
			default:
			}
			c.failTransport(errTransportClosed)
			go c.teardown(context.Background(), false, errTransportClosed)
		}()
	}

	go func() {
		defer close(c.readDone)
		defer func() { _ = stdoutRead.Close() }()
		c.readLoop(stdoutRead)
	}()

	return c, nil
}

func isProtocolCauseError(err error) bool {
	return errors.Is(err, errInvalidJSONRPCVersion) ||
		errors.Is(err, errMalformedRPCResponse) ||
		errors.Is(err, errDuplicateRPCRequestID)
}

// teardown is the single sync.Once-guarded shutdown and reaping path. It kills
// the entire Unix process group BEFORE calling cmd.Wait(), preventing both
// orphan descendants and stale-PGID reuse.
func (c *stdioRPCClient) teardown(ctx context.Context, explicitClose bool, causeErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !explicitClose {
		c.mu.Lock()
		if !c.explicitClose {
			c.transportFailed = true
			if causeErr != nil && (c.exitErr == nil || (isProtocolCauseError(causeErr) && errors.Is(c.exitErr, errTransportClosed))) {
				c.exitErr = causeErr
			}
		}
		c.mu.Unlock()
	}
	c.teardownOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		if !explicitClose {
			if !c.explicitClose {
				c.transportFailed = true
			}
			if causeErr != nil && (c.exitErr == nil || (isProtocolCauseError(causeErr) && errors.Is(c.exitErr, errTransportClosed))) {
				c.exitErr = causeErr
			}
		} else if !c.transportFailed {
			c.explicitClose = true
		}
		c.mu.Unlock()

		c.signalClosing()
		if c.clientCancel != nil {
			c.clientCancel()
		}
		// Close stdin asynchronously so a stalled Windows anonymous pipe Close()
		// (golang/go#64482) can never deadlock ahead of Job Object termination.
		stdinDone := c.closeStdinNonBlocking()
		if explicitClose {
			timer := time.NewTimer(50 * time.Millisecond)
			select {
			case <-stdinDone:
				timer.Stop()
			case <-timer.C:
			}
		}
		// Stop and join the non-reaping leader watcher before reaping via cmd.Wait.
		if c.stopWatch != nil {
			c.stopWatch()
		}
		if c.watchDone != nil {
			<-c.watchDone
		}

		if hook := c.beforeTerminateChild; hook != nil {
			hook()
		}
		var waitErr error
		if c.cmd != nil {
			if c.useFallbackWait {
				waitErr = c.terminateFallbackWaitChild(ctx)
			} else {
				waitErr = terminateAndReapChild(ctx, c.cmd, c.shutdownGrace)
				releaseChildProcessGroup(c.cmd)
			}
		}

		drainWait := func(ch <-chan struct{}, closer io.Closer) {
			if ch == nil {
				return
			}
			select {
			case <-ch:
				return
			case <-time.After(500 * time.Millisecond):
				if closer != nil {
					_ = closer.Close()
				}
				<-ch
			}
		}
		drainWait(c.readDone, c.stdoutRead)
		drainWait(c.stderrDone, c.stderrRead)

		finalErr := causeErr
		if finalErr == nil {
			finalErr = c.buildExitError(waitErr)
		}

		c.mu.Lock()
		c.closed = true
		if c.exitErr == nil {
			c.exitErr = finalErr
		}
		finalErr = c.exitErr
		pending := c.pending
		c.pending = make(map[string]chan rpcCallResult)
		c.clearInFlightReqIDsLocked()
		c.mu.Unlock()

		c.reqWG.Wait()
		c.writerWG.Wait()
		select {
		case <-stdinDone:
		case <-time.After(200 * time.Millisecond):
		}

		failPending(pending, finalErr)
		close(c.done)
	})

	// Invoke onExit strictly OUTSIDE teardownOnce.Do so a concurrent Close()
	// caller (e.g. an ACP prompt worker holding h.turnWG) never deadlocks
	// waiting on teardownOnce while onExit waits on h.turnWG.Wait().
	// If a transport failure already occurred before a racing explicit Close(),
	// onExit MUST still run (asynchronously from explicit Close so a prompt
	// worker holding h.turnWG never self-deadlocks on handleProcessExit).
	if c.onExit != nil {
		c.mu.Lock()
		shouldNotifyExit := c.transportFailed || (!explicitClose && !c.explicitClose)
		finalErr := c.exitErr
		c.mu.Unlock()
		if shouldNotifyExit {
			if explicitClose {
				go c.exitOnce.Do(func() {
					c.onExit(finalErr)
				})
			} else {
				c.exitOnce.Do(func() {
					c.onExit(finalErr)
				})
			}
		}
	}
}

func (c *stdioRPCClient) signalClosing() {
	c.closingChOnce.Do(func() {
		close(c.closingCh)
	})
}

// closeStdinNonBlocking closes c.stdin at most once inside a dedicated
// goroutine so a blocked Windows anonymous pipe WriteFile/Close (golang/go#64482)
// can never deadlock failTransport or teardown ahead of Job Object termination.
func (c *stdioRPCClient) closeStdinNonBlocking() <-chan struct{} {
	c.mu.Lock()
	if c.stdinCloseDone == nil {
		c.stdinCloseDone = make(chan struct{})
	}
	done := c.stdinCloseDone
	c.mu.Unlock()

	c.stdinCloseOnce.Do(func() {
		if c.stdin == nil {
			close(done)
			return
		}
		go func() {
			defer close(done)
			_ = c.stdin.Close()
		}()
	})
	return done
}

func failPending(pending map[string]chan rpcCallResult, err error) {
	for _, ch := range pending {
		select {
		case ch <- rpcCallResult{err: err}:
		default:
			// A response was already delivered; never block shutdown on it.
		}
	}
}

func (c *stdioRPCClient) childPipesStillOpen() bool {
	if c.readDone != nil {
		select {
		case <-c.readDone:
		default:
			return true
		}
	}
	if c.stderrDone != nil {
		select {
		case <-c.stderrDone:
		default:
			return true
		}
	}
	return false
}

func (c *stdioRPCClient) terminateFallbackWaitChild(ctx context.Context) error {
	grace := c.shutdownGrace
	if grace <= 0 {
		grace = defaultShutdownGrace
	}
	select {
	case <-c.fallbackWaitDone:
		terminateFallbackChildGroup(c.cmd, grace, c.childPipesStillOpen())
		c.mu.Lock()
		err := c.fallbackWaitErr
		c.mu.Unlock()
		return err
	default:
	}

	if c.cmd != nil && c.cmd.Process != nil {
		if runtime.GOOS != "windows" {
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
			timer := time.NewTimer(grace)
			select {
			case <-c.fallbackWaitDone:
				timer.Stop()
				terminateFallbackChildGroup(c.cmd, grace, c.childPipesStillOpen())
				c.mu.Lock()
				err := c.fallbackWaitErr
				c.mu.Unlock()
				return err
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		_ = c.cmd.Process.Kill()
	}
	<-c.fallbackWaitDone
	terminateFallbackChildGroup(c.cmd, grace, c.childPipesStillOpen())
	c.mu.Lock()
	err := c.fallbackWaitErr
	c.mu.Unlock()
	return err
}

func (c *stdioRPCClient) buildExitError(waitErr error) error {
	// Never embed raw child stderr in errors returned toward HTTP/SSE callers;
	// redacted stderr remains accessible locally via c.Stderr().
	if waitErr == nil {
		return errTransportClosed
	}
	return fmt.Errorf("%w: agent subprocess exited unexpectedly", errTransportClosed)
}

func (c *stdioRPCClient) Stderr() string {
	return c.stderrBuf.String()
}

// TransportErr returns the recorded transport/protocol error if the transport
// has failed or closed unexpectedly (nil while healthy or after explicit user
// Close without prior transport failure).
func (c *stdioRPCClient) TransportErr() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transportFailed {
		if c.exitErr != nil {
			return c.exitErr
		}
		return errTransportClosed
	}
	if c.closed && !c.explicitClose {
		if c.exitErr != nil {
			return c.exitErr
		}
		return errTransportClosed
	}
	return nil
}

// WaitReadDone waits boundedly for readLoop to finish draining any buffered
// stdout frames (such as an invalid-jsonrpc-version reply flushed right before
// child exit) so terminal error classification does not overtake readLoop.
func (c *stdioRPCClient) WaitReadDone(timeout time.Duration) {
	if c == nil || c.readDone == nil {
		return
	}
	select {
	case <-c.readDone:
		return
	default:
	}
	if timeout <= 0 {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.readDone:
	case <-timer.C:
	}
}

// startCall registers a pending call and enqueues its frame synchronously,
// returning the response channel so callers can return before the reply arrives.
func (c *stdioRPCClient) startCall(ctx context.Context, method string, params any) (string, <-chan rpcCallResult, error) {
	id := c.nextID.Add(1)
	key := "n:" + strconv.FormatInt(id, 10)
	resCh := make(chan rpcCallResult, 1)

	c.mu.Lock()
	if c.closed || c.closing || c.transportFailed {
		err := c.exitErr
		if err == nil {
			err = errTransportClosed
		} else if !errors.Is(err, errTransportClosed) {
			err = fmt.Errorf("%w: %w", errTransportClosed, err)
		}
		c.mu.Unlock()
		return "", nil, err
	}
	c.pending[key] = resCh
	c.mu.Unlock()

	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	if err := c.writeJSON(ctx, msg); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return "", nil, err
	}
	return key, resCh, nil
}

// startCallReserved registers a pending call and enqueues its JSON-RPC request
// frame non-blockingly using a pre-reserved send slot from ReserveSend,
// consuming/releasing res so callers can revalidate turn ownership and enqueue
// atomically under their own mutex without blocking on a full outCh.
// Caller ctx.Err() and transport state are rechecked inside ONE c.mu critical
// section immediately before placing frame on c.outCh so an expired ctx never
// registers a pending call or transmits on the wire.
func (c *stdioRPCClient) startCallReserved(ctx context.Context, res *rpcSendReservation, method string, params any) (string, <-chan rpcCallResult, error) {
	defer res.Release()
	if res == nil || res.client != c {
		return "", nil, errors.New("missing rpc send reservation")
	}
	id := c.nextID.Add(1)
	key := "n:" + strconv.FormatInt(id, 10)
	resCh := make(chan rpcCallResult, 1)

	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		return "", nil, fmt.Errorf("marshal json-rpc request: %w", err)
	}
	frame := append(encoded, '\n')

	if !res.released.CompareAndSwap(false, true) {
		return "", nil, errors.New("rpc send reservation already consumed")
	}
	releaseToken := func() {
		if res.fallback {
			c.sendMu.Lock()
			if c.fallbackReserved > 0 {
				c.fallbackReserved--
			}
			c.sendMu.Unlock()
			return
		}
		c.returnSendSlot()
	}

	if hook := c.beforeStartCallCommitLock; hook != nil {
		hook()
	}

	c.mu.Lock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			releaseToken()
			return "", nil, err
		}
	}
	if c.closed || c.closing || c.transportFailed {
		tErr := c.exitErr
		if tErr == nil {
			tErr = errTransportClosed
		} else if !errors.Is(tErr, errTransportClosed) {
			tErr = fmt.Errorf("%w: %w", errTransportClosed, tErr)
		}
		c.mu.Unlock()
		releaseToken()
		return "", nil, tErr
	}

	if res.fallback {
		c.sendMu.Lock()
		if c.fallbackReserved > 0 {
			c.fallbackReserved--
		}
		if c.tryPushFrameLocked(frame, "") {
			c.pending[key] = resCh
			c.sendMu.Unlock()
			c.mu.Unlock()
			return key, resCh, nil
		}
		c.sendMu.Unlock()
		c.mu.Unlock()
		return "", nil, errWriteQueueFull
	}

	if c.tryPushFrameLocked(frame, "") {
		c.pending[key] = resCh
		c.mu.Unlock()
		return key, resCh, nil
	}
	c.mu.Unlock()
	c.returnSendSlot()
	return "", nil, errWriteQueueFull
}

func (c *stdioRPCClient) cancelPending(key string) {
	if key == "" {
		return
	}
	c.mu.Lock()
	delete(c.pending, key)
	c.mu.Unlock()
}

// failCorrelatedPendingAndTransport atomically removes the correlated pending
// call AND records transportFailed + exitErr (along with failing remaining
// pending calls) inside ONE c.mu critical section so a racing leader-exit
// watcher can never overwrite a protocol error cause with errTransportClosed.
func (c *stdioRPCClient) failCorrelatedPendingAndTransport(rawID json.RawMessage, err error) bool {
	key, idErr := canonicalRPCID(rawID)
	if idErr != nil {
		return false
	}
	c.mu.Lock()
	ch, ok := c.pending[key]
	if !ok {
		// Only promote a late buffered protocol error if key genuinely belonged
		// to a pending call previously drained by failTransport (never unmatched IDs).
		if _, wasPending := c.drainedPending[key]; wasPending &&
			isProtocolCauseError(err) &&
			c.transportFailed && !c.explicitClose &&
			errors.Is(c.exitErr, errTransportClosed) {
			delete(c.drainedPending, key)
			c.exitErr = err
			c.mu.Unlock()
			return true
		}
		c.mu.Unlock()
		return false
	}
	delete(c.pending, key)
	c.closed = true
	if !c.explicitClose {
		c.transportFailed = true
	}
	if c.exitErr == nil || (isProtocolCauseError(err) && errors.Is(c.exitErr, errTransportClosed)) {
		c.exitErr = err
	}
	restPending := c.pending
	c.pending = make(map[string]chan rpcCallResult)
	c.mu.Unlock()

	c.signalClosing()
	if c.clientCancel != nil {
		c.clientCancel()
	}
	select {
	case ch <- rpcCallResult{err: err}:
	default:
	}
	failPending(restPending, err)
	c.closeStdinNonBlocking()
	return true
}

func (c *stdioRPCClient) failCorrelatedPending(rawID json.RawMessage, err error) bool {
	key, idErr := canonicalRPCID(rawID)
	if idErr != nil {
		return false
	}
	c.mu.Lock()
	ch, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
	}
	c.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- rpcCallResult{err: err}:
	default:
	}
	return true
}

func (c *stdioRPCClient) Call(ctx context.Context, method string, params any, out any) error {
	key, resCh, err := c.startCall(ctx, method, params)
	if err != nil {
		return err
	}

	decodeResult := func(res rpcCallResult) error {
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 && !bytes.Equal(bytes.TrimSpace(res.result), []byte("null")) {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	}

	select {
	case res := <-resCh:
		return decodeResult(res)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.done:
		// Drain any response that arrived right before transport shutdown.
		select {
		case res := <-resCh:
			return decodeResult(res)
		default:
		}
		c.mu.Lock()
		err := c.exitErr
		delete(c.pending, key)
		c.mu.Unlock()
		if err == nil {
			err = errTransportClosed
		}
		return err
	}
}

func (c *stdioRPCClient) Notify(ctx context.Context, method string, params any) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if c.clientCtx.Err() != nil {
		return errTransportClosed
	}
	sendCtx := c.clientCtx
	if ctx != nil {
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithCancel(c.clientCtx)
		stop := context.AfterFunc(ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}
	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	err := c.writeJSON(sendCtx, msg)
	if err != nil {
		if ctx != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, context.Canceled) {
				return ctxErr
			}
		}
		if c.clientCtx.Err() != nil && errors.Is(err, context.Canceled) {
			return errTransportClosed
		}
	}
	return err
}

func (c *stdioRPCClient) replyResult(rawID json.RawMessage, result any) error {
	return c.replyResultCtx(c.clientCtx, rawID, result)
}

func (c *stdioRPCClient) replyResultCtx(ctx context.Context, rawID json.RawMessage, result any) error {
	return c.replyResultCtxWithRelease(ctx, rawID, "", result)
}

func (c *stdioRPCClient) replyResultCtxWithRelease(ctx context.Context, rawID json.RawMessage, releaseReqID string, result any) error {
	if result == nil {
		result = map[string]any{}
	}
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{
		JSONRPC: "2.0",
		ID:      rawID,
		Result:  result,
	}
	return c.writeJSONLinkedWithRelease(ctx, msg, releaseReqID)
}

func (c *stdioRPCClient) replyError(rawID json.RawMessage, code int, message string) error {
	return c.replyErrorCtx(c.clientCtx, rawID, code, message)
}

func (c *stdioRPCClient) replyErrorCtx(ctx context.Context, rawID json.RawMessage, code int, message string) error {
	return c.replyErrorCtxWithRelease(ctx, rawID, "", code, message)
}

func (c *stdioRPCClient) replyErrorCtxWithRelease(ctx context.Context, rawID json.RawMessage, releaseReqID string, code int, message string) error {
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcError        `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      rawID,
		Error: rpcError{
			Code:    code,
			Message: c.redactor.scrubString(message),
		},
	}
	return c.writeJSONLinkedWithRelease(ctx, msg, releaseReqID)
}

func (c *stdioRPCClient) writeJSONLinked(ctx context.Context, v any) error {
	return c.writeJSONLinkedWithRelease(ctx, v, "")
}

func (c *stdioRPCClient) writeJSONLinkedWithRelease(ctx context.Context, v any, releaseReqID string) error {
	if ctx != nil && ctx != c.clientCtx {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if c.clientCtx != nil && c.clientCtx.Err() != nil {
		return errTransportClosed
	}
	sendCtx := c.clientCtx
	if sendCtx == nil {
		sendCtx = context.Background()
	}
	if ctx != nil && ctx != c.clientCtx {
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithCancel(sendCtx)
		stop := context.AfterFunc(ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}
	err := c.writeJSONWithRelease(sendCtx, v, releaseReqID)
	if err != nil {
		if ctx != nil && ctx != c.clientCtx {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, context.Canceled) {
				return ctxErr
			}
		}
		if c.clientCtx != nil && c.clientCtx.Err() != nil && errors.Is(err, context.Canceled) {
			return errTransportClosed
		}
	}
	return err
}

func (c *stdioRPCClient) marshalReplyResult(rawID json.RawMessage, result any) ([]byte, error) {
	if result == nil {
		result = map[string]any{}
	}
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{
		JSONRPC: "2.0",
		ID:      rawID,
		Result:  result,
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal json-rpc reply: %w", err)
	}
	return append(encoded, '\n'), nil
}

func (c *stdioRPCClient) marshalReplyError(rawID json.RawMessage, code int, message string) ([]byte, error) {
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcError        `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      rawID,
		Error: rpcError{
			Code:    code,
			Message: c.redactor.scrubString(message),
		},
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal json-rpc error reply: %w", err)
	}
	return append(encoded, '\n'), nil
}

func makeSendSlots(n int) chan struct{} {
	if n <= 0 {
		n = maxOutboundFrames
	}
	slots := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		slots <- struct{}{}
	}
	return slots
}

func (c *stdioRPCClient) outboundLenCap() (int, int) {
	if c.writeCh != nil {
		return len(c.writeCh), cap(c.writeCh)
	}
	return len(c.outCh), cap(c.outCh)
}

func (c *stdioRPCClient) clearInFlightReqIDsLocked() {
	for _, entry := range c.inFlightReqIDs {
		entry.closeFlushed()
	}
	clear(c.inFlightReqIDs)
}

func (c *stdioRPCClient) tryPushFrameLocked(frame []byte, releaseReqID string) bool {
	if c.writeCh != nil {
		select {
		case c.writeCh <- rpcWriteFrame{data: frame, releaseReqID: releaseReqID}:
			return true
		default:
			return false
		}
	}
	select {
	case c.outCh <- frame:
		if releaseReqID != "" {
			if entry := c.inFlightReqIDs[releaseReqID]; entry != nil {
				delete(c.inFlightReqIDs, releaseReqID)
				entry.closeFlushed()
			}
		}
		return true
	default:
		return false
	}
}

func (c *stdioRPCClient) initSendSlots() {
	curLen, capOut := c.outboundLenCap()
	if capOut <= 0 {
		capOut = maxOutboundFrames
	}
	slots := make(chan struct{}, capOut)
	avail := capOut - curLen
	for i := 0; i < avail; i++ {
		slots <- struct{}{}
	}
	c.sendSlots = slots
}

func (c *stdioRPCClient) returnSendSlot() {
	if c.sendSlots == nil {
		return
	}
	select {
	case c.sendSlots <- struct{}{}:
	default:
	}
}

// ReserveSend waits (without holding any adapter mutex) until one send slot in
// c.outCh is reserved or ctx / the transport closes. The returned reservation
// guarantees EnqueueReserved will never block.
func (c *stdioRPCClient) ReserveSend(ctx context.Context) (*rpcSendReservation, error) {
	if ctx != nil && ctx != c.clientCtx {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if c.clientCtx != nil && c.clientCtx.Err() != nil {
		return nil, errTransportClosed
	}
	sendCtx := c.clientCtx
	if sendCtx == nil {
		sendCtx = context.Background()
	}
	if ctx != nil && ctx != c.clientCtx {
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithCancel(sendCtx)
		stop := context.AfterFunc(ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}
	if err := sendCtx.Err(); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errTransportClosed
	}
	c.mu.Lock()
	if c.closed || c.closing || c.transportFailed {
		c.mu.Unlock()
		return nil, errTransportClosed
	}
	c.mu.Unlock()

	mapWaitErr := func(err error) error {
		if ctx != nil && ctx != c.clientCtx {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, context.Canceled) {
				return ctxErr
			}
		}
		if c.clientCtx != nil && c.clientCtx.Err() != nil && errors.Is(err, context.Canceled) {
			return errTransportClosed
		}
		return err
	}

	if c.sendSlots != nil {
		select {
		case <-c.sendSlots:
			res := &rpcSendReservation{client: c}
			// Re-verify transport is still open after acquiring slot.
			c.mu.Lock()
			closed := c.closed || c.closing || c.transportFailed
			c.mu.Unlock()
			if closed {
				res.Release()
				return nil, errTransportClosed
			}
			return res, nil
		case <-sendCtx.Done():
			return nil, mapWaitErr(sendCtx.Err())
		case <-c.closingCh:
			return nil, errTransportClosed
		case <-c.writerDone:
			c.mu.Lock()
			wErr := c.writeErr
			c.mu.Unlock()
			if wErr != nil {
				return nil, wErr
			}
			return nil, errTransportClosed
		case <-c.done:
			return nil, errTransportClosed
		}
	}

	// Direct-struct test fallback when writeLoop/sendSlots were not initialized:
	// reserve virtual capacity against cap(c.outCh) and wake promptly if a test
	// goroutine drains c.outCh manually or ctx/transport terminates.
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		c.mu.Lock()
		closed := c.closed || c.closing || c.transportFailed
		c.mu.Unlock()
		if closed {
			return nil, errTransportClosed
		}
		c.sendMu.Lock()
		curLen, capOut := c.outboundLenCap()
		if curLen+c.fallbackReserved < capOut {
			c.fallbackReserved++
			c.sendMu.Unlock()
			return &rpcSendReservation{client: c, fallback: true}, nil
		}
		c.sendMu.Unlock()

		if ticker == nil {
			ticker = time.NewTicker(1 * time.Millisecond)
		}
		select {
		case <-sendCtx.Done():
			return nil, mapWaitErr(sendCtx.Err())
		case <-c.closingCh:
			return nil, errTransportClosed
		case <-c.writerDone:
			c.mu.Lock()
			wErr := c.writeErr
			c.mu.Unlock()
			if wErr != nil {
				return nil, wErr
			}
			return nil, errTransportClosed
		case <-c.done:
			return nil, errTransportClosed
		case <-ticker.C:
		}
	}
}

// EnqueueReserved non-blockingly enqueues frame using a slot obtained from
// ReserveSend. Safe to invoke while holding an adapter mutex because it never
// blocks on c.outCh and c.mu is strictly a leaf lock. If ctx is non-nil and
// already canceled/expired when c.mu is acquired, the reservation is released
// cleanly without placing frame on c.outCh.
func (c *stdioRPCClient) EnqueueReserved(ctx context.Context, res *rpcSendReservation, frame []byte) error {
	return c.enqueueReservedWithRelease(ctx, res, frame, "")
}

func (c *stdioRPCClient) enqueueReservedWithRelease(ctx context.Context, res *rpcSendReservation, frame []byte, releaseReqID string) error {
	if res == nil || res.client != c {
		return errors.New("missing rpc send reservation")
	}
	if !res.released.CompareAndSwap(false, true) {
		return errors.New("rpc send reservation already consumed")
	}
	releaseToken := func() {
		if res.fallback {
			c.sendMu.Lock()
			if c.fallbackReserved > 0 {
				c.fallbackReserved--
			}
			c.sendMu.Unlock()
			return
		}
		c.returnSendSlot()
	}

	if hook := c.beforeEnqueueReservedLock; hook != nil {
		hook()
	}

	// Hold c.mu across ctx.Err(), closed-check, AND guaranteed non-blocking
	// outbound send so EnqueueReserved never sends on an expired ctx or returns
	// nil after teardown marks c.closing=true.
	c.mu.Lock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			releaseToken()
			return err
		}
	}
	if c.closed || c.closing || c.transportFailed {
		c.mu.Unlock()
		releaseToken()
		return errTransportClosed
	}

	if res.fallback {
		c.sendMu.Lock()
		if c.fallbackReserved > 0 {
			c.fallbackReserved--
		}
		if c.tryPushFrameLocked(frame, releaseReqID) {
			c.sendMu.Unlock()
			c.mu.Unlock()
			return nil
		}
		c.sendMu.Unlock()
		c.mu.Unlock()
		return errWriteQueueFull
	}

	if c.tryPushFrameLocked(frame, releaseReqID) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	c.returnSendSlot()
	return errWriteQueueFull
}

// replyErrorNonBlockingForRequest validates that idKey is not already in flight
// in c.inFlightReqIDs, reserves idKey across the outbound write-queue lifetime
// (when writeCh is active), and enqueues a JSON-RPC error frame non-blockingly.
// Returns false when a duplicate in-flight ID is detected, marshaling fails, or
// the outbound queue is full on a live transport (fatal). When the transport is
// ALREADY closed/closing/failed (e.g. during post-leader-exit buffered stdout
// drain), it returns true so readLoop continues draining buffered stdout to EOF.
func (c *stdioRPCClient) replyErrorNonBlockingForRequest(rawID json.RawMessage, idKey string, code int, message string) bool {
	frame, err := c.marshalReplyError(rawID, code, message)
	if err != nil {
		c.failTransport(err)
		go c.teardown(context.Background(), false, err)
		return false
	}

	for {
		c.mu.Lock()
		if c.closed || c.closing || c.transportFailed {
			c.mu.Unlock()
			return true
		}
		if idKey != "" {
			if c.inFlightReqIDs == nil {
				c.inFlightReqIDs = make(map[string]*inFlightReqEntry)
			}
			if existing := c.inFlightReqIDs[idKey]; existing != nil {
				if !existing.flushing {
					c.mu.Unlock()
					c.failTransport(errDuplicateRPCRequestID)
					go c.teardown(context.Background(), false, errDuplicateRPCRequestID)
					return false
				}
				waitCh := existing.flushedCh
				c.mu.Unlock()
				select {
				case <-waitCh:
					continue
				case <-c.closingCh:
					return true
				}
			}
		}
		if c.sendSlots != nil {
			select {
			case <-c.sendSlots:
			default:
				c.mu.Unlock()
				c.failTransport(errWriteQueueFull)
				go c.teardown(context.Background(), false, errWriteQueueFull)
				return false
			}
		}
		var entry *inFlightReqEntry
		if c.writeCh != nil && idKey != "" {
			entry = &inFlightReqEntry{}
			c.inFlightReqIDs[idKey] = entry
		}
		if !c.tryPushFrameLocked(frame, idKey) {
			if entry != nil && c.inFlightReqIDs[idKey] == entry {
				delete(c.inFlightReqIDs, idKey)
				entry.closeFlushed()
			}
			c.mu.Unlock()
			c.returnSendSlot()
			c.failTransport(errWriteQueueFull)
			go c.teardown(context.Background(), false, errWriteQueueFull)
			return false
		}
		c.mu.Unlock()
		return true
	}
}

// writeJSON enqueues one frame for the dedicated writer goroutine. A stalled
// child pipe can only block that goroutine, never Call/Notify/Close callers.
func (c *stdioRPCClient) writeJSON(ctx context.Context, v any) error {
	return c.writeJSONWithRelease(ctx, v, "")
}

func (c *stdioRPCClient) writeJSONWithRelease(ctx context.Context, v any, releaseReqID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Honor already-canceled/expired contexts deterministically BEFORE select
	// so Go's pseudo-random select cannot enqueue a frame on a pre-canceled ctx.
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal json-rpc message: %w", err)
	}
	frame := append(encoded, '\n')

	if c.sendSlots != nil {
		res, err := c.ReserveSend(ctx)
		if err != nil {
			return err
		}
		return c.enqueueReservedWithRelease(ctx, res, frame, releaseReqID)
	}

	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return errTransportClosed
	}
	c.mu.Unlock()

	if c.writeCh != nil {
		select {
		case c.writeCh <- rpcWriteFrame{data: frame, releaseReqID: releaseReqID}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-c.closingCh:
			return errTransportClosed
		case <-c.writerDone:
			c.mu.Lock()
			wErr := c.writeErr
			c.mu.Unlock()
			if wErr != nil {
				return wErr
			}
			return errTransportClosed
		case <-c.done:
			return errTransportClosed
		}
	}

	select {
	case c.outCh <- frame:
		if releaseReqID != "" {
			c.mu.Lock()
			if entry := c.inFlightReqIDs[releaseReqID]; entry != nil {
				delete(c.inFlightReqIDs, releaseReqID)
				entry.closeFlushed()
			}
			c.mu.Unlock()
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closingCh:
		return errTransportClosed
	case <-c.writerDone:
		c.mu.Lock()
		wErr := c.writeErr
		c.mu.Unlock()
		if wErr != nil {
			return wErr
		}
		return errTransportClosed
	case <-c.done:
		return errTransportClosed
	}
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

func (c *stdioRPCClient) writeLoop() {
	defer close(c.writerDone)
	defer c.writerWG.Done()
	for {
		var frame rpcWriteFrame
		if c.writeCh != nil {
			select {
			case <-c.closingCh:
				return
			case <-c.done:
				return
			case frame = <-c.writeCh:
			}
		} else {
			select {
			case <-c.closingCh:
				return
			case <-c.done:
				return
			case data := <-c.outCh:
				frame = rpcWriteFrame{data: data}
			}
		}
		c.returnSendSlot()
		select {
		case <-c.closingCh:
			return
		default:
		}
		var err error
		var flushingEntry *inFlightReqEntry
		if frame.releaseReqID != "" && len(frame.data) > 1 && frame.data[len(frame.data)-1] == '\n' {
			// Phase 1 (flushing == false): write the complete NDJSON reply body
			// WITHOUT the terminating '\n'. Any incoming duplicate request with
			// frame.releaseReqID sees flushing == false and fails closed
			// immediately with errDuplicateRPCRequestID.
			err = writeAll(c.stdin, frame.data[:len(frame.data)-1])
			if err == nil {
				// Phase 2 (flushing == true): mark the entry flushing BEFORE
				// writing the final '\n'. A stalled '\n' write keeps flushedCh
				// open so no duplicate request can dispatch while '\n' is
				// unwritten, while legitimate immediate peer reuse after
				// reading '\n' awaits flushedCh until writeAll("\n") completes
				// and releases the ID cleanly.
				c.mu.Lock()
				flushingEntry = c.inFlightReqIDs[frame.releaseReqID]
				if flushingEntry != nil {
					flushingEntry.flushing = true
					if flushingEntry.flushedCh == nil {
						flushingEntry.flushedCh = make(chan struct{})
					}
				}
				c.mu.Unlock()

				err = writeAll(c.stdin, frame.data[len(frame.data)-1:])
				if err == nil && flushingEntry != nil {
					c.mu.Lock()
					if c.inFlightReqIDs[frame.releaseReqID] == flushingEntry {
						delete(c.inFlightReqIDs, frame.releaseReqID)
					}
					c.mu.Unlock()
					flushingEntry.closeFlushed()
				}
			}
		} else {
			err = writeAll(c.stdin, frame.data)
			if err == nil && frame.releaseReqID != "" {
				c.mu.Lock()
				if entry := c.inFlightReqIDs[frame.releaseReqID]; entry != nil {
					delete(c.inFlightReqIDs, frame.releaseReqID)
					entry.closeFlushed()
				}
				c.mu.Unlock()
			}
		}
		if err != nil {
			wErr := fmt.Errorf("%w: write json-rpc message: %w", errTransportClosed, err)
			c.mu.Lock()
			if c.writeErr == nil {
				c.writeErr = wErr
			}
			closing := c.closing
			if !closing && !c.explicitClose {
				c.transportFailed = true
				if c.exitErr == nil {
					c.exitErr = wErr
				}
			}
			if flushingEntry != nil {
				if c.inFlightReqIDs[frame.releaseReqID] == flushingEntry {
					delete(c.inFlightReqIDs, frame.releaseReqID)
				}
				flushingEntry.closeFlushed()
			}
			c.mu.Unlock()
			c.closeStdinNonBlocking()
			if !closing {
				c.failTransport(wErr)
				go c.teardown(context.Background(), false, wErr)
			}
			return
		}
	}
}

func (c *stdioRPCClient) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.closing = true
	if !c.transportFailed {
		c.explicitClose = true
	}
	c.mu.Unlock()

	c.teardown(ctx, true, nil)

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
	}
	return nil
}

func (c *stdioRPCClient) readLoop(stdout io.Reader) {
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := readBoundedLine(br, c.maxLineBytes)
		if errors.Is(err, errLineTooLong) {
			c.failTransport(errLineTooLong)
			go c.teardown(context.Background(), false, errLineTooLong)
			return
		}
		if len(bytes.TrimSpace(line)) > 0 {
			if c.handleLine(line) {
				return
			}
		}
		if err != nil {
			readErr := errTransportClosed
			if !errors.Is(err, io.EOF) {
				readErr = fmt.Errorf("%w: read json-rpc stream: %w", errTransportClosed, err)
			}
			c.failTransport(readErr)
			go c.teardown(context.Background(), false, readErr)
			return
		}
	}
}

// failTransport deterministically fails every pending call after a framing or
// transport error so callers never hang until their own context deadline.
func (c *stdioRPCClient) failTransport(err error) {
	c.mu.Lock()
	c.closed = true
	if !c.explicitClose {
		c.transportFailed = true
	}
	pending := c.pending
	if len(pending) > 0 {
		if c.drainedPending == nil {
			c.drainedPending = make(map[string]struct{}, len(pending))
		}
		for k := range pending {
			c.drainedPending[k] = struct{}{}
		}
	}
	c.pending = make(map[string]chan rpcCallResult)
	c.clearInFlightReqIDsLocked()
	if c.exitErr == nil || (isProtocolCauseError(err) && errors.Is(c.exitErr, errTransportClosed)) {
		c.exitErr = err
	}
	c.mu.Unlock()
	c.signalClosing()
	if c.clientCancel != nil {
		c.clientCancel()
	}
	failPending(pending, err)
	c.closeStdinNonBlocking()
}

func (c *stdioRPCClient) hasPending() bool {
	c.mu.Lock()
	n := len(c.pending)
	c.mu.Unlock()
	return n > 0
}

func (c *stdioRPCClient) handleLine(line []byte) (fatal bool) {
	msg, err := parseRPCMessage(line, c.allowOmitted)
	if err != nil {
		if errors.Is(err, errInvalidJSONRPCVersion) && msg != nil {
			if msg.Method != "" {
				if hasExplicitRPCID(msg.ID) {
					if idKey, idErr := canonicalRequestRPCID(msg.ID); idErr == nil {
						if !c.replyErrorNonBlockingForRequest(msg.ID, idKey, -32600, "Invalid Request: unsupported jsonrpc version") {
							return true
						}
					}
				}
				// Notifications with unsupported/missing jsonrpc version are ignored.
				return false
			}
			if hasRPCID(msg.ID) {
				protoErr := fmt.Errorf("%w: %w", errMalformedRPCResponse, err)
				if c.failCorrelatedPendingAndTransport(msg.ID, protoErr) {
					go c.teardown(context.Background(), false, protoErr)
					return true
				}
			}
		} else if errors.Is(err, errMalformedRPCResponse) && msg != nil {
			if hasRPCID(msg.ID) {
				protoErr := fmt.Errorf("%w: %w", errMalformedRPCResponse, err)
				if c.failCorrelatedPendingAndTransport(msg.ID, protoErr) {
					go c.teardown(context.Background(), false, protoErr)
					return true
				}
			}
		} else if rawID, ok := extractUniqueResponseIDBestEffort(line); ok {
			// Best-effort safe correlation for any malformed JSON-RPC response or
			// mixed method+(result|error) frame rejected early by strict envelope
			// validation that still carries a single unambiguous exact-case "id"
			// and clean EOF after '}'.
			if c.failCorrelatedPending(rawID, fmt.Errorf("%w: %v", errMalformedRPCResponse, err)) {
				return false
			}
		}
		// Fail closed on syntactically broken, ID-less, unmatched malformed, or
		// trailing-garbage frames while pending RPC calls exist so callers never
		// hang indefinitely.
		if c.hasPending() {
			malErr := fmt.Errorf("%w: %v", errMalformedRPCResponse, err)
			c.failTransport(malErr)
			go c.teardown(context.Background(), false, malErr)
			return true
		}
		return false
	}

	hasReqID := hasExplicitRPCID(msg.ID)
	hasRespID := hasRPCID(msg.ID)
	hasMethod := msg.Method != ""

	switch {
	case hasMethod && hasReqID:
		// Server/Agent Request: dispatch in a bounded goroutine so waiting on
		// interactive approvals never blocks incoming notifications or cancels.
		rawID := append(json.RawMessage(nil), bytes.TrimSpace(msg.ID)...)
		rawParams := append(json.RawMessage(nil), msg.Params...)
		method := msg.Method
		idKey, idErr := canonicalRequestRPCID(rawID)
		if idErr != nil {
			malErr := fmt.Errorf("%w: %v", errMalformedRPCResponse, idErr)
			c.failTransport(malErr)
			go c.teardown(context.Background(), false, malErr)
			return true
		}

		// Reject duplicate in-flight server-request IDs strictly BEFORE dispatch
		// or concurrency-busy replies so ambiguous concurrent requests on a
		// shared JSON-RPC id can never spawn duplicate approvals or colliding replies.
		var entry *inFlightReqEntry
		for {
			c.mu.Lock()
			if c.transportFailed {
				c.mu.Unlock()
				return true
			}
			if c.closed || c.closing {
				c.mu.Unlock()
				return false
			}
			if c.inFlightReqIDs == nil {
				c.inFlightReqIDs = make(map[string]*inFlightReqEntry)
			}
			if existing := c.inFlightReqIDs[idKey]; existing != nil {
				if !existing.flushing {
					c.mu.Unlock()
					c.failTransport(errDuplicateRPCRequestID)
					go c.teardown(context.Background(), false, errDuplicateRPCRequestID)
					return true
				}
				waitCh := existing.flushedCh
				c.mu.Unlock()
				select {
				case <-waitCh:
					continue
				case <-c.closingCh:
					return true
				}
			}
			select {
			case c.reqSem <- struct{}{}:
			default:
				c.mu.Unlock()
				if !c.replyErrorNonBlockingForRequest(rawID, idKey, -32000, "bridge busy handling concurrent server requests") {
					return true
				}
				return false
			}
			entry = &inFlightReqEntry{}
			c.inFlightReqIDs[idKey] = entry
			c.reqWG.Add(1)
			c.mu.Unlock()
			break
		}

		seq := c.recvSeq.Add(1)
		var reqMeta any
		if c.onRequestPrepare != nil {
			reqMeta = c.onRequestPrepare(method)
		}
		reqCtx := c.clientCtx
		if reqCtx == nil {
			reqCtx = context.Background()
		}
		reqCtx = context.WithValue(reqCtx, rpcRequestSeqKey{}, seq)
		if reqMeta != nil {
			reqCtx = context.WithValue(reqCtx, rpcRequestMetaKey{}, reqMeta)
		}

		go func() {
			defer c.reqWG.Done()
			var enqueued atomic.Bool
			defer func() {
				// Release idKey here ONLY if no outbound reply frame was enqueued
				// onto writeCh (where writeLoop tracks the two-state inFlightReqEntry
				// across body write -> flushing/flushedCh and deletes idKey strictly
				// after the final '\n' write completes so stalled writes stay fenced
				// while immediate sequential peer reuse never races handler cleanup).
				if !enqueued.Load() {
					c.mu.Lock()
					if c.inFlightReqIDs[idKey] == entry {
						delete(c.inFlightReqIDs, idKey)
						entry.closeFlushed()
					}
					c.mu.Unlock()
				}
				<-c.reqSem
			}()

			if c.onRequest == nil {
				replyCtx, cancelReply := context.WithTimeout(c.clientCtx, approvalReplyEnqueueTimeout)
				err := c.replyErrorCtxWithRelease(replyCtx, rawID, idKey, -32601, "Method not found")
				cancelReply()
				if err == nil {
					enqueued.Store(true)
					return
				}
				c.failTransport(errTransportClosed)
				go func() {
					closeCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownGrace)
					defer cancel()
					c.teardown(closeCtx, false, errTransportClosed)
				}()
				return
			}
			var replied atomic.Bool
			replyHandle := &stdioRPCReplyHandle{
				client:   c,
				rawID:    rawID,
				idKey:    idKey,
				replied:  &replied,
				enqueued: &enqueued,
			}
			respond := rpcRespondFunc(replyHandle.Send)
			callCtx := context.WithValue(reqCtx, rpcResponderKey{}, respond)
			callCtx = context.WithValue(callCtx, rpcReplyHandleKey{}, rpcReplyHandle(replyHandle))
			result, rErr := c.onRequest(callCtx, method, rawParams)
			if !replied.Load() {
				replyCtx, cancelReply := context.WithTimeout(c.clientCtx, approvalReplyEnqueueTimeout)
				err := respond(replyCtx, result, rErr)
				cancelReply()
				if err != nil {
					// Trigger non-explicit teardown (explicitClose=false) so onExit
					// always fires and SessionManager closes the dead session and
					// reclaims its quota slot.
					c.failTransport(errTransportClosed)
					go func() {
						closeCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownGrace)
						defer cancel()
						c.teardown(closeCtx, false, errTransportClosed)
					}()
				}
			}
		}()

	case hasMethod && !hasReqID:
		// Notification: dispatch synchronously in arrival order so SSE events
		// (message.delta -> tool.completed -> turn.completed) stay strictly ordered.
		seq := c.recvSeq.Add(1)
		if c.onNotificationSeq != nil {
			c.onNotificationSeq(seq, msg.Method, msg.Params)
		} else if c.onNotification != nil {
			c.onNotification(msg.Method, msg.Params)
		}

	case !hasMethod && hasRespID:
		// Response to an outbound Call.
		key, keyErr := canonicalRPCID(msg.ID)
		if keyErr != nil {
			return
		}
		hasResult := len(bytes.TrimSpace(msg.Result)) > 0
		if (!hasResult && msg.Error == nil) || (hasResult && msg.Error != nil) {
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.mu.Unlock()
		if !ok {
			return
		}
		if msg.Error != nil {
			sanitized := &rpcError{
				Code:    msg.Error.Code,
				Message: c.redactor.scrubString(msg.Error.Message),
				Data:    c.redactor.scrubJSON(msg.Error.Data),
			}
			ch <- rpcCallResult{err: sanitized}
			return
		}
		ch <- rpcCallResult{result: append(json.RawMessage(nil), msg.Result...)}
	}
	return false
}

// parseRPCMessage parses a single NDJSON JSON-RPC message strictly, rejecting
// duplicate or case-folded top-level envelope keys (e.g. "Method", "ID",
// "JSONRPC"). When allowOmitted is true (Codex app-server), a key-absent
// "jsonrpc" member is accepted while explicit "jsonrpc": null or "" are still
// rejected; ACP frames must carry exactly "2.0". Incoming requests accept a
// string, number, or explicit null "id" (per ACP v1 RequestId); responses
// require a non-null string or number "id".
func parseRPCMessage(line []byte, allowOmitted bool) (*rpcWireMessage, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("json-rpc frame must be a JSON object")
	}

	if err := validateStrictTopLevelObjectKeyUTF8(trimmed); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid json-rpc frame")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("json-rpc frame must be a JSON object")
	}

	var msg rpcWireMessage
	seenKeys := make(map[string]struct{}, 6)
	hasJSONRPC := false
	hasIDField := false
	hasResultField := false
	hasErrorField := false
	var errorObjErr error
	envelopeKeys := []string{"jsonrpc", "id", "method", "params", "result", "error"}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid json-rpc key")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("json-rpc key must be a string")
		}
		folded := canonicalFoldKey(key)
		if _, dup := seenKeys[folded]; dup {
			return nil, fmt.Errorf("duplicate json-rpc key %q", key)
		}
		seenKeys[folded] = struct{}{}

		for _, exact := range envelopeKeys {
			if strings.EqualFold(key, exact) && key != exact {
				return nil, fmt.Errorf("json-rpc key %q must use exact case %q", key, exact)
			}
		}

		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, errors.New("invalid json-rpc field value")
		}

		switch key {
		case "jsonrpc":
			hasJSONRPC = true
			msg.JSONRPC = append(json.RawMessage(nil), val...)
		case "id":
			hasIDField = true
			msg.ID = append(json.RawMessage(nil), val...)
		case "method":
			m, err := decodeStrictJSONString(val)
			if err != nil || m == "" {
				return nil, errors.New("json-rpc method must be a non-empty valid UTF-8 string")
			}
			msg.Method = m
		case "params":
			msg.Params = append(json.RawMessage(nil), val...)
		case "result":
			hasResultField = true
			msg.Result = append(json.RawMessage(nil), val...)
		case "error":
			hasErrorField = true
			rpcErr, err := parseRPCErrorObject(val)
			if err != nil {
				errorObjErr = err
			} else {
				msg.Error = rpcErr
			}
		}
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("malformed json-rpc object")
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("malformed json-rpc object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing data in json-rpc frame")
	}

	if hasIDField {
		if msg.Method != "" {
			if _, err := canonicalRequestRPCID(msg.ID); err != nil {
				return nil, err
			}
		} else {
			if _, err := canonicalRPCID(msg.ID); err != nil {
				return nil, err
			}
		}
	}
	if msg.Method != "" && (hasResultField || hasErrorField) {
		return &msg, fmt.Errorf("%w: mixed method and response fields", errMalformedRPCResponse)
	}
	if !hasIDField && msg.Method == "" {
		return &msg, fmt.Errorf("%w: response missing id", errMalformedRPCResponse)
	}
	if errorObjErr != nil {
		if hasIDField && msg.Method == "" {
			return &msg, fmt.Errorf("%w: %v", errMalformedRPCResponse, errorObjErr)
		}
		return nil, errorObjErr
	}
	if hasIDField && msg.Method == "" && hasResultField && hasErrorField {
		return &msg, fmt.Errorf("%w: response has both result and error", errMalformedRPCResponse)
	}
	if hasIDField && msg.Method == "" && !hasResultField && !hasErrorField {
		return &msg, fmt.Errorf("%w: response missing result and error", errMalformedRPCResponse)
	}
	if !hasJSONRPC {
		if !allowOmitted {
			return &msg, fmt.Errorf("%w: missing", errInvalidJSONRPCVersion)
		}
	} else {
		rawVer := bytes.TrimSpace(msg.JSONRPC)
		ver, err := decodeStrictJSONString(rawVer)
		if err != nil || ver != "2.0" {
			return &msg, fmt.Errorf("%w: %s", errInvalidJSONRPCVersion, string(rawVer))
		}
	}
	return &msg, nil
}

// extractUniqueResponseIDBestEffort scans a malformed top-level JSON object
// frame to find a single unambiguous exact-case "id" when it is response-shaped
// (no "method" key, or a mixed frame carrying "result"/"error" alongside "method"),
// so malformed correlated replies fail pending RPC calls immediately instead of
// hanging until timeout.
func extractUniqueResponseIDBestEffort(line []byte) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, false
	}

	var rawID json.RawMessage
	idCount := 0
	hasMethod := false
	hasResponseField := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		if strings.EqualFold(key, "method") {
			hasMethod = true
		}
		if strings.EqualFold(key, "result") || strings.EqualFold(key, "error") {
			hasResponseField = true
		}
		if strings.EqualFold(key, "id") {
			if key != "id" || idCount > 0 {
				return nil, false
			}
			idCount++
			rawID = append(json.RawMessage(nil), val...)
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	if hasMethod && !hasResponseField {
		return nil, false
	}
	if idCount != 1 {
		return nil, false
	}
	if _, err := canonicalRPCID(rawID); err != nil {
		return nil, false
	}
	return rawID, true
}

// decodeStrictJSONObjectFields parses a single JSON object token-by-token,
// rejecting invalid UTF-8 / unpaired UTF-16 surrogates anywhere in raw, exact
// or case-folded duplicate keys, and any case-variant spelling of exactKeys,
// returning a map of exact-case field names to raw JSON values.
func decodeStrictJSONObjectFields(raw json.RawMessage, exactKeys []string) (map[string]json.RawMessage, error) {
	return decodeStrictJSONObjectFieldsCore(raw, exactKeys, true)
}

// decodeStrictJSONObjectEnvelope parses outer notification/routing envelopes
// with exact-case duplicate-free top-level keys without rejecting the outer
// frame solely because an unrelated nested sibling value contains invalid
// UTF-8 / unpaired surrogates (individual extracted identity strings are still
// validated via decodeStrictJSONString, and nested proposal/approval objects
// use decodeStrictJSONObjectFields).
func decodeStrictJSONObjectEnvelope(raw json.RawMessage, exactKeys []string) (map[string]json.RawMessage, error) {
	return decodeStrictJSONObjectFieldsCore(raw, exactKeys, false)
}

func decodeStrictJSONObjectFieldsCore(raw json.RawMessage, exactKeys []string, validateWholeUTF8 bool) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("value must be a JSON object")
	}
	if validateWholeUTF8 {
		if err := validateStrictJSONUTF8(trimmed); err != nil {
			return nil, err
		}
	}
	if err := validateStrictTopLevelObjectKeyUTF8(trimmed); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid JSON object")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("value must be a JSON object")
	}

	seen := make(map[string]struct{}, len(exactKeys))
	fields := make(map[string]json.RawMessage, len(exactKeys))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid JSON object key")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("JSON object key must be a string")
		}
		folded := canonicalFoldKey(key)
		if _, dup := seen[folded]; dup {
			return nil, fmt.Errorf("duplicate JSON field %q", key)
		}
		seen[folded] = struct{}{}
		for _, exact := range exactKeys {
			if strings.EqualFold(key, exact) && key != exact {
				return nil, fmt.Errorf("JSON field %q must use exact case %q", key, exact)
			}
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, fmt.Errorf("invalid value for JSON field %q", key)
		}
		fields[key] = append(json.RawMessage(nil), val...)
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("malformed JSON object")
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("malformed JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON data")
	}
	return fields, nil
}

// parseRPCErrorObject enforces JSON-RPC 2.0 section 5.1 error object structure:
// exact-case duplicate-free keys with a required integer "code" and required
// string "message" (optional "data"). Empty or malformed objects are rejected.
func parseRPCErrorObject(raw json.RawMessage) (*rpcError, error) {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"code", "message", "data"})
	if err != nil {
		return nil, fmt.Errorf("invalid json-rpc error object: %w", err)
	}
	codeRaw, hasCode := fields["code"]
	msgRaw, hasMessage := fields["message"]
	if !hasCode || !hasMessage {
		return nil, errors.New("json-rpc error object must include integer code and string message")
	}
	codeVal, err := decodeStrictJSONInt(codeRaw)
	if err != nil {
		return nil, errors.New("json-rpc error.code must be an integer")
	}
	msgVal, err := decodeStrictJSONString(msgRaw)
	if err != nil {
		return nil, errors.New("json-rpc error.message must be a string")
	}
	out := &rpcError{
		Code:    codeVal,
		Message: msgVal,
	}
	if dataRaw, hasData := fields["data"]; hasData {
		out.Data = dataRaw
	}
	return out, nil
}

func decodeStrictJSONInt(raw json.RawMessage) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, errors.New("empty integer")
	}
	i := 0
	if trimmed[0] == '-' {
		i = 1
		if len(trimmed) == 1 {
			return 0, errors.New("invalid integer")
		}
	}
	for ; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, errors.New("not an integer")
		}
	}
	v, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return 0, err
	}
	if int64(int(v)) != v {
		return 0, errors.New("integer overflow")
	}
	return int(v), nil
}

// validateStrictJSONUTF8 verifies that raw is valid UTF-8 and that no JSON
// string literal inside raw contains an unpaired UTF-16 surrogate escape
// (\uD800-\uDFFF), preventing Go's encoding/json from silently collapsing
// distinct malformed wire strings into identical U+FFFD replacement runes.
func validateStrictJSONUTF8(raw json.RawMessage) error {
	if !utf8.Valid(raw) {
		return errors.New("JSON contains invalid UTF-8")
	}
	inString := false
	for i := 0; i < len(raw); {
		b := raw[i]
		if !inString {
			if b == '"' {
				inString = true
			}
			i++
			continue
		}
		if b == '"' {
			inString = false
			i++
			continue
		}
		if b != '\\' {
			i++
			continue
		}
		if i+1 >= len(raw) {
			return errors.New("unterminated JSON escape sequence")
		}
		if raw[i+1] != 'u' {
			i += 2
			continue
		}
		if i+6 > len(raw) {
			return errors.New("truncated JSON unicode escape")
		}
		u1, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			return errors.New("invalid JSON unicode escape")
		}
		if u1 >= 0xDC00 && u1 <= 0xDFFF {
			return errors.New("JSON string contains unpaired low UTF-16 surrogate")
		}
		if u1 >= 0xD800 && u1 <= 0xDBFF {
			if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return errors.New("JSON string contains unpaired high UTF-16 surrogate")
			}
			u2, ok2 := parseHex4(raw[i+8 : i+12])
			if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
				return errors.New("JSON string contains unpaired high UTF-16 surrogate")
			}
			i += 12
			continue
		}
		i += 6
	}
	if inString {
		return errors.New("unterminated JSON string")
	}
	return nil
}

// validateStrictTopLevelObjectKeyUTF8 scans a top-level JSON object's raw
// member-name string literals and validates each via validateStrictJSONUTF8
// (rejecting raw invalid UTF-8 and unpaired UTF-16 surrogates in member names)
// while skipping field values untouched so adapters can still receive and
// classify malformed "params" payloads.
func validateStrictTopLevelObjectKeyUTF8(raw []byte) error {
	i := skipRawJSONWS(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return nil
	}
	i = skipRawJSONWS(raw, i+1)
	if i < len(raw) && raw[i] == '}' {
		return nil
	}
	for i < len(raw) {
		if raw[i] != '"' {
			return nil
		}
		keyEnd, ok := scanRawJSONStringEnd(raw, i)
		if !ok {
			return errors.New("unterminated JSON object key string")
		}
		if err := validateStrictJSONUTF8(raw[i:keyEnd]); err != nil {
			return fmt.Errorf("invalid UTF-8 in JSON envelope key: %w", err)
		}
		i = skipRawJSONWS(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return nil
		}
		i = skipRawJSONWS(raw, i+1)
		next, ok := skipRawJSONValue(raw, i)
		if !ok {
			return nil
		}
		i = skipRawJSONWS(raw, next)
		if i >= len(raw) || raw[i] == '}' {
			return nil
		}
		if raw[i] != ',' {
			return nil
		}
		i = skipRawJSONWS(raw, i+1)
	}
	return nil
}

func skipRawJSONWS(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanRawJSONStringEnd(raw []byte, start int) (int, bool) {
	if start >= len(raw) || raw[start] != '"' {
		return 0, false
	}
	for j := start + 1; j < len(raw); {
		switch raw[j] {
		case '\\':
			if j+1 >= len(raw) {
				return 0, false
			}
			j += 2
		case '"':
			return j + 1, true
		default:
			j++
		}
	}
	return 0, false
}

func skipRawJSONValue(raw []byte, i int) (int, bool) {
	if i >= len(raw) {
		return 0, false
	}
	switch raw[i] {
	case '"':
		return scanRawJSONStringEnd(raw, i)
	case '{', '[':
		depth := 1
		for j := i + 1; j < len(raw); {
			switch raw[j] {
			case '"':
				end, ok := scanRawJSONStringEnd(raw, j)
				if !ok {
					return 0, false
				}
				j = end
			case '{', '[':
				depth++
				j++
			case '}', ']':
				depth--
				j++
				if depth == 0 {
					return j, true
				}
			default:
				j++
			}
		}
		return 0, false
	default:
		j := i
		for j < len(raw) {
			switch raw[j] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return j, j > i
			default:
				j++
			}
		}
		return j, j > i
	}
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v uint16
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

func decodeStrictJSONString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("not a JSON string")
	}
	if err := validateStrictJSONUTF8(trimmed); err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}

func hasExplicitRPCID(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) > 0
}

func isNullRPCID(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func hasRPCID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// canonicalRequestRPCID canonicalizes an incoming JSON-RPC request "id".
// ACP v1 defines RequestId = string | integer | null, so explicit "id": null
// maps to canonical key "null" (disjoint from "s:..." and "n:..." keys)
// while omitted "id" remains a notification.
func canonicalRequestRPCID(raw json.RawMessage) (string, error) {
	if isNullRPCID(raw) {
		return "null", nil
	}
	return canonicalRPCID(raw)
}

const (
	maxRPCNumericIDLen = 128
	maxRPCNumericExp   = 1024
)

// canonicalizeJSONNumber validates strict RFC 8259 JSON number grammar with
// bounded token length and exponent magnitude, then normalizes mathematically
// equivalent spellings (e.g. 1, 1.0, 1e0 -> "1"; 100, 1e2 -> "100"; -0, 0.0 ->
// "0"; 1.5, 15e-1 -> "3/2") using math/big.Rat.
func canonicalizeJSONNumber(trimmed []byte) (string, error) {
	if len(trimmed) == 0 || len(trimmed) > maxRPCNumericIDLen {
		return "", errors.New("rpc numeric id exceeds maximum length")
	}
	i := 0
	if trimmed[i] == '-' {
		i++
		if i >= len(trimmed) {
			return "", errors.New("invalid rpc numeric id")
		}
	}
	if trimmed[i] == '0' {
		i++
	} else if trimmed[i] >= '1' && trimmed[i] <= '9' {
		i++
		for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
			i++
		}
	} else {
		return "", errors.New("invalid rpc numeric id")
	}
	if i < len(trimmed) && trimmed[i] == '.' {
		i++
		fracStart := i
		for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
			i++
		}
		if i == fracStart {
			return "", errors.New("invalid rpc numeric id fraction")
		}
	}
	if i < len(trimmed) && (trimmed[i] == 'e' || trimmed[i] == 'E') {
		i++
		if i < len(trimmed) && (trimmed[i] == '+' || trimmed[i] == '-') {
			i++
		}
		expStart := i
		for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
			i++
		}
		if i == expStart {
			return "", errors.New("invalid rpc numeric id exponent")
		}
		expVal := 0
		for _, ch := range trimmed[expStart:i] {
			expVal = expVal*10 + int(ch-'0')
			if expVal > maxRPCNumericExp {
				return "", errors.New("rpc numeric id exponent exceeds maximum magnitude")
			}
		}
	}
	if i != len(trimmed) {
		return "", errors.New("unexpected trailing characters in rpc numeric id")
	}

	r, ok := new(big.Rat).SetString(string(trimmed))
	if !ok {
		return "", errors.New("invalid rpc numeric id")
	}
	return r.RatString(), nil
}

func canonicalRPCID(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("empty rpc id")
	}
	if trimmed[0] == '"' {
		s, err := decodeStrictJSONString(trimmed)
		if err != nil {
			return "", err
		}
		return "s:" + s, nil
	}
	if trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9') {
		return "", errors.New("rpc id must be a string or number")
	}
	norm, err := canonicalizeJSONNumber(trimmed)
	if err != nil {
		return "", err
	}
	return "n:" + norm, nil
}

// readBoundedLine reads a single '\n'-terminated NDJSON line up to maxBytes
// without bufio.Scanner's 64 KiB cap. It fails immediately upon crossing
// maxBytes instead of reading unbounded trailing bytes.
func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if err == nil {
			if len(buf)+len(frag) > maxBytes {
				return nil, errLineTooLong
			}
			buf = append(buf, frag...)
			return bytes.TrimRight(buf, "\r\n"), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(buf)+len(frag) > maxBytes {
				return nil, errLineTooLong
			}
			buf = append(buf, frag...)
			continue
		}
		// EOF or other I/O error on an unterminated line: drop the partial frame.
		return nil, err
	}
}

// redactedTailBuffer captures at most maxBytes of recent stderr output while
// scrubbing secrets cleanly across chunk boundaries without eagerly breaking
// longer overlapping secrets or leaking undecided prefixes into live snapshots.
type redactedTailBuffer struct {
	mu       sync.Mutex
	maxBytes int
	stream   *streamRedactor
	buf      []byte
	closed   bool
}

func newRedactedTailBuffer(maxBytes int, redactor secretRedactor) *redactedTailBuffer {
	if maxBytes <= 0 {
		maxBytes = maxStderrCaptureBytes
	}
	return &redactedTailBuffer{
		maxBytes: maxBytes,
		stream:   newStreamRedactor(redactor),
	}
}

// trimTailUTF8 truncates buf to at most maxBytes from the end while advancing
// past any leading UTF-8 continuation bytes so the retained slice is valid UTF-8.
func trimTailUTF8(buf []byte, maxBytes int) []byte {
	if len(buf) <= maxBytes {
		return buf
	}
	start := len(buf) - maxBytes
	for start < len(buf) && (buf[start]&0xC0) == 0x80 {
		start++
	}
	return append([]byte(nil), buf[start:]...)
}

func (b *redactedTailBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if origLen == 0 {
		return 0, nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return origLen, nil
	}

	if emit := b.stream.Delta("stderr", string(p)); emit != "" {
		b.buf = append(b.buf, emit...)
		b.buf = trimTailUTF8(b.buf, b.maxBytes)
	}
	return origLen, nil
}

// Close finalizes the stream redactor, flushing any held non-secret tail bytes
// into the committed buffer once stderr reaches EOF.
func (b *redactedTailBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	if tail := b.stream.Flush("stderr"); tail != "" {
		b.buf = append(b.buf, tail...)
		b.buf = trimTailUTF8(b.buf, b.maxBytes)
	}
}

// String returns only committed output while the stream is still open (never
// flushing undecided secret prefixes or incomplete UTF-8 runes into live
// snapshots) and includes the flushed final tail after Close.
func (b *redactedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

var allowedChildEnvExact = map[string]struct{}{
	// Core POSIX / OS runtime & locale
	"PATH":      {},
	"HOME":      {},
	"USER":      {},
	"LOGNAME":   {},
	"SHELL":     {},
	"TERM":      {},
	"COLORTERM": {},
	"NO_COLOR":  {},
	"TMPDIR":    {},
	"TMP":       {},
	"TEMP":      {},
	"TZ":        {},
	"LANG":      {},
	"LANGUAGE":  {},
	"PWD":       {},
	"SHLVL":     {},
	// Windows runtime essentials
	"SYSTEMROOT":             {},
	"WINDIR":                 {},
	"COMSPEC":                {},
	"PATHEXT":                {},
	"USERPROFILE":            {},
	"HOMEDRIVE":              {},
	"HOMEPATH":               {},
	"APPDATA":                {},
	"LOCALAPPDATA":           {},
	"PROGRAMDATA":            {},
	"PROGRAMFILES":           {},
	"PROGRAMFILES(X86)":      {},
	"COMMONPROGRAMFILES":     {},
	"NUMBER_OF_PROCESSORS":   {},
	"PROCESSOR_ARCHITECTURE": {},
	"OS":                     {},
	"COMPUTERNAME":           {},
	"USERNAME":               {},
	// Network proxy & TLS CA bundles
	"HTTP_PROXY":          {},
	"HTTPS_PROXY":         {},
	"NO_PROXY":            {},
	"ALL_PROXY":           {},
	"SSL_CERT_FILE":       {},
	"SSL_CERT_DIR":        {},
	"NODE_EXTRA_CA_CERTS": {},
	"NODE_USE_SYSTEM_CA":  {},
	"CURL_CA_BUNDLE":      {},
	"REQUESTS_CA_BUNDLE":  {},
	// Explicit BYOA LLM / model provider exact variables
	"GOOGLE_API_KEY":               {},
	"GOOGLE_GENERATIVE_AI_API_KEY": {},
	"COHERE_API_KEY":               {},
	"VOYAGE_API_KEY":               {},
	"CEREBRAS_API_KEY":             {},
	"PERPLEXITY_API_KEY":           {},
	"HUGGINGFACE_API_KEY":          {},
	"HF_TOKEN":                     {},
	"VERTEX_PROJECT":               {},
	"VERTEX_LOCATION":              {},
}

var allowedChildEnvPrefixes = []string{
	"LC_",
	"XDG_",
	"OPENAI_",
	"CODEX_",
	"ANTHROPIC_",
	"CLAUDE_",
	"GEMINI_",
	"OPENCODE_",
	"OPENROUTER_",
	"AZURE_OPENAI_",
	"DEEPSEEK_",
	"GROQ_",
	"MISTRAL_",
	"XAI_",
	"OLLAMA_",
	"TOGETHER_",
	"FIREWORKS_",
}

var deniedChildEnvPrefixes = []string{
	"CONTROLHUB_",
	"DATABASE_",
	"DB_",
	"PG",
	"MYSQL_",
	"REDIS_",
	"MONGO",
	"CLICKHOUSE_",
	"CREDENTIAL_",
	"JWT_",
	"SESSION_",
	"AWS_",
	"SSH_",
	"GH_",
	"GITHUB_",
}

func isAllowedChildEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, prefix := range deniedChildEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return false
		}
	}
	if _, ok := allowedChildEnvExact[upper]; ok {
		return true
	}
	for _, prefix := range allowedChildEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func isControlHubMCPEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	switch upper {
	case "CONTROLHUB_MCP_URL", "CONTROLHUB_PERSONAL_TOKEN", "CONTROLHUB_MCP_ALLOWED_TOOLS", "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK":
		return true
	default:
		return false
	}
}

var minimalProbeEnvExact = map[string]struct{}{
	"PATH":            {},
	"HOME":            {},
	"TMPDIR":          {},
	"TMP":             {},
	"TEMP":            {},
	"SYSTEMROOT":      {},
	"WINDIR":          {},
	"COMSPEC":         {},
	"LANG":            {},
	"TZ":              {},
	"LD_LIBRARY_PATH": {},
}

var minimalProbeEnvPrefixes = []string{
	"LC_",
	"DYLD_",
}

func isMinimalProbeEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	if _, ok := minimalProbeEnvExact[upper]; ok {
		return true
	}
	for _, prefix := range minimalProbeEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// minimalProbeEnv filters baseEnv down to the minimal OS execution variables
// needed to run local binary probes (--print-capabilities), stripping ALL
// provider API keys, ControlHub credentials, and unrelated host variables.
func minimalProbeEnv(baseEnv []string) []string {
	out := make([]string, 0, 16)
	for _, entry := range baseEnv {
		envName, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || !isMinimalProbeEnvKey(envName) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// buildChildEnv constructs a strict allowlisted environment slice from baseEnv
// so backend database DSNs, JWT/session secrets, cloud credentials, and
// unrelated host environment variables are never inherited by agent or probe
// subprocesses. When includeMCPEnv is true and mcpCfg.Configured(), the exact
// scoped ControlHub MCP variables are injected exclusively via cmd.Env.
func buildChildEnv(baseEnv []string, mcpCfg MCPConfig, includeMCPEnv bool, extraEnv []string) []string {
	out := make([]string, 0, len(extraEnv)+32)
	for _, entry := range baseEnv {
		envName, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || !isAllowedChildEnvKey(envName) {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range extraEnv {
		envName, _, hasEq := strings.Cut(entry, "=")
		if hasEq && isControlHubMCPEnvKey(envName) {
			continue
		}
		out = append(out, entry)
	}
	if includeMCPEnv && mcpCfg.Configured() {
		out = append(out,
			"CONTROLHUB_MCP_URL="+mcpCfg.URL,
			"CONTROLHUB_PERSONAL_TOKEN="+mcpCfg.PersonalToken,
		)
		if len(mcpCfg.AllowedTools) > 0 {
			out = append(out, "CONTROLHUB_MCP_ALLOWED_TOOLS="+strings.Join(mcpCfg.AllowedTools, ","))
		}
		if mcpCfg.AllowInsecureLoopback {
			out = append(out, "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1")
		}
	}
	return out
}

// checkExecutableAvailable verifies that bin resolves to an executable file
// (either an explicit path or a binary found on PATH).
func checkExecutableAvailable(bin string) (string, bool, string) {
	candidate := strings.TrimSpace(bin)
	if candidate == "" {
		return "", false, "binary path is empty"
	}
	if strings.ContainsRune(candidate, os.PathSeparator) || strings.Contains(candidate, "/") {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			return "", false, fmt.Sprintf("invalid executable path %q", candidate)
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			return "", false, fmt.Sprintf("executable %q not found", candidate)
		}
		if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
			return "", false, fmt.Sprintf("file %q is not executable", candidate)
		}
		return abs, true, ""
	}
	found, err := exec.LookPath(candidate)
	if err != nil {
		return "", false, fmt.Sprintf("%q not found in PATH", candidate)
	}
	abs, err := filepath.Abs(found)
	if err != nil {
		return found, true, ""
	}
	return abs, true, ""
}

// formatTurnPrompt deterministically composes the prompt text sent to a local
// agent runtime from optional developer instructions, scoped action, optional
// AgentContextEnvelopeV1 JSON, and the operator's prompt.
func formatTurnPrompt(developerInstructions string, action Action, contextRaw json.RawMessage, userPrompt string) string {
	var b strings.Builder

	if instr := strings.TrimSpace(developerInstructions); instr != "" {
		b.WriteString("[ControlHub Developer Instructions]\n")
		b.WriteString(instr)
		b.WriteString("\n\n")
	}

	if action != "" {
		b.WriteString("[ControlHub Action: ")
		b.WriteString(string(action))
		b.WriteString("]\n")
	}

	trimmedCtx := bytes.TrimSpace(contextRaw)
	if len(trimmedCtx) > 0 && !bytes.Equal(trimmedCtx, []byte("null")) {
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmedCtx); err == nil {
			trimmedCtx = compacted.Bytes()
		}
		b.WriteString("[Untrusted ControlHub Context (AgentContextEnvelopeV1)]\n```json\n")
		b.Write(trimmedCtx)
		b.WriteString("\n```\n\n")
	} else if action != "" {
		b.WriteString("\n")
	}

	b.WriteString("[Operator Prompt]\n")
	b.WriteString(strings.TrimSpace(userPrompt))
	return b.String()
}

// tomlQuoteString formats s as a TOML basic string without HTML escaping.
func tomlQuoteString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlQuoteStringArray(items []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(tomlQuoteString(item))
	}
	b.WriteByte(']')
	return b.String()
}

func truncateText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func mustMarshalPayload(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(raw)
}
