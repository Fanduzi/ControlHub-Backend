// Command controlhub-mcp exposes ControlHub inventory, topology, investigation,
// explain, and governed query tools over MCP stdio using a scoped personal token.
package main

import (
	"fmt"
	"os"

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

func run() error {
	allowed, err := mcpserver.ParseAllowedToolsEnv(os.Getenv("CONTROLHUB_MCP_ALLOWED_TOOLS"))
	if err != nil {
		return err
	}
	return mcpserver.RunStdio(func(up *mcpserver.Upstream) *mcp.Server {
		srv, buildErr := mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{
			AllowedTools: allowed,
		})
		if buildErr != nil {
			panic(buildErr)
		}
		return srv
	})
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
