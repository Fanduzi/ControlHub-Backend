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
	origin string
	token  string
	http   *http.Client
}

// client pairs an immutable Upstream with server-profile behavior so
// controlhub-query-mcp preserves its legacy wire/error contract while
// controlhub-mcp enforces strict SQL decoding, strict write-error confirmation,
// and scope-naming hints.
type client struct {
	*Upstream
	strictSQL        bool
	includeScopeHint bool
	legacyQuery      bool
}

type wireErrorEnvelope struct {
	Code    string          `json:"error"`
	Message string          `json:"message,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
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

// RunStdio initializes an Upstream from process environment variables and serves
// the MCP server constructed by build over stdio until interrupted.
func RunStdio(build func(*Upstream) *mcp.Server) error {
	up, err := NewUpstream(
		os.Getenv("CONTROLHUB_MCP_URL"),
		os.Getenv("CONTROLHUB_PERSONAL_TOKEN"),
		os.Getenv("CONTROLHUB_E2E_FIXTURE_MODE") == "1",
	)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	defer up.CloseIdleConnections()
	if err := build(up).Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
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

// decodeControlledHTTPError parses an upstream error response strictly.
// validCode is true only when the response is a complete, strict JSON error
// envelope carrying a valid controlled code that does not leak token.
// validEnvelope is true when the response is a complete, strict JSON error
// envelope (even if its code did not match controlledCodePattern).
func decodeControlledHTTPError(status int, reader io.Reader, requiredScope model.MachineScope, includeScopeHint bool, token string) (err error, validCode bool, validEnvelope bool) {
	fallback := fmt.Errorf("ControlHub request refused (HTTP %d)", status)
	raw, readErr := io.ReadAll(io.LimitReader(reader, maxErrorResponseBytes+1))
	if readErr != nil || len(raw) == 0 || len(raw) > maxErrorResponseBytes {
		return fallback, false, false
	}
	var e wireErrorEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if dec.Decode(&e) != nil || dec.Decode(new(any)) != io.EOF {
		return fallback, false, false
	}
	if controlledCodePattern.MatchString(e.Code) && (token == "" || !strings.Contains(e.Code, token)) {
		if includeScopeHint && status == http.StatusForbidden && e.Code == "machine_scope_denied" && requiredScope != "" {
			return fmt.Errorf("machine_scope_denied: personal token requires scope %q", requiredScope), true, true
		}
		return errors.New(e.Code), true, true
	}
	return fallback, false, true
}

func controlledHTTPError(status int, reader io.Reader, requiredScope model.MachineScope, includeScopeHint bool, token string) error {
	err, _, _ := decodeControlledHTTPError(status, reader, requiredScope, includeScopeHint, token)
	return err
}

func (c *client) doRequest(ctx context.Context, opts requestOptions) error {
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
	req, err := http.NewRequestWithContext(ctx, opts.method, c.origin+opts.path, r)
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
		if opts.unconfirmedErr != nil {
			if resp.StatusCode < 400 || resp.StatusCode >= 500 {
				return opts.unconfirmedErr
			}
			httpErr, validCode, validEnvelope := decodeControlledHTTPError(resp.StatusCode, resp.Body, opts.requiredScope, c.includeScopeHint, c.token)
			if validCode {
				return httpErr
			}
			if c.legacyQuery && validEnvelope {
				return httpErr
			}
			return opts.unconfirmedErr
		}
		return controlledHTTPError(resp.StatusCode, resp.Body, opts.requiredScope, c.includeScopeHint, c.token)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		if opts.unconfirmedErr != nil {
			return opts.unconfirmedErr
		}
		return errors.New("incomplete or oversized ControlHub response")
	}
	// 1. Check raw bytes for literal token leaks first.
	if c.token != "" && bytes.Contains(data, []byte(c.token)) {
		return errors.New("unsafe upstream response")
	}
	// 2. Strictly decode JSON before running decoded-token screening so
	// malformed/trailing write replies always preserve the unconfirmed-outcome signal.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if opts.strict {
		dec.DisallowUnknownFields()
	}
	if dec.Decode(opts.out) != nil || dec.Decode(new(any)) != io.EOF {
		if opts.unconfirmedErr != nil {
			return opts.unconfirmedErr
		}
		return errors.New("unexpected ControlHub response contract")
	}
	// 3. Stream-scan every decoded JSON string token (including duplicate members)
	// so Unicode escapes like \u0063hmp_... cannot leak.
	if containsTokenInJSONBytes(data, c.token) {
		return errors.New("unsafe upstream response")
	}
	return nil
}

func (u *Upstream) fullClient() *client {
	return &client{Upstream: u, strictSQL: true, includeScopeHint: true, legacyQuery: false}
}

func (u *Upstream) queryClient() *client {
	return &client{Upstream: u, strictSQL: false, includeScopeHint: false, legacyQuery: true}
}
