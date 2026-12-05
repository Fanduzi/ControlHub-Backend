// Command controlhub-agent-bridge runs the zero-trust loopback BYOA daemon
// connecting the ControlHub Console to local developer agent runtimes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/agentbridge"
)

type repeatableFlag []string

func (f *repeatableFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *repeatableFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

type csvRepeatableFlag []string

func (f *csvRepeatableFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *csvRepeatableFlag) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			return errors.New("empty value in comma-separated flag")
		}
		*f = append(*f, trimmed)
	}
	return nil
}

type cliOptions struct {
	listenAddr     string
	allowedOrigins []string
	workspaces     []string
	mcpBin         string
	codexBin       string
	acpCmd         string
	acpArgs        []string
	pairingTTL     time.Duration
	tlsCert        string
	tlsKey         string
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, error) {
	fs := flag.NewFlagSet("controlhub-agent-bridge", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts cliOptions
	var origins csvRepeatableFlag
	var workspaces repeatableFlag
	var acpArgs repeatableFlag

	fs.StringVar(&opts.listenAddr, "listen", agentbridge.DefaultListenAddr, "Loopback listen address (127.0.0.1, ::1, or localhost)")
	fs.Var(&origins, "allow-origin", "Allowlisted browser origin (repeatable or comma-separated; default http://localhost:3000,http://localhost:3100)")
	fs.Var(&workspaces, "workspace", "Authorized local workspace directory (repeatable)")
	fs.StringVar(&opts.mcpBin, "mcp-bin", "", "Optional path to controlhub-mcp binary")
	fs.StringVar(&opts.codexBin, "codex-bin", "codex", "Path or binary name for Codex CLI")
	fs.StringVar(&opts.acpCmd, "acp-cmd", "", "Optional ACP v1 agent command")
	fs.Var(&acpArgs, "acp-arg", "Optional argument passed to --acp-cmd (repeatable)")
	fs.DurationVar(&opts.pairingTTL, "pairing-ttl", agentbridge.DefaultPairingTTL, "One-time pairing code expiration TTL")
	fs.StringVar(&opts.tlsCert, "tls-cert", "", "Optional TLS certificate path for HTTPS loopback")
	fs.StringVar(&opts.tlsKey, "tls-key", "", "Optional TLS private key path for HTTPS loopback")

	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	if fs.NArg() > 0 {
		return cliOptions{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.pairingTTL <= 0 {
		return cliOptions{}, errors.New("--pairing-ttl must be positive")
	}
	if (opts.tlsCert == "") != (opts.tlsKey == "") {
		return cliOptions{}, errors.New("--tls-cert and --tls-key must either both be set or both be omitted")
	}
	if len(origins) == 0 {
		opts.allowedOrigins = append([]string(nil), agentbridge.DefaultAllowedOrigins...)
	} else {
		opts.allowedOrigins = []string(origins)
	}
	opts.workspaces = []string(workspaces)
	opts.acpArgs = []string(acpArgs)
	return opts, nil
}

type placeholderRuntime struct {
	id          string
	displayName string
	reason      string
}

func (r placeholderRuntime) ID() string          { return r.id }
func (r placeholderRuntime) DisplayName() string { return r.displayName }
func (r placeholderRuntime) Available() (bool, string) {
	return false, r.reason
}
func (r placeholderRuntime) StartSession(_ context.Context, _ agentbridge.SessionStartRequest, _ agentbridge.SessionCallbacks) (agentbridge.SessionHandle, error) {
	return nil, fmt.Errorf("%w: %s", agentbridge.ErrAdapterUnavailable, r.reason)
}

func buildDefaultRuntimes(opts cliOptions) []agentbridge.Runtime {
	acpReason := "not configured"
	if strings.TrimSpace(opts.acpCmd) != "" {
		acpReason = "ACP runtime adapter not registered"
	}
	return []agentbridge.Runtime{
		placeholderRuntime{
			id:          "codex",
			displayName: "Codex app-server",
			reason:      "Codex runtime adapter not registered",
		},
		placeholderRuntime{
			id:          "acp",
			displayName: "ACP agent",
			reason:      acpReason,
		},
	}
}

func printStartupBanner(w io.Writer, scheme, boundAddr string, srv *agentbridge.Server, pairingTTL time.Duration, mcpConfigured bool, mcpReason string) {
	wsInfos := srv.Workspaces()
	wsSummary := "none (clean ephemeral temp dir per session)"
	if len(wsInfos) > 0 {
		parts := make([]string, len(wsInfos))
		for i, ws := range wsInfos {
			parts[i] = fmt.Sprintf("%s=%s", ws.ID, ws.Label)
		}
		wsSummary = strings.Join(parts, ", ")
	}
	mcpSummary := "configured"
	if !mcpConfigured {
		if mcpReason != "" {
			mcpSummary = "not configured (" + mcpReason + ")"
		} else {
			mcpSummary = "not configured"
		}
	}

	fmt.Fprintf(w, "controlhub-agent-bridge %s (%s)\n", agentbridge.BridgeVersion, agentbridge.ProtocolVersion)
	fmt.Fprintf(w, "  Listen URL:      %s://%s\n", scheme, boundAddr)
	fmt.Fprintf(w, "  Allowed origins: %s\n", strings.Join(srv.AllowedOrigins(), ", "))
	fmt.Fprintf(w, "  Workspaces:      %s\n", wsSummary)
	fmt.Fprintf(w, "  ControlHub MCP:  %s\n", mcpSummary)
	fmt.Fprintf(w, "  Pairing code:    %s (one-time, expires in %s)\n", srv.PairingCode(), pairingTTL)
}

func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer, runtimes []agentbridge.Runtime, onReady func(boundAddr string)) error {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	if err := agentbridge.ValidateLoopbackAddr(opts.listenAddr); err != nil {
		return err
	}

	mcpCfg, mcpConfigured, mcpReason := agentbridge.ResolveMCPConfig(
		opts.mcpBin,
		getenv("CONTROLHUB_MCP_URL"),
		getenv("CONTROLHUB_PERSONAL_TOKEN"),
	)

	if runtimes == nil {
		runtimes = buildDefaultRuntimes(opts)
	}

	srv, err := agentbridge.NewServer(agentbridge.Config{
		AllowedOrigins: opts.allowedOrigins,
		Workspaces:     opts.workspaces,
		Runtimes:       runtimes,
		MCPConfig:      mcpCfg,
		PairingTTL:     opts.pairingTTL,
	})
	if err != nil {
		return err
	}

	scheme := "http"
	if opts.tlsCert != "" {
		scheme = "https"
	}

	return srv.ListenAndServe(ctx, opts.listenAddr, opts.tlsCert, opts.tlsKey, func(boundAddr string) {
		printStartupBanner(stderr, scheme, boundAddr, srv, opts.pairingTTL, mcpConfigured, mcpReason)
		if onReady != nil {
			onReady(boundAddr)
		}
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Getenv, os.Stderr, nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
