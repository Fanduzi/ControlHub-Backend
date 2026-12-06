package agentbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"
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
		"[localhost]:4318",
		"[127.0.0.1]:4318",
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
		"[localhost]:4318",
		"[localhost]",
		"[127.0.0.1]:4318",
		"[127.0.0.1]",
		"[::ffff:127.0.0.1]:4318",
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
		"https://console.example.com:443",
		"https://console.example.com",
		"http://localhost:80",
		"http://[::1]:80",
		"http://[0:0:0:0:0:0:0:1]:3000",
		"https://[0000::0001]:443",
		"https://[2001:0DB8:0000:0000:0000:0000:0000:0001]:8443",
		"https://[::ffff:192.0.2.1]",
		"https://[::ffff:192.0.2.1]:443",
		"http://[1:0:0:2:0:0:0:3]:80",
		"http://[1:0:0:2:0:0:3:4]:8080",
		"http://[2001:db8:0:1:2:3:4:5]:80",
		"http://localhost:3100",
		"http://127.0.0.1:3000",
		"http://127.0.0.1.:3000",
		"https://127.0.0.1.",
		"https://127.0.0.1..",
		"https://example.com.",
		"https://example.com..",
		"https://a..b",
		"https://.example.com",
		"https://.",
		"https://..",
		"https://" + strings.Repeat("a", 70) + ".example",
		"https://" + strings.Repeat(strings.Repeat("b", 50)+".", 6) + "example",
		"http://my_host.local:3000",
		"https://a`b.example",
		"https://a{b}.example",
		"https://-bad.example:3000",
		"https://bad-.example:3000",
		"https://console.example.com:80",
		"http://console.example.com:443",
	})
	if err != nil {
		t.Fatalf("ParseAllowedOrigins unexpected error: %v", err)
	}
	want := []string{
		"http://localhost:3000",
		"https://console.example.internal:8443",
		"https://console.example.com",
		"http://localhost",
		"http://[::1]",
		"http://[::1]:3000",
		"https://[::1]",
		"https://[2001:db8::1]:8443",
		"https://[::ffff:c000:201]",
		"http://[1:0:0:2::3]",
		"http://[1::2:0:0:3:4]:8080",
		"http://[2001:db8:0:1:2:3:4:5]",
		"http://localhost:3100",
		"http://127.0.0.1:3000",
		"https://127.0.0.1",
		"https://127.0.0.1..",
		"https://example.com.",
		"https://example.com..",
		"https://a..b",
		"https://.example.com",
		"https://.",
		"https://..",
		"https://" + strings.Repeat("a", 70) + ".example",
		"https://" + strings.Repeat(strings.Repeat("b", 50)+".", 6) + "example",
		"http://my_host.local:3000",
		"https://a`b.example",
		"https://a{b}.example",
		"https://-bad.example:3000",
		"https://bad-.example:3000",
		"https://console.example.com:80",
		"http://console.example.com:443",
	}
	if len(ordered) != len(want) || len(set) != len(want) {
		t.Fatalf("expected %d canonical origins, got %v", len(want), ordered)
	}
	for i, w := range want {
		if ordered[i] != w {
			t.Fatalf("ordered[%d] = %q, want %q (all=%v)", i, ordered[i], w, ordered)
		}
	}

	// Verify middleware matches browser-serialized default-port and WHATWG IPv6
	// Origin headers (including IPv4-mapped ::ffff:c000:201) against expanded/explicit configs.
	srv, err := NewServer(Config{
		AllowedOrigins: []string{
			"https://console.example.com:443",
			"http://localhost:80",
			"http://[0:0:0:0:0:0:0:1]:3000",
			"https://[0000::0001]:443",
			"https://[::ffff:192.0.2.1]:443",
		},
		PairingCode: "CHB-DEFAULTPORTORIGIN123456",
	})
	if err != nil {
		t.Fatalf("NewServer default-port/IPv6 origins: %v", err)
	}
	for _, browserOrigin := range []string{
		"https://console.example.com",
		"http://localhost",
		"http://[::1]:3000",
		"https://[::1]",
		"https://[::ffff:c000:201]",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/health", nil)
		req.Header.Set("Origin", browserOrigin)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != browserOrigin {
			t.Fatalf("Origin %q rejected: status=%d ACAO=%q", browserOrigin, rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
		}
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
		{"https://example.com#"},
		{"https://example.com?"},
		{"http://user:pass@localhost:3000"},
		{"ftp://localhost:3000"},
		{"localhost:3000"},
		{"http://localhost:"},
		{"http://[::1]:"},
		{"http://[localhost]:3000"},
		{"http://[127.0.0.1]:3000"},
		{"http://127.1:3000"},
		{"http://127.1.:3000"},
		{"http://0177.0.0.1:3000"},
		{"http://0177.0.0.1.:3000"},
		{"http://0x7f.1:3000"},
		{"http://0x7f.1.:3000"},
		{"http://127.0x1:3000"},
		{"http://2130706433:3000"},
		{"http://2130706433.:3000"},
		{"http://127.0.0.256.:3000"},
		{"https://bücher.example"},
		{"https://xn--a.example"},
		{"https://xn--.example"},
		{"https://xn---.example"},
		{"https://xn--abc-.example"},
		{"https://xn--12345678901234567890.example"},
		{"http://foo%2ebar.com:3000"},
		{"http://127%2e0%2e0%2e1:3000"},
		{"http://foo^bar.example:3000"},
		{"https://a\\b.example"},
		{"https://a<b.example"},
		{"https://a>b.example"},
		{"https://a|b.example"},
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
		req.Header.Set("Access-Control-Request-Method", "POST")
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

	t.Run("multiple Origin headers rejected fail-closed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/health", nil)
		req.Header.Add("Origin", "http://localhost:3000")
		req.Header.Add("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("multiple Origin status = %d, want 403", rec.Code)
		}
	})

	t.Run("bracketed non-IPv6 Host rejected fail-closed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4318/v1/health", nil)
		req.Host = "[localhost]:4318"
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("[localhost]:4318 status = %d, want 403", rec.Code)
		}
	})

	t.Run("strict OPTIONS preflight rejects missing/disallowed method or headers", func(t *testing.T) {
		// Missing Access-Control-Request-Method -> 403
		req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:4318/v1/sessions", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("missing ACRM status = %d, want 403", rec.Code)
		}

		// Disallowed method PUT -> 403
		req = httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:4318/v1/sessions", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Access-Control-Request-Method", "PUT")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("PUT ACRM status = %d, want 403", rec.Code)
		}

		// Disallowed custom request header -> 403
		req = httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:4318/v1/sessions", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Access-Control-Request-Method", "POST")
		req.Header.Set("Access-Control-Request-Headers", "Authorization, X-Evil")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("disallowed ACRH status = %d, want 403", rec.Code)
		}
	})
}

