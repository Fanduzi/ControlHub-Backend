// Command controlhub-mcp exposes ControlHub inventory, topology, investigation,
// explain, and governed query tools over MCP stdio using a scoped personal token.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/mcpserver"
)

func newUpstream(rawURL, token string, fixture bool) (*mcpserver.Upstream, error) {
	return mcpserver.NewUpstream(rawURL, token, fixture)
}

func newServer(up *mcpserver.Upstream) *mcp.Server {
	return mcpserver.NewFullServer(up)
}

func newServerWithEnv(up *mcpserver.Upstream, allowedRaw string) (*mcp.Server, error) {
	allowed, err := mcpserver.ParseAllowedToolsEnv(allowedRaw)
	if err != nil {
		return nil, err
	}
	return mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{
		AllowedTools: allowed,
	})
}

func runWithIO(
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	serve func(func(*mcpserver.Upstream) *mcp.Server) error,
) error {
	fs := flag.NewFlagSet("controlhub-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var allowedFlag string
	var printCaps bool
	fs.StringVar(&allowedFlag, "allowed-tools", "", "Optional comma-separated allowlist of MCP tools to register (overrides CONTROLHUB_MCP_ALLOWED_TOOLS)")
	fs.BoolVar(&printCaps, "print-capabilities", false, "Print supported CLI capabilities as JSON and exit")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if printCaps {
		_, err := io.WriteString(stdout, "{\"supportsAllowedTools\":true}\n")
		return err
	}

	allowedFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "allowed-tools" {
			allowedFlagSet = true
		}
	})

	rawAllowed := getenv("CONTROLHUB_MCP_ALLOWED_TOOLS")
	if allowedFlagSet {
		if strings.TrimSpace(allowedFlag) == "" {
			return errors.New("--allowed-tools must not be empty")
		}
		rawAllowed = allowedFlag
	}

	allowed, err := mcpserver.ParseAllowedToolsEnv(rawAllowed)
	if err != nil {
		return err
	}
	return serve(func(up *mcpserver.Upstream) *mcp.Server {
		srv, buildErr := mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{
			AllowedTools: allowed,
		})
		if buildErr != nil {
			panic(buildErr)
		}
		return srv
	})
}

func run() error {
	return runWithIO(os.Args[1:], os.Getenv, os.Stdout, os.Stderr, mcpserver.RunStdio)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
