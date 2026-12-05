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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

const maxResponseBytes = 1 << 20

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
	if !strings.HasPrefix(token, "chmp_") || len(token) > 512 || strings.ContainsAny(token, "\r\n\t ") {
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

func controlledHTTPError(status int, reader io.Reader, requiredScope model.MachineScope, token string) error {
	var e struct {
		Code string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(reader, 4096)).Decode(&e) == nil &&
		controlledCodePattern.MatchString(e.Code) &&
		(token == "" || !strings.Contains(e.Code, token)) {
		if status == http.StatusForbidden && e.Code == "machine_scope_denied" && requiredScope != "" {
			return fmt.Errorf("machine_scope_denied: personal token requires scope %q", requiredScope)
		}
		return errors.New(e.Code)
	}
	return fmt.Errorf("ControlHub request refused (HTTP %d)", status)
}

func (u *Upstream) doRequest(ctx context.Context, opts requestOptions) error {
	var r io.Reader
	if opts.body != nil {
		data, err := json.Marshal(opts.body)
		if err != nil {
			return errors.New("invalid request payload")
		}
		if u.token != "" && bytes.Contains(data, []byte(u.token)) {
			return errors.New("invalid request payload")
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, opts.method, u.origin+opts.path, r)
	if err != nil {
		return errors.New("invalid ControlHub request")
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+u.token)
	req.Header.Set("Accept", "application/json")
	if opts.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := u.http.Do(req)
	if err != nil {
		if opts.unconfirmedErr != nil {
			return opts.unconfirmedErr
		}
		return errors.New("ControlHub discovery unavailable")
	}
	defer resp.Body.Close()
	if opts.allowNotFound && resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return errUpstreamNotFound
	}
	if resp.StatusCode != http.StatusOK {
		if opts.unconfirmedErr != nil && resp.StatusCode >= 500 {
			return opts.unconfirmedErr
		}
		return controlledHTTPError(resp.StatusCode, resp.Body, opts.requiredScope, u.token)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil && opts.unconfirmedErr != nil {
		return opts.unconfirmedErr
	}
	if err != nil || len(data) > maxResponseBytes {
		return errors.New("incomplete or oversized ControlHub response")
	}
	if u.token != "" && bytes.Contains(data, []byte(u.token)) {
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
	return nil
}
