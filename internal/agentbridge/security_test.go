package agentbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateLoopbackAddr(t *testing.T) {
	valid := []string{
		"127.0.0.1:4318",
		"127.0.0.1:0",
		"[::1]:4318",
		"[::1]:0",
		"localhost:4318",
		"localhost:0",
		"LOCALHOST:4318",
	}
	for _, addr := range valid {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		":4318",
		":0",
		"0.0.0.0:4318",
		"0.0.0.0:0",
		"[::]:4318",
		"[::]:0",
		"192.168.1.10:4318",
		"10.0.0.1:4318",
		"127.0.0.2:4318",
		"[::ffff:127.0.0.1]:4318",
		"example.com:4318",
		"localhost.evil.com:4318",
		"127.0.0.1",
		"127.0.0.1:99999",
		"127.0.0.1:-1",
		"127.0.0.1:abc",
	}
	for _, addr := range invalid {
		if err := ValidateLoopbackAddr(addr); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) expected error, got nil", addr)
		}
	}
}

func TestListenAndServeRefusesNonLoopback(t *testing.T) {
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	for _, badAddr := range []string{"0.0.0.0:0", "[::]:0", ":0", "example.com:4318"} {
		err := srv.ListenAndServe(context.Background(), badAddr, "", "", nil)
		if err == nil {
			t.Errorf("ListenAndServe(%q) expected refusal error, got nil", badAddr)
		}
	}
	// Mismatched TLS cert/key must also fail closed.
	if err := srv.ListenAndServe(context.Background(), "127.0.0.1:0", "/tmp/cert.pem", "", nil); err == nil {
		t.Error("expected error when only tls-cert is provided")
	}
}

func TestValidateLoopbackHost(t *testing.T) {
	valid := []string{
		"127.0.0.1",
		"127.0.0.1:4318",
		"[::1]",
		"[::1]:4318",
		"localhost",
		"localhost:4318",
		"LOCALHOST:3000",
	}
	for _, host := range valid {
		if !ValidateLoopbackHost(host) {
			t.Errorf("ValidateLoopbackHost(%q) = false, want true", host)
		}
	}

	invalid := []string{
		"",
		"0.0.0.0:4318",
		"[::]:4318",
		"::1",
		"evil.example",
		"evil.example:4318",
		"127.0.0.1.evil.example:4318",
		"localhost.evil.example:4318",
		"192.168.1.5:4318",
		"127.0.0.2:4318",
		"127.0.0.1:0",
		"127.0.0.1:abc",
		"127.0.0.1:99999",
		"user@127.0.0.1:4318",
		"127.0.0.1:4318/path",
		"127.0.0.1:4318 ",
	}
	for _, host := range invalid {
		if ValidateLoopbackHost(host) {
			t.Errorf("ValidateLoopbackHost(%q) = true, want false", host)
		}
	}
}

func TestParseAllowedOrigins(t *testing.T) {
	set, ordered, err := ParseAllowedOrigins([]string{
		"HTTP://LOCALHOST:3000",
		"https://console.example.internal:8443",
		"http://localhost:3000",
	})
	if err != nil {
		t.Fatalf("ParseAllowedOrigins unexpected error: %v", err)
	}
	if len(ordered) != 2 || len(set) != 2 {
		t.Fatalf("expected 2 deduplicated origins, got %v", ordered)
	}
	if ordered[0] != "http://localhost:3000" || ordered[1] != "https://console.example.internal:8443" {
		t.Fatalf("unexpected canonical origins: %v", ordered)
	}

	badLists := [][]string{
		{},
		{""},
		{"*"},
		{"http://*.localhost:3000"},
		{"http://localhost:3000/"},
		{"http://localhost:3000/api"},
		{"http://localhost:3000?x=1"},
		{"http://localhost:3000#frag"},
		{"http://user:pass@localhost:3000"},
		{"ftp://localhost:3000"},
		{"localhost:3000"},
	}
	for _, list := range badLists {
		if _, _, err := ParseAllowedOrigins(list); err == nil {
			t.Errorf("ParseAllowedOrigins(%v) expected error, got nil", list)
		}
	}
}

