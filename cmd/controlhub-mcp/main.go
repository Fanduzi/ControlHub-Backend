// Command controlhub-mcp exposes ControlHub inventory, topology, investigation,
// explain, and governed query tools over MCP stdio using a scoped personal token.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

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

func isValidEnvVarName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func runWithIO(
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	serve func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error,
) error {
	fs := flag.NewFlagSet("controlhub-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var allowedFlag string
	var tokenEnvFlag string
	var urlEnvFlag string
	var lifecycleSockFlag string
	var allowInsecureLoopbackFlag bool
	var printCaps bool
	fs.StringVar(&allowedFlag, "allowed-tools", "", "Optional comma-separated allowlist of MCP tools to register (overrides CONTROLHUB_MCP_ALLOWED_TOOLS)")
	fs.StringVar(&tokenEnvFlag, "token-env", "CONTROLHUB_PERSONAL_TOKEN", "Environment variable name holding the ControlHub personal token (never pass token values on argv)")
	fs.StringVar(&urlEnvFlag, "url-env", "CONTROLHUB_MCP_URL", "Environment variable name holding the ControlHub origin URL")
	fs.StringVar(&lifecycleSockFlag, "lifecycle-sock", "", "Optional Unix domain socket path for coordinated teardown with controlhub-agent-bridge")
	fs.BoolVar(&allowInsecureLoopbackFlag, "allow-insecure-loopback", false, "Allow http://127.0.0.1 or http://[::1] loopback URLs (also honored via CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1)")
	fs.BoolVar(&printCaps, "print-capabilities", false, "Print supported CLI capabilities as JSON and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if printCaps {
		_, err := io.WriteString(stdout, "{\"supportsAllowedTools\":true,\"supportsEnvVarFlags\":true,\"supportsLifecycleSock\":true}\n")
		return err
	}

	if !isValidEnvVarName(tokenEnvFlag) {
		return fmt.Errorf("--token-env %q is not a valid environment variable name", tokenEnvFlag)
	}
	if !isValidEnvVarName(urlEnvFlag) {
		return fmt.Errorf("--url-env %q is not a valid environment variable name", urlEnvFlag)
	}

	allowedFlagSet := false
	lifecycleSockFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "allowed-tools":
			allowedFlagSet = true
		case "lifecycle-sock":
			lifecycleSockFlagSet = true
		}
	})

	rawAllowed := getenv("CONTROLHUB_MCP_ALLOWED_TOOLS")
	if allowedFlagSet {
		if strings.TrimSpace(allowedFlag) == "" {
			return errors.New("--allowed-tools must not be empty")
		}
		rawAllowed = allowedFlag
	}
	if lifecycleSockFlagSet && strings.TrimSpace(lifecycleSockFlag) == "" {
		return errors.New("--lifecycle-sock must not be empty")
	}

	allowed, err := mcpserver.ParseAllowedToolsEnv(rawAllowed)
	if err != nil {
		return err
	}

	srvCtx, cancelSrv := context.WithCancel(context.Background())
	defer cancelSrv()

	var lifecycleConn net.Conn
	var lifecycleWatchDone chan struct{}
	if lifecycleSockFlag != "" {
		conn, dialErr := net.DialTimeout("unix", lifecycleSockFlag, 5*time.Second)
		if dialErr != nil {
			return fmt.Errorf("connect lifecycle socket: %w", dialErr)
		}
		lifecycleConn = conn
		lifecycleWatchDone = make(chan struct{})
		go func() {
			defer close(lifecycleWatchDone)
			var buf [1]byte
			for {
				n, rErr := conn.Read(buf[:])
				if rErr != nil || n == 0 {
					cancelSrv()
					return
				}
			}
		}()
	}

	opts := mcpserver.StdioOptions{
		Context:       srvCtx,
		URL:           getenv(urlEnvFlag),
		PersonalToken: getenv(tokenEnvFlag),
		AllowInsecureLoopback: allowInsecureLoopbackFlag ||
			getenv("CONTROLHUB_E2E_FIXTURE_MODE") == "1" ||
			getenv("CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK") == "1",
	}
	serveErr := serve(opts, func(up *mcpserver.Upstream) *mcp.Server {
		srv, buildErr := mcpserver.NewFullServerWithOptions(up, mcpserver.ServerOptions{
			AllowedTools: allowed,
		})
		if buildErr != nil {
			panic(buildErr)
		}
		return srv
	})
	cancelSrv()
	if lifecycleConn != nil {
		_ = lifecycleConn.Close()
		<-lifecycleWatchDone
	}
	return serveErr
}

func run() error {
	return runWithIO(os.Args[1:], os.Getenv, os.Stdout, os.Stderr, mcpserver.RunStdioWithOptions)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