func TestWorkspaceRegistryRejectsSymlinkTargetWithControlChars(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("newline in filename is disallowed by Windows filesystem")
	}
	base := t.TempDir()
	badTarget := filepath.Join(base, "bad\ntarget")
	if err := os.MkdirAll(badTarget, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	cleanLink := filepath.Join(base, "clean-link")
	if err := os.Symlink(badTarget, cleanLink); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	reg, err := NewWorkspaceRegistry([]string{cleanLink})
	if err == nil || !strings.Contains(err.Error(), "control characters") {
		t.Fatalf("NewWorkspaceRegistry(%q) = (%v, %v), want control characters error", cleanLink, reg, err)
	}
}

func TestWorkspaceRegistryEphemeralFallbackDir(t *testing.T) {
	reg, err := NewWorkspaceRegistry(nil)
	if err != nil {
		t.Fatalf("NewWorkspaceRegistry(nil): %v", err)
	}
	// Unknown workspaceId fails closed.
	if _, _, err := reg.Resolve("ws-999"); err == nil {
		t.Fatal("expected error for unknown workspaceId")
	}
	// Empty workspaceId allocates a clean ephemeral temp dir (0o500 on Unix; best-effort on Windows).
	tmpDir, ephemeral, err := reg.Resolve("")
	if err != nil || !ephemeral || tmpDir == "" {
		t.Fatalf("Resolve(\"\") = (%q, %v, %v)", tmpDir, ephemeral, err)
	}
	info, err := os.Stat(tmpDir)
	if err != nil || !info.IsDir() {
		removeSessionWorkspace(tmpDir)
		t.Fatalf("ephemeral dir %q not created cleanly: %v", tmpDir, err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o500 {
			removeSessionWorkspace(tmpDir)
			t.Fatalf("ephemeral dir mode = %#o, want 0500", perm)
		}
	} else {
		if entries, rErr := os.ReadDir(tmpDir); rErr != nil || len(entries) != 0 {
			removeSessionWorkspace(tmpDir)
			t.Fatalf("ephemeral dir %q not readable/empty on Windows: entries=%d err=%v", tmpDir, len(entries), rErr)
		}
	}
	removeSessionWorkspace(tmpDir)
	if _, err := os.Stat(tmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ephemeral dir %q to be removed, stat err = %v", tmpDir, err)
	}
}

func TestWorkspaceRegistrySymlinksAndDedup(t *testing.T) {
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
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows without elevated privileges: %v", err)
		}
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

	// Symlink-swap TOCTOU detection: swapping a registered workspace symlink
	// after startup MUST fail closed on Resolve().
	swapLink := filepath.Join(base, "swap-ws")
	if err := os.Symlink(realRepo, swapLink); err != nil {
		t.Fatal(err)
	}
	swapReg, err := NewWorkspaceRegistry([]string{swapLink})
	if err != nil {
		t.Fatalf("NewWorkspaceRegistry(swapLink): %v", err)
	}
	if err := os.Remove(swapLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secondRepo, swapLink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := swapReg.Resolve("ws-1"); err == nil {
		t.Fatal("expected symlink-swapped workspace to fail closed on Resolve()")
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

	validPairs := []struct {
		action Action
		kind   ContextKind
	}{
		{ActionQueryAssist, ContextKindQueryError},
		{ActionQueryAssist, ContextKindQueryExplain},
		{ActionQueryAssist, ContextKindQueryExecution},
		{ActionInvestigationDraft, ContextKindServiceInvestigation},
		{ActionInvestigationDraft, ContextKindSavedInvestigation},
		{ActionTopologyQA, ContextKindTopology},
	}
	for _, tc := range validPairs {
		raw := json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"` + string(tc.kind) + `","rootResourceId":42}`)
		if err := ValidateContextEnvelope(tc.action, raw); err != nil {
			t.Errorf("ValidateContextEnvelope(%s, %s) unexpected error: %v", tc.action, tc.kind, err)
		}
	}

	// Action <-> kind mismatches fail closed.
	mismatchPairs := []struct {
		action Action
		kind   ContextKind
	}{
		{ActionQueryAssist, ContextKindTopology},
		{ActionQueryAssist, ContextKindServiceInvestigation},
		{ActionInvestigationDraft, ContextKindQueryError},
		{ActionInvestigationDraft, ContextKindTopology},
		{ActionTopologyQA, ContextKindQueryExplain},
		{ActionTopologyQA, ContextKindSavedInvestigation},
	}
	for _, tc := range mismatchPairs {
		raw := json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"` + string(tc.kind) + `"}`)
		if err := ValidateContextEnvelope(tc.action, raw); err == nil {
			t.Errorf("ValidateContextEnvelope(%s, %s) expected mismatch error, got nil", tc.action, tc.kind)
		}
	}

	// Topology privacy and rootResourceId constraints.
	if err := ValidateContextEnvelope(ActionTopologyQA, json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"rootResourceId":7}}`)); err != nil {
		t.Errorf("valid topology subject failed: %v", err)
	}
	badTopologyContexts := []string{
		`{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"rootResourceId":7,"displayName":"Prod DB"}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"DisplayName":"Prod DB"}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"rootResourceId":0}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"rootResourceId":"42"}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":0}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":-5}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":1.5}`,
	}
	for _, raw := range badTopologyContexts {
		if err := ValidateContextEnvelope(ActionTopologyQA, json.RawMessage(raw)); err == nil {
			t.Errorf("ValidateContextEnvelope(topology_qa, %q) expected error, got nil", raw)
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
		`{"schema":"controlhub.agent-context/v1","SCHEMA":"controlhub.agent-context/v1","kind":"query_error"}`,
		`{"Schema":"controlhub.agent-context/v1","kind":"query_error"}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","Subject":{"rootResourceId":1}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"RootResourceId":1}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"query_error"}{}`,
	}
	for _, raw := range badContexts {
		if err := ValidateContextEnvelope("", json.RawMessage(raw)); err == nil {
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

	// Duplicate, case-folded, and wrong-case JSON fields -> 400.
	for _, dupBody := range []string{
		`{"pairingCode":"a","pairingCode":"b"}`,
		`{"pairingCode":"a","PAIRINGCODE":"b"}`,
		`{"PairingCode":"a"}`,
	} {
		req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/pair", strings.NewReader(dupBody))
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("duplicate/case-variant JSON field %s status = %d, want 400", dupBody, rec.Code)
		}
	}
}

func TestResolveMCPConfigValidation(t *testing.T) {
	dir := t.TempDir()
	fakeBin := createPortableTestMCPBinary(t, dir, "controlhub-mcp")
	oldBin := createPortableTestMCPBinary(t, dir, "old-controlhub-mcp")
	nonCapBin := createPortableTestMCPBinary(t, dir, "nocap-controlhub-mcp")
	noEnvFlagBin := createPortableTestMCPBinary(t, dir, "noenvflag-controlhub-mcp")
	nonExec := filepath.Join(dir, "nonexec")
	if err := os.WriteFile(nonExec, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid HTTPS + chmp_ token + capable executable binary.
	cfg, ok, reason := ResolveMCPConfig(fakeBin, "https://controlhub.example.internal", "chmp_secret_123")
	if !ok || reason != "" || !cfg.Configured() || cfg.AllowInsecureLoopback {
		t.Fatalf("expected valid HTTPS MCP config, got ok=%v reason=%q cfg=%+v", ok, reason, cfg)
	}
	if strings.Contains(cfg.String(), "chmp_secret_123") {
		t.Fatalf("MCPConfig.String() leaked PersonalToken: %s", cfg.String())
	}

	// Older binary failing --print-capabilities probe fails closed!
	if _, ok, reason := ResolveMCPConfig(oldBin, "https://controlhub.example.internal", "chmp_secret_123"); ok {
		t.Fatal("expected old controlhub-mcp binary without --print-capabilities to fail closed")
	} else if !strings.Contains(reason, "capability") {
		t.Fatalf("unexpected reason for old binary: %q", reason)
	}
	if _, ok, _ := ResolveMCPConfig(nonCapBin, "https://controlhub.example.internal", "chmp_secret_123"); ok {
		t.Fatal("expected binary advertising supportsAllowedTools=false to fail closed")
	}
	if _, ok, _ := ResolveMCPConfig(noEnvFlagBin, "https://controlhub.example.internal", "chmp_secret_123"); ok {
		t.Fatal("expected binary advertising supportsEnvVarFlags=false to fail closed")
	}

	// Loopback HTTP REJECTED without CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1.
	t.Setenv("CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK", "")
	if _, ok, reason := ResolveMCPConfig(fakeBin, "http://127.0.0.1:8080", "chmp_secret_123"); ok {
		t.Fatal("expected loopback HTTP MCP URL to be rejected without CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1")
	} else if !strings.Contains(reason, "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Numeric loopback HTTP ALLOWED when CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1 is set.
	t.Setenv("CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK", "1")
	if cfgHTTP, ok, reason := ResolveMCPConfig(fakeBin, "http://127.0.0.1:8080", "chmp_secret_123"); !ok || !cfgHTTP.AllowInsecureLoopback {
		t.Fatalf("expected numeric loopback HTTP MCP URL to succeed with opt-in, got ok=%v allow=%v reason=%q", ok, cfgHTTP.AllowInsecureLoopback, reason)
	}
	if cfgIPv6, ok, reason := ResolveMCPConfig(fakeBin, "http://[::1]:8080", "chmp_secret_123"); !ok || !cfgIPv6.AllowInsecureLoopback {
		t.Fatalf("expected [::1] HTTP MCP URL to succeed with opt-in, got ok=%v reason=%q", ok, reason)
	}

	// http://localhost is REJECTED even with CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1
	// to stay 100% aligned with internal/mcpserver.NewUpstream numeric loopback check.
	if _, ok, _ := ResolveMCPConfig(fakeBin, "http://localhost:8080", "chmp_secret_123"); ok {
		t.Fatal("expected http://localhost to be rejected (must be numeric loopback IP)")
	}

	// Non-loopback HTTP rejected even with opt-in.
	if _, ok, reason := ResolveMCPConfig(fakeBin, "http://controlhub.example.internal", "chmp_secret_123"); ok {
		t.Fatal("expected non-loopback HTTP MCP URL to be rejected")
	} else if strings.Contains(reason, "chmp_secret_123") {
		t.Fatalf("error reason leaked token: %q", reason)
	}

	// Token missing chmp_ prefix rejected without leaking token.
	nonPrefixTok := "plain_secret_without_prefix"
	if _, ok, reason := ResolveMCPConfig(fakeBin, "https://controlhub.example.internal", nonPrefixTok); ok {
		t.Fatal("expected token without chmp_ prefix to be rejected")
	} else if strings.Contains(reason, nonPrefixTok) {
		t.Fatalf("error reason leaked token: %q", reason)
	}

	// Whitespace/control-char token rejected without leaking token.
	badTok := "chmp_bad\ntoken"
	if _, ok, reason := ResolveMCPConfig(fakeBin, "https://controlhub.example.internal", badTok); ok {
		t.Fatal("expected control-char token to be rejected")
	} else if strings.Contains(reason, badTok) {
		t.Fatalf("error reason leaked token: %q", reason)
	}

	// Non-executable binary rejected (POSIX execute-bit check on Unix;
	// on Windows a plain text file still fails --print-capabilities exec/probe).
	if runtime.GOOS != "windows" {
		if _, ok, _ := ResolveMCPConfig(nonExec, "https://controlhub.example.internal", "chmp_secret_123"); ok {
			t.Fatal("expected non-executable mcp binary to be rejected")
		}
	} else {
		if _, ok, _ := ResolveMCPConfig(dir, "https://controlhub.example.internal", "chmp_secret_123"); ok {
			t.Fatal("expected directory mcp path to be rejected")
		}
	}
}

func TestASCIIOriginRejectsPunycodeFailClosed(t *testing.T) {
	rejected := []struct {
		name   string
		origin string
	}{
		{"bare_zwnj_punycode", "https://xn--1ug.example"},
		{"bare_zwj_punycode", "https://xn--0ug.example"},
		{"german_umlaut_punycode", "https://xn--bcher-kva.example"},
		{"german_umlaut_trailing_dot", "https://xn--bcher-kva.example."},
		{"uppercase_XN_punycode", "https://XN--BCHER-KVA.example"},
		{"mixed_case_Xn_subdomain", "https://app.Xn--fsq.example"},
		{"greek_punycode", "https://xn--nxasmq6b.example"},
		{"emoji_punycode", "https://xn--ls8h.example"},
		{"raw_unicode_hostname", "https://bücher.example"},
	}
	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if _, list, err := ParseAllowedOrigins([]string{tc.origin}); err == nil {
				t.Fatalf("ParseAllowedOrigins(%q) = %v, want fail-closed error", tc.origin, list)
			} else if !strings.Contains(err.Error(), "internationalized/Punycode (xn--) origins are not supported") {
				t.Fatalf("ParseAllowedOrigins(%q) err = %q, want clear Punycode unsupported message", tc.origin, err.Error())
			}
		})
	}

	accepted := []struct {
		name   string
		origin string
		want   string
	}{
		{"ascii_hostname", "https://console.example.internal", "https://console.example.internal"},
		{"ascii_trailing_dot", "https://console.example.com.", "https://console.example.com."},
		{"ascii_underscore_braces_backtick", "https://my_host.`a`{b}.example", "https://my_host.`a`{b}.example"},
		{"ipv4_trailing_dot", "http://127.0.0.1.:3000", "http://127.0.0.1:3000"},
		{"ipv6_default_port", "https://[0:0:0:0:0:0:0:1]:443", "https://[::1]"},
	}
	for _, tc := range accepted {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			_, list, err := ParseAllowedOrigins([]string{tc.origin})
			if err != nil || len(list) != 1 || list[0] != tc.want {
				t.Fatalf("ParseAllowedOrigins(%q) = (%v, %v), want ([%q], nil)", tc.origin, list, err, tc.want)
			}
		})
	}
}

