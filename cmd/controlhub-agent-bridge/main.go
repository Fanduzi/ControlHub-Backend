// Command controlhub-agent-bridge runs the zero-trust loopback BYOA daemon
// connecting the ControlHub Console to local developer agent runtimes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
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
	listenAddr               string
	allowedOrigins           []string
	workspaces               []string
	mcpBin                   string
	mcpEnvFile               string
	codexBin                 string
	piBin                    string
	acpCmd                   string
	acpArgs                  []string
	acpAllowUnsandboxed      bool
	pairingTTL               time.Duration
	bootstrapPairingCodeFile string
	persistentPairing        bool
	stateDir                 string
	tlsCert                  string
	tlsKey                   string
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
	fs.StringVar(&opts.mcpEnvFile, "mcp-env-file", "", "Optional 0600 env file for ControlHub MCP settings (defaults to <state-dir>/mcp.env when --persistent-pairing is enabled)")
	fs.StringVar(&opts.codexBin, "codex-bin", "codex", "Path or binary name for Codex CLI")
	fs.StringVar(&opts.piBin, "pi-bin", "pi", "Path or binary name for Pi Coding Agent CLI")
	fs.StringVar(&opts.acpCmd, "acp-cmd", "", "Optional ACP v1 agent command")
	fs.Var(&acpArgs, "acp-arg", "Optional argument passed to --acp-cmd (repeatable)")
	fs.BoolVar(&opts.acpAllowUnsandboxed, "acp-allow-unsandboxed", false, "Explicitly opt in to external ACP CLI sessions (external ACP CLI manages its own sandbox)")
	fs.DurationVar(&opts.pairingTTL, "pairing-ttl", agentbridge.DefaultPairingTTL, "One-time pairing code expiration TTL")
	fs.StringVar(&opts.bootstrapPairingCodeFile, "bootstrap-pairing-code-file", "", "Optional file containing a one-time pairing code (read and immediately deleted on startup)")
	fs.BoolVar(&opts.persistentPairing, "persistent-pairing", false, "Persist origin-bound SHA-256 paired session token hashes across restarts (30-day idle TTL)")
	fs.StringVar(&opts.stateDir, "state-dir", "", "State directory for persistent pairing tokens (default ~/.config/controlhub-agent-bridge)")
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

func buildDefaultRuntimes(opts cliOptions) []agentbridge.Runtime {
	return []agentbridge.Runtime{
		agentbridge.NewCodexRuntime(agentbridge.CodexRuntimeConfig{
			Binary: opts.codexBin,
		}),
		agentbridge.NewPiRuntime(agentbridge.PiRuntimeConfig{
			Binary: opts.piBin,
		}),
		agentbridge.NewACPRuntime(agentbridge.ACPRuntimeConfig{
			Command:          opts.acpCmd,
			Args:             opts.acpArgs,
			AllowUnsandboxed: opts.acpAllowUnsandboxed,
		}),
	}
}

