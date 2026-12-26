package service

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// multiConnFakeRedisServer accepts multiple sequential TLS RESP2 connections so
// tests can verify dirty-socket discard + fresh-socket pipelined TYPE/TTL.
type multiConnFakeRedisServer struct {
	mu       sync.Mutex
	conns    [][][]string
	handler  func(connIdx int, args []string) (string, bool)
	cert     tls.Certificate
	certPEM  []byte
	listener net.Listener
}

func startMultiConnFakeRedisServer(t *testing.T, handler func(connIdx int, args []string) (string, bool)) *multiConnFakeRedisServer {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	cert, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &multiConnFakeRedisServer{handler: handler, cert: cert, certPEM: certPEM, listener: listener}
	go s.acceptLoop()
	t.Cleanup(func() { _ = s.listener.Close() })
	return s
}

func (s *multiConnFakeRedisServer) acceptLoop() {
	connIdx := 0
	for {
		raw, err := s.listener.Accept()
		if err != nil {
			return
		}
		idx := connIdx
		connIdx++
		s.mu.Lock()
		s.conns = append(s.conns, nil)
		s.mu.Unlock()
		go func(c net.Conn, id int) {
			defer c.Close()
			tconn := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12})
			defer tconn.Close()
			r := bufio.NewReader(tconn)
			for {
				args, err := readFakeRedisCommand(r)
				if err != nil {
					return
				}
				s.mu.Lock()
				s.conns[id] = append(s.conns[id], args)
				s.mu.Unlock()
				reply, ok := s.handler(id, args)
				if !ok {
					return
				}
				if _, err := tconn.Write([]byte(reply)); err != nil {
					return
				}
			}
		}(raw, idx)
	}
}

func (s *multiConnFakeRedisServer) clientTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(s.certPEM) {
		t.Fatal("fake server cert not trusted")
	}
	return &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

func (s *multiConnFakeRedisServer) connCommands() [][][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][][]string, len(s.conns))
	for i, c := range s.conns {
		out[i] = slices.Clone(c)
	}
	return out
}

func TestRedisKeyTreeVirtualRootSynthesis(t *testing.T) {
	approved := []string{"app:prod:orders:", "app:prod:users:", "demo:", "flat_prefix"}
	// Empty prefix -> top-level virtual segments deduplicated & sorted.
	folders := synthesizeRedisVirtualFolders("", ":", approved)
	if len(folders) != 3 {
		t.Fatalf("folders = %+v, want 3", folders)
	}
	if folders[0].Prefix != "app:" || folders[0].Name != "app" || !folders[0].Virtual || folders[0].KeyCount != nil {
		t.Fatalf("folders[0] = %+v", folders[0])
	}
	if folders[1].Prefix != "demo:" || folders[1].Name != "demo" || !folders[1].Virtual || folders[1].KeyCount != nil {
		t.Fatalf("folders[1] = %+v", folders[1])
	}
	if folders[2].Prefix != "flat_prefix" || folders[2].Name != "flat_prefix" || !folders[2].Virtual {
		t.Fatalf("folders[2] = %+v", folders[2])
	}

	// Drilling into "app:prod:" yields two distinct virtual child folders.
	sub := synthesizeRedisVirtualFolders("app:prod:", ":", []string{"app:prod:orders:", "app:prod:users:"})
	if len(sub) != 2 || sub[0].Prefix != "app:prod:orders:" || sub[0].Name != "orders" || sub[1].Prefix != "app:prod:users:" || sub[1].Name != "users" {
		t.Fatalf("sub = %+v", sub)
	}
}

func TestRedisKeyTreeRequestValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  RedisKeyTreeRequest
		ok   bool
	}{
		{name: "defaults", req: RedisKeyTreeRequest{}, ok: true},
		{name: "valid custom", req: RedisKeyTreeRequest{Prefix: "demo:order:", Delimiter: "_", Cursor: "42", MaxKeys: 100}, ok: true},
		{name: "bad prefix star", req: RedisKeyTreeRequest{Prefix: "demo:*"}, ok: false},
		{name: "bad delimiter", req: RedisKeyTreeRequest{Delimiter: "/"}, ok: false},
		{name: "non-canonical cursor", req: RedisKeyTreeRequest{Cursor: "01"}, ok: false},
		{name: "negative cursor", req: RedisKeyTreeRequest{Cursor: "-1"}, ok: false},
		{name: "maxKeys over 100", req: RedisKeyTreeRequest{MaxKeys: 101}, ok: false},
		{name: "maxKeys negative", req: RedisKeyTreeRequest{MaxKeys: -5}, ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalizeRedisTreeRequest(tc.req)
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && !errors.Is(err, ErrQueryValidationFailed) {
				t.Fatalf("err = %v, want ErrQueryValidationFailed", err)
			}
		})
	}
}

func TestRedisKeyTreeWire_CleanPipelineAndNoPermDegradation(t *testing.T) {
	server := startMultiConnFakeRedisServer(t, func(_ int, args []string) (string, bool) {
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			return "+OK\r\n", true
		case "SCAN":
			return "*2\r\n$1\r\n0\r\n*5\r\n" +
				"$15\r\ndemo:order:1001\r\n" +
				"$15\r\ndemo:order:1002\r\n" +
				"$11\r\ndemo:status\r\n" +
				"$11\r\ndemo:secret\r\n" +
				"$15\r\ndemo:session:ab\r\n", true
		case "TYPE":
			if args[1] == "demo:secret" {
				return "-NOPERM no permission for TYPE\r\n", true
			}
			return "+string\r\n", true
		case "TTL":
			if args[1] == "demo:secret" {
				return "-NOPERM no permission for TTL\r\n", true
			}
			return ":-1\r\n", true
		default:
			return "", false
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := searchRedisKeyTree(ctx, server.listener.Addr().String(), "reader", "secret", server.clientTLSConfig(t), RedisKeyTreeRequest{
		Prefix:    "demo:",
		Delimiter: ":",
		Cursor:    "0",
		MaxKeys:   50,
	})
	if err != nil {
		t.Fatalf("searchRedisKeyTree: %v", err)
	}
	if res.Mode != "tree" || res.Prefix != "demo:" || res.Delimiter != ":" || res.NextCursor != "0" || res.Truncated {
		t.Fatalf("unexpected header fields: %+v", res)
	}
	if len(res.Folders) != 2 || res.Folders[0].Prefix != "demo:order:" || *res.Folders[0].KeyCount != 2 || res.Folders[1].Prefix != "demo:session:" || *res.Folders[1].KeyCount != 1 {
		t.Fatalf("unexpected folders: %+v", res.Folders)
	}
	if len(res.Leaves) != 2 || !slices.Equal(res.Keys, []string{"demo:secret", "demo:status"}) {
		t.Fatalf("unexpected leaves/keys: leaves=%+v keys=%v", res.Leaves, res.Keys)
	}
	// demo:secret degraded gracefully on -NOPERM
	if res.Leaves[0].Key != "demo:secret" || res.Leaves[0].Type != "unknown" || res.Leaves[0].TTLSeconds != nil {
		t.Fatalf("expected -NOPERM degradation on demo:secret, got %+v", res.Leaves[0])
	}
	// demo:status got real TYPE + TTL
	if res.Leaves[1].Key != "demo:status" || res.Leaves[1].Type != "string" || res.Leaves[1].TTLSeconds == nil || *res.Leaves[1].TTLSeconds != -1 {
		t.Fatalf("unexpected demo:status leaf: %+v", res.Leaves[1])
	}
	// Clean SCAN should reuse the single connection (no wasted 2nd dial).
	conns := server.connCommands()
	if len(conns) != 1 {
		t.Fatalf("clean scan opened %d connections, want 1", len(conns))
	}
	if names := commandNames(conns[0]); !slices.Equal(names, []string{"AUTH", "SCAN", "TYPE", "TTL", "TYPE", "TTL"}) {
		t.Fatalf("commands = %v", names)
	}
}

func TestRedisKeyTreeWire_EarlyStopDiscardsDirtySocketAndOpensFreshWire(t *testing.T) {
	// SCAN returns 4 keys while maxKeys=2 -> scanKeyNamesBounded stops mid-reply
	// leaving 2 unread bulk strings on conn 0. Phase 2 MUST discard conn 0 and
	// pipeline TYPE/TTL on a brand new TLS connection (conn 1)!
	server := startMultiConnFakeRedisServer(t, func(connIdx int, args []string) (string, bool) {
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			return "+OK\r\n", true
		case "SCAN":
			return "*2\r\n$2\r\n17\r\n*4\r\n" +
				"$6\r\ndemo:a\r\n" +
				"$6\r\ndemo:b\r\n" +
				"$6\r\ndemo:c\r\n" +
				"$6\r\ndemo:d\r\n", true
		case "TYPE":
			if connIdx == 0 {
				// Fail if client ever sends TYPE on the dirty SCAN socket!
				return "-ERR dirty socket reused\r\n", false
			}
			return "+hash\r\n", true
		case "TTL":
			if connIdx == 0 {
				return "-ERR dirty socket reused\r\n", false
			}
			return ":3600\r\n", true
		default:
			return "", false
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := searchRedisKeyTree(ctx, server.listener.Addr().String(), "reader", "secret", server.clientTLSConfig(t), RedisKeyTreeRequest{
		Prefix:    "demo:",
		Delimiter: ":",
		Cursor:    "0",
		MaxKeys:   2,
	})
	if err != nil {
		t.Fatalf("searchRedisKeyTree early-stop: %v", err)
	}
	if !res.Truncated || res.NextCursor != "17" || len(res.Leaves) != 2 {
		t.Fatalf("unexpected truncated result: %+v", res)
	}
	for _, leaf := range res.Leaves {
		if leaf.Type != "hash" || leaf.TTLSeconds == nil || *leaf.TTLSeconds != 3600 {
			t.Fatalf("expected pipelined hash/3600 on fresh wire, got %+v", leaf)
		}
	}
	conns := server.connCommands()
	if len(conns) != 2 {
		t.Fatalf("expected 2 connections (discarded dirty SCAN + fresh pipeline), got %d", len(conns))
	}
	if names0 := commandNames(conns[0]); !slices.Equal(names0, []string{"AUTH", "SCAN"}) {
		t.Fatalf("conn 0 commands = %v, want [AUTH SCAN]", names0)
	}
	if names1 := commandNames(conns[1]); !slices.Equal(names1, []string{"AUTH", "TYPE", "TTL", "TYPE", "TTL"}) {
		t.Fatalf("conn 1 commands = %v, want [AUTH TYPE TTL TYPE TTL]", names1)
	}
}

func TestRedisKeyTreeWire_ProtocolErrorFailsClosed(t *testing.T) {
	server := startMultiConnFakeRedisServer(t, func(_ int, args []string) (string, bool) {
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			return "+OK\r\n", true
		case "SCAN":
			return "*2\r\n$1\r\n0\r\n*1\r\n$6\r\ndemo:a\r\n", true
		case "TYPE":
			return "-MOVED 123 127.0.0.1:6379\r\n", true
		default:
			return "", false
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := searchRedisKeyTree(ctx, server.listener.Addr().String(), "reader", "secret", server.clientTLSConfig(t), RedisKeyTreeRequest{
		Prefix:    "demo:",
		Delimiter: ":",
		Cursor:    "0",
		MaxKeys:   50,
	})
	if !errors.Is(err, ErrQueryBackendFailure) {
		t.Fatalf("err = %v, want ErrQueryBackendFailure", err)
	}
}