// TestStreamRedactorClonesRetainedSuffix verifies Round-20 Item 11: retained
// streaming redaction tail suffixes are cloned so a short suffix never pins a
// large delta chunk's backing allocation in memory.
func TestStreamRedactorClonesRetainedSuffix(t *testing.T) {
	redactor := newSecretRedactor("chmp_super_secret_token")
	sr := newStreamRedactor(redactor)

	bigChunk := strings.Repeat("a", 65536) + "chmp_"
	emit := sr.Delta("k1", bigChunk)
	if len(emit) != 65536 {
		t.Fatalf("emit len = %d, want 65536", len(emit))
	}
	rem := sr.streams["k1"].buf
	if rem != "chmp_" {
		t.Fatalf("retained remainder = %q, want %q", rem, "chmp_")
	}
	bigBase := uintptr(unsafe.Pointer(unsafe.StringData(bigChunk)))
	bigEnd := bigBase + uintptr(len(bigChunk))
	remPtr := uintptr(unsafe.Pointer(unsafe.StringData(rem)))
	if remPtr >= bigBase && remPtr < bigEnd {
		t.Fatal("retained streaming redaction suffix still aliases large delta chunk backing array")
	}

	// Also verify incomplete trailing UTF-8 byte path clones the remainder.
	srEmpty := newStreamRedactor(newSecretRedactor())
	utf8Chunk := strings.Repeat("b", 65536) + "\xe4\xb8" // first 2 bytes of 3-byte '中'
	_ = srEmpty.Delta("k2", utf8Chunk)
	remUTF8 := srEmpty.streams["k2"].buf
	if remUTF8 != "\xe4\xb8" {
		t.Fatalf("retained UTF-8 remainder = %q, want %q", remUTF8, "\xe4\xb8")
	}
	uBase := uintptr(unsafe.Pointer(unsafe.StringData(utf8Chunk)))
	uEnd := uBase + uintptr(len(utf8Chunk))
	uRemPtr := uintptr(unsafe.Pointer(unsafe.StringData(remUTF8)))
	if uRemPtr >= uBase && uRemPtr < uEnd {
		t.Fatal("retained UTF-8 suffix still aliases large delta chunk backing array")
	}
}

