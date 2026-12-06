// Package mcpserver implements the hardened stdio MCP client/server core shared
// by controlhub-query-mcp and controlhub-mcp.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxResponseBytes      = 1 << 20
	maxErrorResponseBytes = 4096
)

// errOutcomeUnconfirmed marks an Execute whose fate the gateway never stated.
// The request may have run, so the client must not read the failure as a
// refusal and must not retry blindly.
var errOutcomeUnconfirmed = errors.New("query outcome unconfirmed; no retry was submitted")

// errDraftOutcomeUnconfirmed marks an investigation draft save whose fate the
// gateway never stated. The draft may have persisted, so no retry is submitted.
var errDraftOutcomeUnconfirmed = errors.New("investigation draft outcome unconfirmed; no retry was submitted")

var errUpstreamNotFound = errors.New("upstream resource not found")

// Only bounded error identifiers are displayed to clients.
var controlledCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)

var generationPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Upstream holds the validated ControlHub origin, personal credential, and
// hardened HTTP client used by MCP tool handlers.
type Upstream struct {
	origin      string
	token       string
	http        *http.Client
	shutdownCtx context.Context
	inFlightWG  sync.WaitGroup
}

// client pairs an immutable Upstream with server-profile behavior so
// controlhub-query-mcp preserves its legacy wire/error contract while
// controlhub-mcp enforces strict SQL decoding, strict write-error confirmation,
// and scope-naming hints.
type client struct {
	*Upstream
	strictSQL        bool
	includeScopeHint bool
	legacyCompat     bool
}

