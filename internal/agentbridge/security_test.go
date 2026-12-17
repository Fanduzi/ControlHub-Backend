package agentbridge

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"
)

func TestValidateLoopbackAddr(t *testing.T) {
	valid := []string{
		"127.0.0.1:4318",
		"127.0.0.1:0",
		"[::1]:4318",
		"[::1]:0",
		"localhost:4318",
		"LOCALHOST:0",
	}
	for _, addr := range valid {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		":4318",
		"0.0.0.0:4318",
		"[::]:4318",
		"192.168.1.10:4318",
		"10.0.0.1:4318",
		"example.com:4318",
		"[localhost]:4318",
		"[127.0.0.1]:4318",
		"127.0.0.2:4318",
		"127.0.0.1:70000",
		"127.0.0.1:-1",
		"127.0.0.1",
	}
	for _, addr := range invalid {
		if err := ValidateLoopbackAddr(addr); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) expected error, got nil", addr)
		}
	}
}

func TestValidateBoundListenerAddr(t *testing.T) {
	if err := ValidateBoundListenerAddr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4318}); err != nil {
		t.Errorf("expected 127.0.0.1 valid: %v", err)
	}
	if err := ValidateBoundListenerAddr(&net.TCPAddr{IP: net.ParseIP("::1"), Port: 4318}); err != nil {
		t.Errorf("expected ::1 valid: %v", err)
	}
	if err := ValidateBoundListenerAddr(&net.TCPAddr{IP: net.ParseIP("0.0.0.0"), Port: 4318}); err == nil {
		t.Error("expected 0.0.0.0 rejected")
	}
	if err := ValidateBoundListenerAddr(&net.TCPAddr{IP: net.ParseIP("10.0.0.5"), Port: 4318}); err == nil {
		t.Error("expected 10.0.0.5 rejected")
	}
	if err := ValidateBoundListenerAddr(&net.UnixAddr{Name: "/tmp/x.sock", Net: "unix"}); err == nil {
		t.Error("expected non-TCP addr rejected")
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
	for _, h := range valid {
		if !ValidateLoopbackHost(h) {
			t.Errorf("ValidateLoopbackHost(%q) = false, want true", h)
		}
	}

	invalid := []string{
		"",
		"evil.example",
		"127.0.0.1.evil.example:4318",
		"localhost.evil.example",
		"[localhost]:4318",
		"[127.0.0.1]:4318",
		"::1",
		"localhost:0",
		"127.0.0.1:99999",
		"localhost:4318/path",
		"user@localhost:4318",
		"127.0.0.1\r\n",
	}
	for _, h := range invalid {
		if ValidateLoopbackHost(h) {
			t.Errorf("ValidateLoopbackHost(%q) = true, want false", h)
		}
	}
}

func TestParseAllowedOrigins(t *testing.T) {
	set, ordered, err := ParseAllowedOrigins([]string{
		"HTTP://LOCALHOST:80",
		"https://Console.Example:443",
		"http://localhost:3000",
		"http://localhost:3000", // duplicate
		"http://[0:0:0:0:0:0:0:1]:3000",
		"http://127.0.0.1:3100",
	})
	if err != nil {
		t.Fatalf("ParseAllowedOrigins valid: %v", err)
	}
	want := []string{
		"http://localhost",
		"https://console.example",
		"http://localhost:3000",
		"http://[::1]:3000",
		"http://127.0.0.1:3100",
	}
	if len(ordered) != len(want) || len(set) != len(want) {
		t.Fatalf("ordered = %v, want %v", ordered, want)
	}
	for i, w := range want {
		if ordered[i] != w {
			t.Errorf("ordered[%d] = %q, want %q", i, ordered[i], w)
		}
	}

	invalidCases := [][]string{
		nil,
		{""},
		{"*"},
		{"https://*.example.com"},
		{"http://localhost:3000/"},
		{"http://localhost:3000/path"},
		{"http://localhost:3000?a=1"},
		{"http://localhost:3000#frag"},
		{"http://user:pass@localhost:3000"},
		{"ftp://localhost:3000"},
		{"http://localhost:0"},
		{"http://localhost:"},
		{"http://xn--bcher-kva.example"},
		{"http://127.0.0.1%20:3000"},
		{"https://bücher.example"},
		{"http://[::1%25lo0]:3000"},
		{"http://localhost\\evil.com"},
	}
	for _, raw := range invalidCases {
		if _, _, err := ParseAllowedOrigins(raw); err == nil {
			t.Errorf("ParseAllowedOrigins(%v) expected error, got nil", raw)
		}
	}
}