func TestSecretRedactorRound31OverlappingSpans(t *testing.T) {
	cases := []struct {
		name    string
		secrets []string
		input   string
		want    string
	}{
		{
			name:    "shorter_and_longer_overlap",
			secrets: []string{"abcde", "bcdefg"},
			input:   "abcdefg",
			want:    "[REDACTED]",
		},
		{
			name:    "shorter_and_longer_overlap_with_surrounding_text",
			secrets: []string{"abcde", "bcdefg"},
			input:   "pre_abcdefg_post",
			want:    "pre_[REDACTED]_post",
		},
		{
			name:    "equal_length_overlap",
			secrets: []string{"abcde", "cdefg"},
			input:   "abcdefg",
			want:    "[REDACTED]",
		},
		{
			name:    "transitive_three_secret_chain",
			secrets: []string{"abcd", "cdef", "efgh"},
			input:   "0abcdefgh9",
			want:    "0[REDACTED]9",
		},
		{
			name:    "adjacent_disjoint_matches_not_merged",
			secrets: []string{"abc"},
			input:   "abcabc",
			want:    "[REDACTED][REDACTED]",
		},
		{
			name:    "partial_non_matching_tail_preserved",
			secrets: []string{"abc", "bcdef"},
			input:   "xabcd",
			want:    "x[REDACTED]d",
		},
		{
			name:    "self_overlapping_pattern_exact",
			secrets: []string{"aba"},
			input:   "abababa",
			want:    "[REDACTED]",
		},
		{
			name:    "self_overlapping_pattern_with_non_secret_suffix",
			secrets: []string{"aba"},
			input:   "abababx",
			want:    "[REDACTED]bx",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			red := newSecretRedactor(tc.secrets...)
			if got := red.scrubString(tc.input); got != tc.want {
				t.Fatalf("scrubString(%q) = %q, want %q", tc.input, got, tc.want)
			}
			for _, sec := range tc.secrets {
				if strings.Contains(tc.want, sec) {
					t.Fatalf("test setup error: want %q contains secret %q", tc.want, sec)
				}
			}
		})
	}
}