func printStartupBanner(w io.Writer, scheme, boundAddr string, srv *agentbridge.Server, pairingTTL time.Duration, mcpConfigured bool, mcpReason string, pairingFromBootstrapFile bool) {
	caps := srv.Capabilities()
	wsInfos := caps.Workspaces
	wsSummary := "none (clean ephemeral temp dir per session)"
	if len(wsInfos) > 0 {
		parts := make([]string, len(wsInfos))
		for i, ws := range wsInfos {
			parts[i] = fmt.Sprintf("%s=%s", ws.ID, ws.Label)
		}
		wsSummary = strings.Join(parts, ", ")
	}
	adapterParts := make([]string, len(caps.Adapters))
	for i, ad := range caps.Adapters {
		if ad.Available {
			if ad.CLIVersion != "" {
				adapterParts[i] = fmt.Sprintf("%s (available, %s)", ad.ID, ad.CLIVersion)
			} else {
				adapterParts[i] = fmt.Sprintf("%s (available)", ad.ID)
			}
		} else if ad.UnavailableReason != "" {
			adapterParts[i] = fmt.Sprintf("%s (unavailable: %s)", ad.ID, ad.UnavailableReason)
		} else {
			adapterParts[i] = fmt.Sprintf("%s (unavailable)", ad.ID)
		}
	}
	adapterSummary := "none"
	if len(adapterParts) > 0 {
		adapterSummary = strings.Join(adapterParts, ", ")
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
	fmt.Fprintf(w, "  Adapters:        %s\n", adapterSummary)
	fmt.Fprintf(w, "  Workspaces:      %s\n", wsSummary)
	fmt.Fprintf(w, "  ControlHub MCP:  %s\n", mcpSummary)
	if srv.PersistentPairing() {
		fmt.Fprintf(w, "  Pairing mode:    persistent (origin-bound, 30d idle TTL)\n")
	}
	if pairingFromBootstrapFile {
		fmt.Fprintf(w, "  Pairing code:    (configured via bootstrap file, redacted; one-time, expires in %s)\n", pairingTTL)
	} else {
		fmt.Fprintf(w, "  Pairing code:    %s (one-time, expires in %s)\n", srv.PairingCode(), pairingTTL)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer, runtimes []agentbridge.Runtime, onReady func(boundAddr string)) error {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if err := agentbridge.ValidateLoopbackAddr(opts.listenAddr); err != nil {
		return err
	}
	bootstrapCode, err := agentbridge.ConsumeBootstrapPairingCodeFile(opts.bootstrapPairingCodeFile)
	if err != nil {
		return err
	}

	mcpEnvFile, err := agentbridge.ResolveMCPEnvFilePath(opts.mcpEnvFile, opts.persistentPairing, opts.stateDir)
	if err != nil {
		return err
	}
	fileMCPEnv, err := agentbridge.LoadMCPEnvFile(mcpEnvFile)
	if err != nil {
		return err
	}
	mcpURL := getenv("CONTROLHUB_MCP_URL")
	if strings.TrimSpace(mcpURL) == "" {
		mcpURL = fileMCPEnv.URL
	}
	personalToken := getenv("CONTROLHUB_PERSONAL_TOKEN")
	if personalToken == "" {
		personalToken = fileMCPEnv.PersonalToken
	}
	allowInsecure := fileMCPEnv.AllowInsecureLoopback
	if rawAllow := getenv("CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK"); strings.TrimSpace(rawAllow) != "" {
		allowInsecure = rawAllow == "1"
	}

	mcpCfg, mcpConfigured, mcpReason := agentbridge.ResolveMCPConfigWithEnv(
		opts.mcpBin,
		mcpURL,
		personalToken,
		allowInsecure,
	)
	var mcpUnavailableReason string
	if !mcpConfigured && (strings.TrimSpace(mcpURL) != "" || personalToken != "") {
		_, binOK := agentbridge.CheckMCPBinaryAvailable(opts.mcpBin)
		mcpUnavailableReason = agentbridge.ClassifyMCPUnavailableReason(mcpURL, personalToken, binOK, mcpReason)
	}

	if runtimes == nil {
		runtimes = buildDefaultRuntimes(opts)
	}

	var diagLogf func(format string, args ...any)
	if stderr != nil {
		diagLogf = log.New(stderr, "", log.LstdFlags).Printf
	}

	srv, err := agentbridge.NewServer(agentbridge.Config{
		AllowedOrigins:       opts.allowedOrigins,
		Workspaces:           opts.workspaces,
		Runtimes:             runtimes,
		MCPConfig:            mcpCfg,
		MCPBin:               opts.mcpBin,
		MCPEnvFile:           mcpEnvFile,
		MCPUnavailableReason: mcpUnavailableReason,
		PairingCode:          bootstrapCode,
		PairingTTL:           opts.pairingTTL,
		PersistentPairing:    opts.persistentPairing,
		StateDir:             opts.stateDir,
		Logf:                 diagLogf,
	})
	if err != nil {
		return err
	}

	scheme := "http"
	if opts.tlsCert != "" {
		scheme = "https"
	}

	return srv.ListenAndServe(ctx, opts.listenAddr, opts.tlsCert, opts.tlsKey, func(boundAddr string) {
		printStartupBanner(stderr, scheme, boundAddr, srv, opts.pairingTTL, mcpConfigured, mcpReason, bootstrapCode != "")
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
