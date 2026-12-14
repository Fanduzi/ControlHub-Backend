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
// The request may have run, so the client must not retry blindly.
var errOutcomeUnconfirmed = errors.New("query outcome unconfirmed; no retry was submitted")

// errDraftOutcomeUnconfirmed marks an investigation draft save whose fate the
// gateway never stated. The draft may have persisted, so no retry is submitted.
var errDraftOutcomeUnconfirmed = errors.New("investigation draft outcome unconfirmed; no retry was submitted")

// errPostmortemDraftUnconfirmed marks a postmortem draft save whose fate the
// gateway never stated. The draft may have persisted, so no retry is submitted.
var errPostmortemDraftUnconfirmed = errors.New("postmortem draft outcome unconfirmed; no retry was submitted")

var errUpstreamNotFound = errors.New("upstream resource not found")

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

type client struct {
	*Upstream
	legacyCompat bool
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
// hardened HTTP upstream client (HTTPS-only outside explicit loopback opt-in,
// no proxy, no redirects, 12-second timeout).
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
	expectedStatus int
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

// containsTokenInJSONBytes checks raw bytes and streamed decoded JSON string
// tokens so Unicode escapes like \u0063hmp_... cannot slip past redaction.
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
			return false
		}
		if s, ok := tok.(string); ok && strings.Contains(s, token) {
			return true
		}
	}
}

func decodeHTTPError(
	status int,
	reader io.Reader,
	requiredScope model.MachineScope,
	includeScopeHint bool,
	legacyCompat bool,
	token string,
	unconfirmedErr error,
) error {
	fallback := fmt.Errorf("ControlHub request refused (HTTP %d)", status)
	if legacyCompat {
		if unconfirmedErr != nil && status >= 500 {
			return unconfirmedErr
		}
		var e struct {
			Code string `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(reader, maxErrorResponseBytes)).Decode(&e) == nil &&
			controlledCodePattern.MatchString(e.Code) &&
			(token == "" || !strings.Contains(e.Code, token)) {
			return errors.New(e.Code)
		}
		return fallback
	}

	if unconfirmedErr != nil && (status < 400 || status >= 500) {
		return unconfirmedErr
	}
	ambiguous := func() error {
		if unconfirmedErr != nil {
			return unconfirmedErr
		}
		return fallback
	}
	raw, readErr := io.ReadAll(io.LimitReader(reader, maxErrorResponseBytes+1))
	if readErr != nil || len(raw) == 0 || len(raw) > maxErrorResponseBytes {
		return ambiguous()
	}
	if containsTokenInJSONBytes(raw, token) {
		if unconfirmedErr != nil {
			return unconfirmedErr
		}
		return errors.New("unsafe upstream response")
	}
	var e struct {
		Code    string `json:"error"`
		Message string `json:"message"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if dec.Decode(&e) != nil || dec.Decode(new(any)) != io.EOF {
		return ambiguous()
	}
	if !controlledCodePattern.MatchString(e.Code) || (unconfirmedErr != nil && strings.TrimSpace(e.Message) == "") {
		return ambiguous()
	}
	if includeScopeHint && status == http.StatusForbidden && e.Code == "machine_scope_denied" && requiredScope != "" {
		return fmt.Errorf("machine_scope_denied: personal token requires scope %q", requiredScope)
	}
	return errors.New(e.Code)
}

func (c *client) doRequest(ctx context.Context, opts requestOptions) error {
	c.inFlightWG.Add(1)
	defer c.inFlightWG.Done()

	if c.containsToken(opts.path) {
		return errors.New("invalid ControlHub request")
	}
	if unescaped, err := url.QueryUnescape(opts.path); err == nil && c.containsToken(unescaped) {
		return errors.New("invalid ControlHub request")
	}
	var r io.Reader
	if opts.body != nil {
		data, err := json.Marshal(opts.body)
		if err != nil || containsTokenInJSONBytes(data, c.token) {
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
	wantStatus := opts.expectedStatus
	if wantStatus == 0 {
		wantStatus = http.StatusOK
	}
	if resp.StatusCode != wantStatus {
		return decodeHTTPError(resp.StatusCode, resp.Body, opts.requiredScope, !c.legacyCompat, c.legacyCompat, c.token, opts.unconfirmedErr)
	}

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil || len(data) > maxResponseBytes {
		if opts.unconfirmedErr != nil && (readErr != nil || !c.legacyCompat) {
			return opts.unconfirmedErr
		}
		return errors.New("incomplete or oversized ControlHub response")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if opts.strict {
		dec.DisallowUnknownFields()
	}
	if dec.Decode(opts.out) != nil || dec.Decode(new(any)) != io.EOF {
		if opts.unconfirmedErr != nil && !c.legacyCompat {
			return opts.unconfirmedErr
		}
		return errors.New("unexpected ControlHub response contract")
	}
	if containsTokenInJSONBytes(data, c.token) {
		return errors.New("unsafe upstream response")
	}
	return nil
}

func (c *client) getJSON(ctx context.Context, path string, scope model.MachineScope, out any) error {
	return c.doRequest(ctx, requestOptions{method: http.MethodGet, path: path, out: out, strict: true, requiredScope: scope})
}

func (u *Upstream) fullClient() *client  { return &client{Upstream: u, legacyCompat: false} }
func (u *Upstream) queryClient() *client { return &client{Upstream: u, legacyCompat: true} }