func TestStreamRedactorRound31OverlappingSpans(t *testing.T) {
	cases := []struct {
		name    string
		secrets []string
		input   string
		want    string
	}{
		{
			name:    "shorter_and_longer_overlap",
			secrets: []string{"abcde", "bcdefg"},
			input:   "xabcdefgy",
			want:    "x[REDACTED]y",
		},
		{
			name:    "equal_length_overlap",
			secrets: []string{"abcde", "cdefg"},
			input:   "xabcdefgy",
			want:    "x[REDACTED]y",
		},
		{
			name:    "transitive_three_secret_chain",
			secrets: []string{"abcd", "cdef", "efgh"},
			input:   "0abcdefgh9",
			want:    "0[REDACTED]9",
		},
		{
			name:    "short_plus_mid_plus_long_prefix",
			secrets: []string{"abc", "bcd", "bcdef"},
			input:   "abcdefg",
			want:    "[REDACTED]g",
		},
		{
			name:    "prefix_and_overlap_combo",
			secrets: []string{"abcd", "abcdef", "cdefgh"},
			input:   "1abcdefgh2",
			want:    "1[REDACTED]2",
		},
		{
			name:    "partial_overlap_ends_before_second_completes",
			secrets: []string{"abc", "bcdef"},
			input:   "xabcd",
			want:    "x[REDACTED]d",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			red := newSecretRedactor(tc.secrets...)
			// 1. Byte-by-byte streaming.
			srByte := newStreamRedactor(red)
			var byteOut strings.Builder
			for i := 0; i < len(tc.input); i++ {
				byteOut.WriteString(srByte.Delta("s", tc.input[i:i+1]))
				if st, ok := srByte.streams["s"]; ok && len(st.buf) >= red.maxLen {
					t.Fatalf("byte-by-byte holdback len=%d >= maxLen=%d (buf=%q)", len(st.buf), red.maxLen, st.buf)
				}
			}
			byteOut.WriteString(srByte.Flush("s"))
			if got := byteOut.String(); got != tc.want {
				t.Fatalf("byte-by-byte stream = %q, want %q", got, tc.want)
			}

			// 2. Every possible 2-chunk split point.
			for split := 1; split < len(tc.input); split++ {
				sr := newStreamRedactor(red)
				var out strings.Builder
				out.WriteString(sr.Delta("s", tc.input[:split]))
				if st, ok := sr.streams["s"]; ok && len(st.buf) >= red.maxLen {
					t.Fatalf("split=%d holdback len=%d >= maxLen=%d (buf=%q)", split, len(st.buf), red.maxLen, st.buf)
				}
				out.WriteString(sr.Delta("s", tc.input[split:]))
				out.WriteString(sr.Flush("s"))
				if got := out.String(); got != tc.want {
					t.Fatalf("2-chunk split=%d (%q | %q) = %q, want %q", split, tc.input[:split], tc.input[split:], got, tc.want)
				}
			}

			// 3. Every possible 3-chunk split point.
			for s1 := 1; s1 < len(tc.input)-1; s1++ {
				for s2 := s1 + 1; s2 < len(tc.input); s2++ {
					sr := newStreamRedactor(red)
					var out strings.Builder
					out.WriteString(sr.Delta("s", tc.input[:s1]))
					out.WriteString(sr.Delta("s", tc.input[s1:s2]))
					out.WriteString(sr.Delta("s", tc.input[s2:]))
					out.WriteString(sr.Flush("s"))
					if got := out.String(); got != tc.want {
						t.Fatalf("3-chunk split=(%d,%d) = %q, want %q", s1, s2, got, tc.want)
					}
				}
			}
		})
	}

	// Repeating overlapping stream ("aba" over >10 KiB of "ab...a"): remainder
	// MUST stay strictly < maxLen at every chunk and emit a single "[REDACTED]"
	// with zero leaked secret bytes.
	t.Run("repeating_overlap_stream_bounded_holdback", func(t *testing.T) {
		red := newSecretRedactor("aba")
		stream := strings.Repeat("ab", 5*1024) + "a" // 10,241 bytes, every byte covered by overlapping "aba"
		for _, chunkSize := range []int{1, 2, 3, 7, 64} {
			sr := newStreamRedactor(red)
			var out strings.Builder
			for off := 0; off < len(stream); off += chunkSize {
				end := off + chunkSize
				if end > len(stream) {
					end = len(stream)
				}
				out.WriteString(sr.Delta("s", stream[off:end]))
				if st, ok := sr.streams["s"]; ok {
					if len(st.buf) >= red.maxLen {
						t.Fatalf("chunkSize=%d off=%d: remainder len=%d >= maxLen=%d", chunkSize, off, len(st.buf), red.maxLen)
					}
					if st.redactedPrefix < 0 || st.redactedPrefix > len(st.buf) {
						t.Fatalf("chunkSize=%d off=%d: invalid redactedPrefix=%d for len(buf)=%d", chunkSize, off, st.redactedPrefix, len(st.buf))
					}
				}
			}
			out.WriteString(sr.Flush("s"))
			if got := out.String(); got != "[REDACTED]" {
				t.Fatalf("chunkSize=%d repeating overlap stream = %q, want %q", chunkSize, got, "[REDACTED]")
			}
		}
	})
}