type wireErrorEnvelope struct {
	Code    string          `json:"error"`
	Message string          `json:"message,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
}

// validStrictErrorJSON streams raw JSON, ensuring the root is an object with
// ONLY exact lowercase ErrorResponse keys ("error", "message", "details") and
// NO duplicate keys at any depth (preventing Go's case-insensitive struct
// decoder from silently accepting "Details" or overwriting earlier values).
func validStrictErrorJSON(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		isObject  bool
		expectKey bool
		keys      map[string]struct{}
	}
	var stack []frame
	sawRoot := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return sawRoot && len(stack) == 0
		}
		if err != nil {
			return false
		}
		if len(stack) == 0 {
			delim, ok := tok.(json.Delim)
			if !ok || delim != '{' || sawRoot {
				return false
			}
			sawRoot = true
			stack = append(stack, frame{isObject: true, expectKey: true, keys: map[string]struct{}{}})
			continue
		}
		if stack[len(stack)-1].isObject && stack[len(stack)-1].expectKey {
			if delim, ok := tok.(json.Delim); ok && delim == '}' {
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
				}
				continue
			}
			key, ok := tok.(string)
			if !ok {
				return false
			}
			if len(stack) == 1 && key != "error" && key != "message" && key != "details" {
				return false
			}
			if _, dup := stack[len(stack)-1].keys[key]; dup {
				return false
			}
			stack[len(stack)-1].keys[key] = struct{}{}
			stack[len(stack)-1].expectKey = false
			continue
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				stack = append(stack, frame{isObject: true, expectKey: true, keys: map[string]struct{}{}})
			case '[':
				stack = append(stack, frame{isObject: false})
			case '}', ']':
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
				}
			}
			continue
		}
		if stack[len(stack)-1].isObject {
			stack[len(stack)-1].expectKey = true
		}
	}
}

func validErrorDetails(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	if bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return false
	}
	var m map[string]*string
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF {
		return false
	}
	for _, v := range m {
		if v == nil {
			return false
		}
	}
	return true
}

func validPersonalToken(token string) bool {
	if !strings.HasPrefix(token, "chmp_") || len(token) > 512 || !utf8.ValidString(token) {
		return false
	}
	for _, r := range token {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// NewUpstream validates the ControlHub origin and personal token and returns a
// hardened HTTP upstream client (HTTPS-only outside fixture loopback, no proxy,
// no redirects, 12-second timeout).
func NewUpstream(rawURL, token string, fixture bool) (*Upstream, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("set CONTROLHUB_MCP_URL to the ControlHub HTTPS origin")
	}
	if u.Scheme != "https" {
		ip, err := netip.ParseAddr(u.Hostname())
		if !fixture || u.Scheme != "http" || err != nil || !ip.IsLoopback() {
			return nil, errors.New("HTTPS is required for the ControlHub origin")
		}
	}
	if !validPersonalToken(token) {
		return nil, errors.New("set CONTROLHUB_PERSONAL_TOKEN to your personal query credential")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Upstream{
		origin: u.Scheme + "://" + u.Host,
		token:  token,
		http: &http.Client{
			Transport: transport,
			Timeout:   12 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// CloseIdleConnections releases idle upstream HTTP connections.
func (u *Upstream) CloseIdleConnections() {
	if u != nil && u.http != nil {
		u.http.CloseIdleConnections()
	}
}

// StdioOptions configures upstream connection parameters for RunStdioWithOptions.
type StdioOptions struct {
	Context               context.Context
	Transport             mcp.Transport // Optional transport override; defaults to &mcp.StdioTransport{}.
	URL                   string
	PersonalToken         string
	AllowInsecureLoopback bool
}

// RunStdio initializes an Upstream from default process environment variables
// and serves the MCP server constructed by build over stdio until interrupted.
func RunStdio(build func(*Upstream) *mcp.Server) error {
	return RunStdioWithOptions(StdioOptions{
		URL:           os.Getenv("CONTROLHUB_MCP_URL"),
		PersonalToken: os.Getenv("CONTROLHUB_PERSONAL_TOKEN"),
		AllowInsecureLoopback: os.Getenv("CONTROLHUB_E2E_FIXTURE_MODE") == "1" ||
			os.Getenv("CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK") == "1",
	}, build)
}

// RunStdioWithOptions initializes an Upstream from explicit StdioOptions and
// serves the MCP server constructed by build over stdio until interrupted.
func RunStdioWithOptions(opts StdioOptions, build func(*Upstream) *mcp.Server) error {
	up, err := NewUpstream(opts.URL, opts.PersonalToken, opts.AllowInsecureLoopback)
	if err != nil {
		return err
	}
	parentCtx := opts.Context
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, stop := signal.NotifyContext(parentCtx, os.Interrupt)
	defer stop()
	up.shutdownCtx = ctx
	defer up.CloseIdleConnections()

	transport := opts.Transport
	if transport == nil {
		transport = &mcp.StdioTransport{}
	}
	runErr := build(up).Run(ctx, transport)
	// Ensure any active upstream HTTP tool calls aborted by ctx cancellation
	// finish unwinding before RunStdioWithOptions returns (and before callers
	// such as controlhub-mcp close their --lifecycle-sock).
	up.inFlightWG.Wait()
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return errors.New("MCP stdio session ended with an error")
	}
	return nil
}

type requestOptions struct {
	method         string
	path           string
	body           any
	out            any
	strict         bool
	requiredScope  model.MachineScope
	unconfirmedErr error
	allowNotFound  bool
}

func (u *Upstream) containsToken(values ...string) bool {
	if u.token == "" {
		return false
	}
	for _, value := range values {
		if value != "" && strings.Contains(value, u.token) {
			return true
		}
	}
	return false
}

// containsTokenInJSONBytes scans raw bytes AND streams every decoded JSON
// string token (both object keys and string values, including ALL duplicate
// members at any depth without map overwrite) so Unicode escapes like
// \u0063hmp_... cannot slip past credential screening.
func containsTokenInJSONBytes(data []byte, token string) bool {
	if token == "" || len(data) == 0 {
		return false
	}
	if bytes.Contains(data, []byte(token)) {
		return true
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err != nil {
			// Stop on EOF or syntax error without conflating malformed JSON
			// with a token leak; strict JSON decoding handles syntax errors.
			return false
		}
		if s, ok := tok.(string); ok && strings.Contains(s, token) {
			return true
		}
	}
}

// legacyControlledHTTPError preserves pre-M13 controlhub-query-mcp error
// parsing (decodes the first JSON object within 4 KiB, tolerating extra JSON
// fields and trailing whitespace beyond 4 KiB, returning the raw controlled
// code without scope hints) while still blocking token leakage.
func legacyControlledHTTPError(status int, reader io.Reader, token string) error {
	fallback := fmt.Errorf("ControlHub request refused (HTTP %d)", status)
	var e struct {
		Code string `json:"error"`
	}
	dec := json.NewDecoder(io.LimitReader(reader, maxErrorResponseBytes))
	if dec.Decode(&e) == nil &&
		controlledCodePattern.MatchString(e.Code) &&
		(token == "" || !strings.Contains(e.Code, token)) {
		return errors.New(e.Code)
	}
	return fallback
}

// decodeStrictHTTPError validates a full-stack ControlHub error envelope.
// For write tools (requireKnownWithMessage == true), a 4xx is treated as a
// confirmed refusal ONLY when the payload is a complete strict ErrorResponse
// with a non-empty message, a closed known ControlHub error code, and no
// token leakage; otherwise validRefusal is false so the caller preserves
// unconfirmedErr.
func decodeStrictHTTPError(
	status int,
	reader io.Reader,
	requiredScope model.MachineScope,
	includeScopeHint bool,
	token string,
	requireKnownWithMessage bool,
) (err error, validRefusal bool, tokenLeaked bool) {
	fallback := fmt.Errorf("ControlHub request refused (HTTP %d)", status)
	raw, readErr := io.ReadAll(io.LimitReader(reader, maxErrorResponseBytes+1))
	if readErr != nil || len(raw) == 0 || len(raw) > maxErrorResponseBytes {
		return fallback, false, false
	}
	if containsTokenInJSONBytes(raw, token) {
		return errors.New("unsafe upstream response"), false, true
	}
	if !validStrictErrorJSON(raw) {
		return fallback, false, false
	}
	var e wireErrorEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if dec.Decode(&e) != nil || dec.Decode(new(any)) != io.EOF || !validErrorDetails(e.Details) {
		return fallback, false, false
	}
	if requireKnownWithMessage {
		if e.Code == "" || strings.TrimSpace(e.Message) == "" || !isKnownControlledErrorCode(e.Code) {
			return fallback, false, false
		}
	} else {
		if !controlledCodePattern.MatchString(e.Code) || !isKnownControlledErrorCode(e.Code) {
			return fallback, false, false
		}
	}
	if includeScopeHint && status == http.StatusForbidden && e.Code == "machine_scope_denied" && requiredScope != "" {
		return fmt.Errorf("machine_scope_denied: personal token requires scope %q", requiredScope), true, false
	}
	return errors.New(e.Code), true, false
}

func controlledHTTPError(status int, reader io.Reader, requiredScope model.MachineScope, includeScopeHint bool, token string) error {
	if !includeScopeHint {
		return legacyControlledHTTPError(status, reader, token)
	}
	err, _, _ := decodeStrictHTTPError(status, reader, requiredScope, includeScopeHint, token, false)
	return err
}

func (c *client) doRequest(ctx context.Context, opts requestOptions) error {
	c.inFlightWG.Add(1)
	defer c.inFlightWG.Done()

	var r io.Reader
	if opts.body != nil {
		data, err := json.Marshal(opts.body)
		if err != nil {
			return errors.New("invalid request payload")
		}
		if containsTokenInJSONBytes(data, c.token) {
			return errors.New("invalid request payload")
		}
		r = bytes.NewReader(data)
	}
	reqCtx := ctx
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	if c.shutdownCtx != nil {
		var cancelReq context.CancelFunc
		reqCtx, cancelReq = context.WithCancel(reqCtx)
		defer cancelReq()
		stopShutdown := context.AfterFunc(c.shutdownCtx, cancelReq)
		defer stopShutdown()
	}
	req, err := http.NewRequestWithContext(reqCtx, opts.method, c.origin+opts.path, r)
	if err != nil {
		return errors.New("invalid ControlHub request")
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if opts.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if opts.unconfirmedErr != nil {
			return opts.unconfirmedErr
		}
		return errors.New("ControlHub discovery unavailable")
	}
	defer resp.Body.Close()
	if opts.allowNotFound && resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorResponseBytes))
		return errUpstreamNotFound
	}
	if resp.StatusCode != http.StatusOK {
		if c.legacyCompat {
			if opts.unconfirmedErr != nil && resp.StatusCode >= 500 {
				return opts.unconfirmedErr
			}
			return legacyControlledHTTPError(resp.StatusCode, resp.Body, c.token)
		}
		if opts.unconfirmedErr != nil {
			if resp.StatusCode < 400 || resp.StatusCode >= 500 {
				return opts.unconfirmedErr
			}
			httpErr, validRefusal, tokenLeaked := decodeStrictHTTPError(resp.StatusCode, resp.Body, opts.requiredScope, c.includeScopeHint, c.token, true)
			if tokenLeaked || !validRefusal {
				return opts.unconfirmedErr
			}
			return httpErr
		}
		httpErr, _, _ := decodeStrictHTTPError(resp.StatusCode, resp.Body, opts.requiredScope, c.includeScopeHint, c.token, false)
		return httpErr
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if c.legacyCompat {
		if err != nil && opts.unconfirmedErr != nil {
			return opts.unconfirmedErr
		}
		if err != nil || len(data) > maxResponseBytes {
			return errors.New("incomplete or oversized ControlHub response")
		}
		if c.token != "" && bytes.Contains(data, []byte(c.token)) {
			return errors.New("unsafe upstream response")
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if opts.strict {
			dec.DisallowUnknownFields()
		}
		if dec.Decode(opts.out) != nil || dec.Decode(new(any)) != io.EOF {
			return errors.New("unexpected ControlHub response contract")
		}
		if containsTokenInJSONBytes(data, c.token) {
			return errors.New("unsafe upstream response")
		}
		return nil
	}

	if err != nil || len(data) > maxResponseBytes {
		if opts.unconfirmedErr != nil {
			return opts.unconfirmedErr
		}
		return errors.New("incomplete or oversized ControlHub response")
	}
	if opts.unconfirmedErr != nil {
		// On write tools, validate strict JSON/EOF FIRST so malformed or
		// trailing HTTP 200 replies always return the constant unconfirmed
		// warning (leaking zero bytes) instead of masking a possible commit.
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if opts.strict {
			dec.DisallowUnknownFields()
		}
		if dec.Decode(opts.out) != nil || dec.Decode(new(any)) != io.EOF {
			return opts.unconfirmedErr
		}
		if containsTokenInJSONBytes(data, c.token) {
			return errors.New("unsafe upstream response")
		}
		return nil
	}
	// On read tools, check raw bytes first, then decode strictly, then
	// stream-scan decoded tokens (catching escapes and duplicate members).
	if c.token != "" && bytes.Contains(data, []byte(c.token)) {
		return errors.New("unsafe upstream response")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if opts.strict {
		dec.DisallowUnknownFields()
	}
	if dec.Decode(opts.out) != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("unexpected ControlHub response contract")
	}
	if containsTokenInJSONBytes(data, c.token) {
		return errors.New("unsafe upstream response")
	}
	return nil
}

func (u *Upstream) fullClient() *client {
	return &client{Upstream: u, strictSQL: true, includeScopeHint: true, legacyCompat: false}
}

func (u *Upstream) queryClient() *client {
	return &client{Upstream: u, strictSQL: false, includeScopeHint: false, legacyCompat: true}
}
