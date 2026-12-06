package agentbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestHelperStdioRPCSubprocess(t *testing.T) {
	mode := os.Getenv("GO_WANT_RPC_HELPER")
	if mode == "" {
		return
	}
	defer os.Exit(0)

	switch mode {
	case "echo":
		_, _ = fmt.Fprint(os.Stderr, "boot chmp_stderr_")
		_, _ = fmt.Fprint(os.Stderr, "secret_value_99\n")
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
		for sc.Scan() {
			var msg rpcWireMessage
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "ping":
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"pong":true}}`+"\n", string(msg.ID))
			case "trigger_server_req":
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":77,"method":"client/confirm","params":{"item":"x"}}`)
				if sc.Scan() {
					_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"clientReply":%s}}`+"\n", string(msg.ID), sc.Text())
				}
			case "send_notif":
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"events/tick","params":{"n":1}}`)
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", string(msg.ID))
			case "oversized":
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"pad":"%s"}}`+"\n", string(msg.ID), strings.Repeat("A", maxRPCLineBytes+64))
			case "crash":
				os.Exit(7)
			}
		}

	case "ignore_sigterm":
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGTERM)
		_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"ready","params":{}}`)
		time.Sleep(30 * time.Second)
	}
}

func startRPCHelper(t *testing.T, mode string, cfg stdioRPCConfig) *stdioRPCClient {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Command = exe
	cfg.Args = []string{"-test.run=^TestHelperStdioRPCSubprocess$"}
	cfg.Env = append(os.Environ(), "GO_WANT_RPC_HELPER="+mode)
	client, err := startStdioRPCClient(cfg)
	if err != nil {
		t.Fatalf("startStdioRPCClient(%s): %v", mode, err)
	}
	return client
}

func TestStdioRPCClientRoundTripRedactedStderrAndNotifications(t *testing.T) {
	const secret = "chmp_stderr_secret_value_99"
	notifCh := make(chan string, 2)

	client := startRPCHelper(t, "echo", stdioRPCConfig{
		Redactor: newSecretRedactor(secret),
		OnNotification: func(method string, params json.RawMessage) {
			notifCh <- method + ":" + string(params)
		},
		OnRequest: func(_ context.Context, method string, _ json.RawMessage) (any, *rpcError) {
			if method == "client/confirm" {
				return map[string]any{"ok": true}, nil
			}
			return nil, &rpcError{Code: -32601, Message: "Method not found"}
		},
	})
	defer client.Close(context.Background())

	var pong struct {
		Pong bool `json:"pong"`
	}
	if err := client.Call(context.Background(), "ping", nil, &pong); err != nil || !pong.Pong {
		t.Fatalf("ping = (%+v, %v)", pong, err)
	}

	// Notification delivery.
	if err := client.Call(context.Background(), "send_notif", nil, nil); err != nil {
		t.Fatalf("send_notif: %v", err)
	}
	select {
	case got := <-notifCh:
		if !strings.HasPrefix(got, "events/tick:") {
			t.Fatalf("unexpected notification: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notification")
	}

	// Server->client request round-trip.
	var reply struct {
		ClientReply struct {
			Result struct {
				OK bool `json:"ok"`
			} `json:"result"`
		} `json:"clientReply"`
	}
	if err := client.Call(context.Background(), "trigger_server_req", nil, &reply); err != nil || !reply.ClientReply.Result.OK {
		t.Fatalf("server request round-trip = (%+v, %v)", reply, err)
	}

	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	stderr := client.Stderr()
	if strings.Contains(stderr, secret) || !strings.Contains(stderr, "[REDACTED]") {
		t.Fatalf("stderr did not redact split secret: %q", stderr)
	}
}

func TestStdioRPCClientLineCapAndUnexpectedExit(t *testing.T) {
	exitCh := make(chan error, 1)
	client := startRPCHelper(t, "echo", stdioRPCConfig{
		OnExit: func(err error) { exitCh <- err },
	})
	defer client.Close(context.Background())

	if err := client.Call(context.Background(), "oversized", nil, nil); err == nil {
		t.Fatal("expected oversized NDJSON frame to fail closed")
	}
	select {
	case <-exitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected OnExit after oversized frame")
	}

	// Unexpected crash notifies OnExit and fails pending call.
	crashExit := make(chan error, 1)
	client2 := startRPCHelper(t, "echo", stdioRPCConfig{
		OnExit: func(err error) { crashExit <- err },
	})
	defer client2.Close(context.Background())

	if err := client2.Call(context.Background(), "crash", nil, nil); err == nil {
		t.Fatal("expected crashed subprocess call to return error")
	}
	select {
	case <-crashExit:
	case <-time.After(3 * time.Second):
		t.Fatal("expected OnExit after crash")
	}
}

func TestStdioRPCClientSigkillEscalationOnStubbornChild(t *testing.T) {
	readyCh := make(chan struct{}, 1)
	var once sync.Once
	client := startRPCHelper(t, "ignore_sigterm", stdioRPCConfig{
		ShutdownGrace: 150 * time.Millisecond,
		OnNotification: func(method string, _ json.RawMessage) {
			if method == "ready" {
				once.Do(func() { close(readyCh) })
			}
		},
	})
	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		_ = client.Close(context.Background())
		t.Fatal("stubborn child did not signal ready")
	}

	start := time.Now()
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("Close stubborn child: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Close took %v, expected prompt SIGKILL escalation", elapsed)
	}
}