func TestProbeMCPCapabilitiesMinimalEnvStripsProviderKeys(t *testing.T) {
	// Round-39 Item 6: --print-capabilities probe subprocess MUST run with
	// minimalProbeEnv (minimal OS execution vars ONLY) and NEVER inherit
	// provider API keys (OPENAI_API_KEY, ANTHROPIC_API_KEY, etc.) or host secrets.
	filtered := minimalProbeEnv([]string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/dev",
		"TMPDIR=/tmp",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"DYLD_LIBRARY_PATH=/opt/lib",
		"OPENAI_API_KEY=sk-live-openai-secret",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"GEMINI_API_KEY=gemini-secret",
		"CONTROLHUB_PERSONAL_TOKEN=chmp_secret_123",
		"DATABASE_URL=postgres://secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
	})
	joined := strings.Join(filtered, "\n")
	for _, want := range []string{"PATH=/usr/bin:/bin", "HOME=/Users/dev", "TMPDIR=/tmp", "LANG=en_US.UTF-8", "LC_ALL=C.UTF-8", "DYLD_LIBRARY_PATH=/opt/lib"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("minimalProbeEnv dropped required OS var %q: %v", want, filtered)
		}
	}
	for _, forbid := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "CONTROLHUB_PERSONAL_TOKEN", "DATABASE_URL", "AWS_SECRET_ACCESS_KEY"} {
		if strings.Contains(joined, forbid) {
			t.Fatalf("minimalProbeEnv leaked forbidden var %q: %v", forbid, filtered)
		}
	}

	// Execute a real --print-capabilities subprocess that fails with exit code 3
	// if any provider API key or ControlHub/host secret is present in its env!
	t.Setenv("OPENAI_API_KEY", "sk-probe-must-not-see-openai")
	t.Setenv("ANTHROPIC_API_KEY", "sk-probe-must-not-see-anthropic")
	t.Setenv("GEMINI_API_KEY", "probe-must-not-see-gemini")
	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", "chmp_probe_must_not_see")
	t.Setenv("DATABASE_URL", "postgres://probe-must-not-see")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-probe-must-not-see")

	bin := createPortableTestMCPBinary(t, t.TempDir(), "envcheck-controlhub-mcp")
	caps, err := probeMCPBinaryCapabilities(bin)
	if err != nil {
		t.Fatalf("probeMCPBinaryCapabilities leaked forbidden env var into probe subprocess: %v", err)
	}
	if !caps.SupportsAllowedTools || !caps.SupportsEnvVarFlags || !caps.SupportsLifecycleSock {
		t.Fatalf("unexpected caps from envcheck probe: %+v", caps)
	}
}