func TestSecurityMiddlewareBoundaries(t *testing.T) {
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000", "https://console.internal"},
		PairingCode:    "CHB-TESTPAIRINGCODE12345678",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(t.Context())

	doReq := func(method, path, host string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Host = host
		for k, v := range headers {
			req.Header.Add(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Non-loopback Host header rejected (DNS-rebinding defense).
	rec := doReq(http.MethodGet, "/v1/health", "rebind.evil.test:4318", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DNS rebind status = %d, want 403", rec.Code)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
		t.Fatalf("missing Vary header: %q", rec.Header().Get("Vary"))
	}

	// 2. GET /v1/health allows missing Origin, but rejects untrusted or duplicate Origin.
	if rec := doReq(http.MethodGet, "/v1/health", "127.0.0.1:4318", nil); rec.Code != http.StatusOK {
		t.Fatalf("health without Origin = %d, want 200", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/v1/health", "127.0.0.1:4318", map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Fatalf("health with untrusted Origin = %d, want 403", rec.Code)
	}
	dupReq := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	dupReq.Host = "127.0.0.1:4318"
	dupReq.Header.Add("Origin", "http://localhost:3000")
	dupReq.Header.Add("Origin", "http://localhost:3000")
	dupRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusForbidden {
		t.Fatalf("duplicate Origin = %d, want 403", dupRec.Code)
	}

	// 3. Non-health routes reject missing Origin.
	if rec := doReq(http.MethodPost, "/v1/pair", "127.0.0.1:4318", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /v1/pair without Origin = %d, want 403", rec.Code)
	}

	// 4. Preflight OPTIONS enforces origin, method, headers, and Chromium PNA.
	preRec := doReq(http.MethodOptions, "/v1/sessions", "127.0.0.1:4318", map[string]string{
		"Origin":                                 "https://console.internal",
		"Access-Control-Request-Method":          "POST",
		"Access-Control-Request-Headers":         "Authorization, Content-Type",
		"Access-Control-Request-Private-Network": "true",
	})
	if preRec.Code != http.StatusNoContent {
		t.Fatalf("valid preflight = %d, want 204", preRec.Code)
	}
	if preRec.Header().Get("Access-Control-Allow-Origin") != "https://console.internal" {
		t.Fatalf("ACA-Origin = %q", preRec.Header().Get("Access-Control-Allow-Origin"))
	}
	if preRec.Header().Get("Access-Control-Allow-Private-Network") != "true" {
		t.Fatalf("missing PNA header")
	}

	// Disallowed method/header/PNA value rejected.
	if rec := doReq(http.MethodOptions, "/v1/sessions", "127.0.0.1:4318", map[string]string{
		"Origin":                        "http://localhost:3000",
		"Access-Control-Request-Method": "PUT",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight method = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodOptions, "/v1/sessions", "127.0.0.1:4318", map[string]string{
		"Origin":                         "http://localhost:3000",
		"Access-Control-Request-Method":  "POST",
		"Access-Control-Request-Headers": "X-Custom-Header",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight header = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodOptions, "/v1/sessions", "127.0.0.1:4318", map[string]string{
		"Origin":                                 "http://localhost:3000",
		"Access-Control-Request-Method":          "GET",
		"Access-Control-Request-Private-Network": "false",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("invalid PNA value = %d, want 403", rec.Code)
	}
}

func TestSecretRedactorAndCrossChunkStreaming(t *testing.T) {
	const token = "chmp_super_secret_token_987654"
	const mcpURL = "https://private-ch.internal:8443"

	redactor := newSecretRedactor(token, mcpURL)
	if got := redactor.scrubString("use " + token + " against " + mcpURL); strings.Contains(got, token) || strings.Contains(got, mcpURL) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("scrubString leaked secret: %q", got)
	}

	// Split both secrets arbitrarily across tiny chunks + multi-byte UTF-8 characters.
	sr := newStreamRedactor(redactor)
	input := "前文 " + token + " 中间 " + mcpURL + " 结尾🚀"
	var out strings.Builder
	for i := 0; i < len(input); i += 3 {
		end := min(i+3, len(input))
		out.WriteString(sr.Delta("msg", input[i:end]))
	}
	out.WriteString(sr.Flush("msg"))

	got := out.String()
	if strings.Contains(got, token) || strings.Contains(got, mcpURL) {
		t.Fatalf("streamRedactor leaked secret across chunks: %q", got)
	}
	if got != "前文 [REDACTED] 中间 [REDACTED] 结尾🚀" {
		t.Fatalf("streamRedactor output = %q, want %q", got, "前文 [REDACTED] 中间 [REDACTED] 结尾🚀")
	}

	// FlushPrefix returns deterministic key-sorted entries.
	sr.Delta("reasoning|b", "beta")
	sr.Delta("reasoning|a", "alpha")
	entries := sr.FlushPrefix("reasoning|")
	if len(entries) != 2 || entries[0].Key != "reasoning|a" || entries[1].Key != "reasoning|b" {
		t.Fatalf("unexpected FlushPrefix order: %+v", entries)
	}
}

func TestBuildChildEnvAllowlist(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/dev",
		"LANG=en_US.UTF-8",
		"LC_ALL=en_US.UTF-8",
		"XDG_CONFIG_HOME=/Users/dev/.config",
		"HTTPS_PROXY=http://proxy.local:8080",
		"OPENAI_API_KEY=sk-openai-ok",
		"ANTHROPIC_API_KEY=sk-ant-ok",
		"GEMINI_API_KEY=gem-ok",
		"OPENCODE_CONFIG=/tmp/opencode.json",
		// Forbidden secrets that must never leak to child processes:
		"CONTROLHUB_PERSONAL_TOKEN=chmp_secret_123",
		"CONTROLHUB_MCP_URL=https://controlhub.internal",
		"DATABASE_DSN=mysql://root:pw@localhost/ch",
		"DB_PASSWORD=secret",
		"PGPASSWORD=pgsecret",
		"MYSQL_PWD=mysecret",
		"REDIS_URL=redis://:pw@localhost",
		"MONGODB_URI=mongodb://secret",
		"CLICKHOUSE_PASSWORD=chpw",
		"JWT_SECRET=jwt123",
		"SESSION_SECRET=sess123",
		"AWS_SECRET_ACCESS_KEY=aws123",
		"SSH_AUTH_SOCK=/tmp/ssh.sock",
		"GITHUB_TOKEN=ghp_123",
		"GH_TOKEN=ghp_456",
		"UNRELATED_HOST_SECRET=nope",
	}

	got := buildChildEnv(base, []string{
		"CONTROLHUB_PERSONAL_TOKEN=should_be_stripped",
		"CUSTOM_TEST_FLAG=1",
	})
	envMap := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			envMap[k] = v
		}
	}

	for _, want := range []string{"PATH", "HOME", "LANG", "LC_ALL", "XDG_CONFIG_HOME", "HTTPS_PROXY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENCODE_CONFIG", "CUSTOM_TEST_FLAG"} {
		if _, ok := envMap[want]; !ok {
			t.Errorf("expected allowed env %q to be preserved", want)
		}
	}
	for _, denied := range []string{
		"CONTROLHUB_PERSONAL_TOKEN", "CONTROLHUB_MCP_URL", "DATABASE_DSN", "DB_PASSWORD",
		"PGPASSWORD", "MYSQL_PWD", "REDIS_URL", "MONGODB_URI", "CLICKHOUSE_PASSWORD",
		"JWT_SECRET", "SESSION_SECRET", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK",
		"GITHUB_TOKEN", "GH_TOKEN", "UNRELATED_HOST_SECRET",
	} {
		if _, leaked := envMap[denied]; leaked {
			t.Errorf("forbidden env %q leaked into child env", denied)
		}
	}
}

func TestSanitizeLogValueStripsControlsAndUnicodeLineBreaks(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		maxLen int
		want   string
	}{
		{name: "embedded_cr", input: "alpha\rbeta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_lf", input: "alpha\nbeta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_crlf", input: "alpha\r\nbeta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_esc", input: "alpha\x1b[31mbeta", maxLen: 64, want: "alpha [31mbeta"},
		{name: "embedded_del", input: "alpha\x7fbeta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_nel_u0085", input: "alpha\u0085beta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_ls_u2028", input: "alpha\u2028beta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_ps_u2029", input: "alpha\u2029beta", maxLen: 64, want: "alpha beta"},
		{name: "embedded_c1_csi", input: "alpha\u009b31mbeta", maxLen: 64, want: "alpha 31mbeta"},
		{name: "mixed_run_collapsed", input: "alpha\r\n\x1b\x7f\u0085\u2028\u2029beta", maxLen: 64, want: "alpha beta"},
		{name: "leading_and_trailing_unicode_separators", input: "\u2028hello world\u2029", maxLen: 64, want: "hello world"},
		{name: "truncated_after_stripping", input: "abc\u2028defghij", maxLen: 8, want: "abc d..."},
		{name: "only_controls_and_separators", input: "\r\n\x1b\x7f\u0085\u2028\u2029", maxLen: 64, want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeLogValue(tc.input, tc.maxLen)
			if got != tc.want {
				t.Fatalf("sanitizeLogValue(%q, %d) = %q, want %q", tc.input, tc.maxLen, got, tc.want)
			}
			for _, r := range got {
				if unicode.IsControl(r) || r == '\u0085' || r == '\u2028' || r == '\u2029' {
					t.Fatalf("sanitizeLogValue(%q, %d) retained forbidden rune %U in %q", tc.input, tc.maxLen, r, got)
				}
			}
		})
	}
}