func TestSecurityMiddlewareHostOriginCORSPNA(t *testing.T) {
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000", "http://localhost:3100"},
		PairingCode:    "CHB-TESTPAIRINGCODE1234567890",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	t.Run("non-loopback Host rejected with 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/health", nil)
		req.Host = "rebind.evil.example:4318"
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("expected empty ACAO on rejected host, got %q", got)
		}
	})

	t.Run("GET /v1/health allows missing Origin for local CLI probe", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/health", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("expected no ACAO when Origin omitted, got %q", got)
		}
	})

	t.Run("GET /v1/health rejects untrusted Origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/health", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("expected empty ACAO on untrusted origin, got %q", got)
		}
	})

	t.Run("POST /v1/pair rejects missing Origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", strings.NewReader(`{"pairingCode":"CHB-TESTPAIRINGCODE1234567890"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("POST /v1/pair rejects untrusted Origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", strings.NewReader(`{"pairingCode":"CHB-TESTPAIRINGCODE1234567890"}`))
		req.Header.Set("Origin", "http://localhost:9999")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("OPTIONS preflight echoes allowlisted Origin and Chromium PNA header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:4318/v1/sessions", nil)
		req.Header.Set("Origin", "http://localhost:3100")
		req.Header.Set("Access-Control-Request-Method", "POST")
		req.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type")
		req.Header.Set("Access-Control-Request-Private-Network", "true")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3100" {
			t.Errorf("ACAO = %q, want http://localhost:3100", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "true" {
			t.Errorf("ACAPN = %q, want true", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET, POST, DELETE, OPTIONS" {
			t.Errorf("ACAM = %q", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Authorization, Content-Type" {
			t.Errorf("ACAH = %q", got)
		}
		if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") || !strings.Contains(got, "Access-Control-Request-Private-Network") {
			t.Errorf("Vary = %q, want Origin and Access-Control-Request-Private-Network", got)
		}
	})

	t.Run("OPTIONS preflight rejects untrusted Origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:4318/v1/sessions", nil)
		req.Header.Set("Origin", "https://attacker.example")
		req.Header.Set("Access-Control-Request-Private-Network", "true")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("expected empty ACAO, got %q", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "" {
			t.Errorf("expected empty ACAPN, got %q", got)
		}
	})
}

func TestWorkspaceRegistrySymlinksDedupAndEphemeral(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "order-service")
	if err := os.Mkdir(realRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	secondRepo := filepath.Join(base, "billing-service")
	if err := os.Mkdir(secondRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkRepo := filepath.Join(base, "order-link")
	if err := os.Symlink(realRepo, symlinkRepo); err != nil {
		t.Fatal(err)
	}

	reg, err := NewWorkspaceRegistry([]string{realRepo, symlinkRepo, secondRepo})
	if err != nil {
		t.Fatalf("NewWorkspaceRegistry: %v", err)
	}

	list := reg.List()
	if len(list) != 2 {
		t.Fatalf("expected 2 deduplicated workspaces, got %+v", list)
	}
	if list[0].ID != "ws-1" || list[0].Label != "order-service" {
		t.Errorf("ws[0] = %+v, want ws-1/order-service", list[0])
	}
	if list[1].ID != "ws-2" || list[1].Label != "billing-service" {
		t.Errorf("ws[1] = %+v, want ws-2/billing-service", list[1])
	}

	resolvedReal, err := filepath.EvalSymlinks(realRepo)
	if err != nil {
		t.Fatal(err)
	}
	dir, ephemeral, err := reg.Resolve("ws-1")
	if err != nil || ephemeral || dir != resolvedReal {
		t.Fatalf("Resolve(ws-1) = (%q, %v, %v), want (%q, false, nil)", dir, ephemeral, err, resolvedReal)
	}

	// Unknown workspaceId fails closed.
	if _, _, err := reg.Resolve("ws-999"); err == nil {
		t.Fatal("expected error for unknown workspaceId")
	}

	// Empty workspaceId allocates a clean temp dir.
	tmpDir, ephemeral, err := reg.Resolve("")
	if err != nil || !ephemeral || tmpDir == "" {
		t.Fatalf("Resolve(\"\") = (%q, %v, %v)", tmpDir, ephemeral, err)
	}
	defer os.RemoveAll(tmpDir)
	if info, err := os.Stat(tmpDir); err != nil || !info.IsDir() {
		t.Fatalf("ephemeral dir %q not created cleanly: %v", tmpDir, err)
	}

	// Non-directory and missing paths rejected.
	filePath := filepath.Join(base, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWorkspaceRegistry([]string{filePath}); err == nil {
		t.Error("expected error for file path workspace")
	}
	if _, err := NewWorkspaceRegistry([]string{filepath.Join(base, "does-not-exist")}); err == nil {
		t.Error("expected error for missing workspace path")
	}
}

func TestValidationActionsContextsAndBodyLimits(t *testing.T) {
	for _, action := range []Action{ActionQueryAssist, ActionInvestigationDraft, ActionTopologyQA} {
		if err := ValidateAction(action); err != nil {
			t.Errorf("ValidateAction(%q) unexpected error: %v", action, err)
		}
		instr := DeveloperInstructionsForAction(action, true)
		if !strings.Contains(instr, string(action)) || !strings.Contains(instr, "CONTROLHUB_PERSONAL_TOKEN") {
			t.Errorf("DeveloperInstructionsForAction(%q) missing expected guidance: %q", action, instr)
		}
	}
	if err := ValidateAction("execute_sql"); err == nil {
		t.Error("expected unknown action to fail validation")
	}

	validKinds := []ContextKind{
		ContextKindQueryError,
		ContextKindQueryExplain,
		ContextKindQueryExecution,
		ContextKindServiceInvestigation,
		ContextKindSavedInvestigation,
		ContextKindTopology,
	}
	for _, kind := range validKinds {
		raw := json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"` + string(kind) + `","resourceId":42}`)
		if err := ValidateContextEnvelope(raw); err != nil {
			t.Errorf("ValidateContextEnvelope(%s) unexpected error: %v", kind, err)
		}
	}

	badContexts := []string{
		``,
		`null`,
		`[]`,
		`{"kind":"query_error"}`,
		`{"schema":"wrong/v1","kind":"query_error"}`,
		`{"schema":"controlhub.agent-context/v1"}`,
		`{"schema":"controlhub.agent-context/v1","kind":"arbitrary_shell"}`,
		`{"schema":"controlhub.agent-context/v1","schema":"controlhub.agent-context/v1","kind":"query_error"}`,
		`{"schema":"controlhub.agent-context/v1","kind":"query_error"}{}`,
	}
	for _, raw := range badContexts {
		if err := ValidateContextEnvelope(json.RawMessage(raw)); err == nil {
			t.Errorf("ValidateContextEnvelope(%q) expected error, got nil", raw)
		}
	}

	// Verify MaxBytesReader (4 KiB on /v1/pair) and DisallowUnknownFields.
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		PairingCode:    "CHB-VALIDCODE12345678901234",
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Oversized /v1/pair body -> 413.
	bigBody := `{"pairingCode":"` + strings.Repeat("A", MaxPairBodyBytes+100) + `"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", strings.NewReader(bigBody))
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized /v1/pair status = %d, want 413", rec.Code)
	}

	// Unknown JSON field -> 400.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", strings.NewReader(`{"pairingCode":"x","extra":true}`))
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field /v1/pair status = %d, want 400", rec.Code)
	}

	// Trailing second JSON object -> 400.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", strings.NewReader(`{"pairingCode":"x"}{"pairingCode":"y"}`))
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("multiple JSON objects status = %d, want 400", rec.Code)
	}

	// Non-JSON Content-Type -> 415.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", bytes.NewBufferString(`{"pairingCode":"x"}`))
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain Content-Type status = %d, want 415", rec.Code)
	}
}

func TestResolveMCPConfigValidation(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "controlhub-mcp")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nonExec := filepath.Join(dir, "nonexec")
	if err := os.WriteFile(nonExec, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid HTTPS + token + executable binary.
	cfg, ok, reason := ResolveMCPConfig(fakeBin, "https://controlhub.example.internal", "chmp_secret_123")
	if !ok || reason != "" || !cfg.Configured() {
		t.Fatalf("expected valid HTTPS MCP config, got ok=%v reason=%q cfg=%s", ok, reason, cfg.String())
	}
	if strings.Contains(cfg.String(), "chmp_secret_123") {
		t.Fatalf("MCPConfig.String() leaked PersonalToken: %s", cfg.String())
	}

	// Valid loopback HTTP + token + executable binary.
	if _, ok, reason := ResolveMCPConfig(fakeBin, "http://127.0.0.1:8080", "chmp_secret_123"); !ok {
		t.Fatalf("expected loopback HTTP MCP URL to succeed, got reason=%q", reason)
	}

	// Non-loopback HTTP rejected.
	if _, ok, reason := ResolveMCPConfig(fakeBin, "http://controlhub.example.internal", "chmp_secret_123"); ok {
		t.Fatal("expected non-loopback HTTP MCP URL to be rejected")
	} else if strings.Contains(reason, "chmp_secret_123") {
		t.Fatalf("error reason leaked token: %q", reason)
	}

	// Whitespace/control-char token rejected without leaking token.
	badTok := "chmp_bad\ntoken"
	if _, ok, reason := ResolveMCPConfig(fakeBin, "https://controlhub.example.internal", badTok); ok {
		t.Fatal("expected control-char token to be rejected")
	} else if strings.Contains(reason, badTok) {
		t.Fatalf("error reason leaked token: %q", reason)
	}

	// Non-executable binary rejected.
	if _, ok, _ := ResolveMCPConfig(nonExec, "https://controlhub.example.internal", "chmp_secret_123"); ok {
		t.Fatal("expected non-executable mcp binary to be rejected")
	}
}
