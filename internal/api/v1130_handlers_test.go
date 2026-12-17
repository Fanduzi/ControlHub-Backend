package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestOwnProfileHandlersValidationAndRoles(t *testing.T) {
	now := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	svc := &fakeUserAdminHandlerSvc{
		profileResp: model.UserProfileResponse{
			UserID:      43,
			Email:       "viewer@example.com",
			DisplayName: "Viewer One",
			AvatarKey:   "",
			Role:        "viewer",
			MFAEnabled:  false,
		},
	}
	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.UserAdminService = svc
	router := NewRouter(server.deps)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	// Viewer GET /me/profile -> 200.
	req := httptest.NewRequest(http.MethodGet, "/me/profile", nil)
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /me/profile = %d cache=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}

	// Viewer PATCH /me/profile -> 200.
	req = httptest.NewRequest(http.MethodPatch, "/me/profile", strings.NewReader(`{"displayName":"Viewer Updated","avatarKey":"corgi"}`))
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /me/profile = %d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.UserProfileResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	if updated.DisplayName != "Viewer Updated" || updated.AvatarKey != "corgi" {
		t.Fatalf("unexpected updated profile: %+v", updated)
	}

	// Strict decoding checks: unknown field, null scalar, >4 KiB body.
	for name, body := range map[string]string{
		"unknown field": `{"avatarKey":"corgi","role":"admin"}`,
		"null avatar":   `{"avatarKey":null}`,
		"oversize 4KiB": `{"displayName":"` + strings.Repeat("a", 4100) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPatch, "/me/profile", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+viewerToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
		})
	}
}

func TestPresenceHandlersStrictValidation(t *testing.T) {
	now := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.PresenceService = &stubPresenceBoundaryAPI{}
	router := NewRouter(server.deps)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	// Valid heartbeat.
	req := httptest.NewRequest(http.MethodPost, "/presence/heartbeat", strings.NewReader(`{"clientId":"tab-viewer-0001","osLabel":"macOS"}`))
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /presence/heartbeat = %d body=%s", rec.Code, rec.Body.String())
	}

	// Unknown field and >2 KiB body rejected.
	for name, body := range map[string]string{
		"unknown field": `{"clientId":"tab-viewer-0001","extra":1}`,
		"oversize 2KiB": `{"clientId":"` + strings.Repeat("a", 2100) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/presence/heartbeat", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+viewerToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
		})
	}

	// Duplicate range parameter rejected.
	req = httptest.NewRequest(http.MethodGet, "/presence?range=today&range=7d", nil)
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
}

func TestAgentBridgeInstallerEndpointsAndOriginInjectionDefense(t *testing.T) {
	now := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	binDir := t.TempDir()
	outsideDir := t.TempDir()

	// Seed valid hosted bridge + MCP binaries and escaping symlinks for both components.
	hostedPayload := []byte("#!/bin/sh\necho fake-bridge-darwin-arm64\n")
	if err := os.WriteFile(filepath.Join(binDir, "controlhub-agent-bridge-darwin-arm64"), hostedPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	hostedMCPPayload := []byte("#!/bin/sh\necho fake-mcp-darwin-arm64\n")
	if err := os.WriteFile(filepath.Join(binDir, "controlhub-mcp-darwin-arm64"), hostedMCPPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret")
	if err := os.WriteFile(outsideFile, []byte("secret-outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(binDir, "controlhub-agent-bridge-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(binDir, "controlhub-mcp-linux-amd64")); err != nil {
		t.Fatal(err)
	}

	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.AgentBridgeInstall = AgentBridgeInstallConfig{
		Version: "v1.13.1",
		BinDir:  binDir,
	}
	router := NewRouter(server.deps)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	// 1. GET /agent-bridge/install-info returns metadata + only safe hosted platforms (not escaping symlink).
	infoReq := httptest.NewRequest(http.MethodGet, "/agent-bridge/install-info", nil)
	infoReq.Header.Set("Authorization", "Bearer "+viewerToken)
	infoRec := httptest.NewRecorder()
	router.ServeHTTP(infoRec, infoReq)
	if infoRec.Code != http.StatusOK {
		t.Fatalf("GET /agent-bridge/install-info = %d %s", infoRec.Code, infoRec.Body.String())
	}
	var info model.AgentBridgeInstallInfoResponse
	if err := json.Unmarshal(infoRec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode install-info: %v", err)
	}
	if info.Version != "v1.13.1" || info.DefaultListenAddr != "127.0.0.1:4318" || info.GitHubReleaseBaseURL != "https://github.com/Fanduzi/ControlHub-Backend/releases/download" || info.InstallScriptPath != "/agent-bridge/install.sh" || info.InstallPs1Path != "/agent-bridge/install.ps1" {
		t.Fatalf("unexpected install-info: %+v", info)
	}
	if len(info.HostedPlatforms) != 1 || info.HostedPlatforms[0] != "darwin/arm64" {
		t.Fatalf("hostedPlatforms = %v, want [darwin/arm64] (escaping symlink must be excluded)", info.HostedPlatforms)
	}

	// 2. Public GET /agent-bridge/install.sh with valid origin generates valid POSIX sh syntax.
	shReq := httptest.NewRequest(http.MethodGet, "/agent-bridge/install.sh?origin=https://console.example.com:8443", nil)
	shRec := httptest.NewRecorder()
	router.ServeHTTP(shRec, shReq)
	if shRec.Code != http.StatusOK {
		t.Fatalf("GET /agent-bridge/install.sh = %d %s", shRec.Code, shRec.Body.String())
	}
	if ct := shRec.Header().Get("Content-Type"); ct != "text/x-shellscript; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	script := shRec.Body.String()
	for _, needle := range []string{
		"ORIGIN='https://console.example.com:8443'",
		"VERSION='v1.13.1'",
		"GITHUB_RELEASE_BASE_URL='https://github.com/Fanduzi/ControlHub-Backend/releases/download'",
		"MCP_DIRECT_URL=\"${ORIGIN}/agent-bridge/binary/${OS}/${ARCH}?component=mcp\"",
		"ARCHIVE_URL=\"${GITHUB_RELEASE_BASE_URL}/${VERSION}/controlhub_${VERSION}_${OS}_${ARCH}.tar.gz\"",
		"controlhub-mcp",
		"--mcp-bin",
		"--persistent-pairing",
		"--bootstrap-pairing-code-file",
		"dev.controlhub.agent-bridge.plist",
		"<key>EnvironmentVariables</key>",
		"<string>${ESCAPED_SERVICE_PATH}</string>",
		"controlhub-agent-bridge.service",
		`Environment="PATH=${SYSTEMD_SERVICE_PATH}"`,
		"systemctl --user enable controlhub-agent-bridge.service",
		"systemctl --user restart controlhub-agent-bridge.service",
		"print_adapter_status",
		"127.0.0.1:4318",
	} {
		if !strings.Contains(script, needle) {
			t.Fatalf("install.sh missing %q", needle)
		}
	}
	if strings.Contains(script, "enable --now") {
		t.Fatalf("install.sh must NOT use `systemctl --user enable --now` before restart (races bootstrap pairing code unlink)")
	}
	if strings.Contains(script, "https://github.com/Fanduzi/ControlHub/releases/download") {
		t.Fatalf("install.sh still references wrong repository URL")
	}
	if strings.Contains(script, "%!(") {
		t.Fatalf("install.sh contains Go fmt.Sprintf formatting error")
	}
	if shBin, err := exec.LookPath("sh"); err == nil {
		cmd := exec.Command(shBin, "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install.sh failed POSIX sh -n syntax check: %v\n%s", err, string(out))
		}
		// Exercise POSIX helper functions directly to verify PATH deduplication and launchd/systemd escaping.
		startIdx := strings.Index(script, "build_service_path() {")
		endIdx := strings.Index(script, "SERVICE_PATH=\"$(build_service_path)\"")
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatalf("could not locate helper functions in install.sh")
		}
		harness := "#!/bin/sh\nset -eu\n" + script[startIdx:endIdx] + `
HOME=/Users/tester
PATH='/opt/custom/bin:relative/skip:/opt/custom/bin:/Users/tester/a&b<c>"d%e\f:/usr/bin'
SP="$(build_service_path)"
printf 'SP=%s\n' "${SP}"
printf 'XML=%s\n' "$(xml_escape "${SP}")"
printf 'SYS=%s\n' "$(systemd_escape "${SP}")"
`
		testCmd := exec.Command(shBin, "-c", harness)
		out, err := testCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh helper harness failed: %v\n%s", err, string(out))
		}
		outStr := string(out)
		if strings.Contains(outStr, "relative/skip") {
			t.Fatalf("build_service_path did not filter relative entry: %s", outStr)
		}
		if strings.Count(strings.Split(outStr, "\n")[0], "/opt/custom/bin") != 1 {
			t.Fatalf("build_service_path did not deduplicate PATH: %s", outStr)
		}
		if !strings.Contains(outStr, `/Users/tester/a&amp;b&lt;c&gt;&quot;d%e\f`) {
			t.Fatalf("xml_escape failed: %s", outStr)
		}
		if !strings.Contains(outStr, `/Users/tester/a&b<c>\"d%%e\\f`) {
			t.Fatalf("systemd_escape failed: %s", outStr)
		}
	}

	// 3. Public GET /agent-bridge/install.sh falls back to Host header when origin omitted.
	fallbackReq := httptest.NewRequest(http.MethodGet, "/agent-bridge/install.sh", nil)
	fallbackReq.Host = "ops.internal:8080"
	fallbackReq.Header.Set("X-Forwarded-Proto", "https")
	fallbackRec := httptest.NewRecorder()
	router.ServeHTTP(fallbackRec, fallbackReq)
	if fallbackRec.Code != http.StatusOK || !strings.Contains(fallbackRec.Body.String(), "ORIGIN='https://ops.internal:8080'") {
		t.Fatalf("fallback origin failed: code=%d", fallbackRec.Code)
	}

	// 4. Strict injection rejection on both install.sh and install.ps1 (raw and percent-encoded).
	maliciousOrigins := []string{
		"https://evil.com;id",
		"https://evil.com'$(whoami)'",
		"https://evil.com`id`",
		"https://evil.com/path",
		"https://evil.com?x=1",
		"https://user:pass@evil.com",
		"javascript:alert(1)",
		"http://evil.com:99999",
		"http://evil.com\nid",
	}
	for _, ep := range []string{"/agent-bridge/install.sh", "/agent-bridge/install.ps1"} {
		for _, bad := range maliciousOrigins {
			req := httptest.NewRequest(http.MethodGet, ep+"?origin="+url.QueryEscape(bad), nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s?origin=%q (escaped) = %d, want 400 validation_failed; body=%s", ep, bad, rec.Code, rec.Body.String())
			}
		}
		// Unescaped semicolon in raw query must also fail closed rather than falling back to Host.
		rawReq := httptest.NewRequest(http.MethodGet, ep+"?origin=https://evil.com;id", nil)
		rawRec := httptest.NewRecorder()
		router.ServeHTTP(rawRec, rawReq)
		if rawRec.Code != http.StatusBadRequest {
			t.Fatalf("%s raw semicolon query = %d, want 400 validation_failed; body=%s", ep, rawRec.Code, rawRec.Body.String())
		}
	}

	// 5. Public GET /agent-bridge/install.ps1 succeeds with valid origin and matches release archive layout.
	psReq := httptest.NewRequest(http.MethodGet, "/agent-bridge/install.ps1?origin=https://console.example.com", nil)
	psRec := httptest.NewRecorder()
	router.ServeHTTP(psRec, psReq)
	psScript := psRec.Body.String()
	if psRec.Code != http.StatusOK || psRec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("install.ps1 failed: code=%d ct=%q", psRec.Code, psRec.Header().Get("Content-Type"))
	}
	for _, needle := range []string{
		"$Origin = 'https://console.example.com'",
		"$GitHubReleaseBaseUrl = 'https://github.com/Fanduzi/ControlHub-Backend/releases/download'",
		`$DirectUrl = "$Origin/agent-bridge/binary/windows/$Arch"`,
		`$McpDirectUrl = "$Origin/agent-bridge/binary/windows/$Arch?component=mcp"`,
		`$ArchiveUrl = "$GitHubReleaseBaseUrl/$Version/controlhub-agent-bridge_${Version}_windows_${Arch}.zip"`,
		"controlhub-mcp.exe",
		"--mcp-bin",
		"Expand-Archive -Path $ArchivePath -DestinationPath $TmpDir -Force",
	} {
		if !strings.Contains(psScript, needle) {
			t.Fatalf("install.ps1 missing %q", needle)
		}
	}
	if strings.Contains(psScript, "https://github.com/Fanduzi/ControlHub/releases/download") {
		t.Fatalf("install.ps1 still references wrong repository URL")
	}

	// 6. Binary download: bridge (default & explicit) and mcp components, symlink escape -> 404, missing -> 404, invalid os/arch/component -> 400.
	dlRec := httptest.NewRecorder()
	router.ServeHTTP(dlRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/darwin/arm64", nil))
	if dlRec.Code != http.StatusOK || !bytes.Equal(dlRec.Body.Bytes(), hostedPayload) || dlRec.Header().Get("Content-Type") != "application/octet-stream" || !strings.Contains(dlRec.Header().Get("Content-Disposition"), `filename="controlhub-agent-bridge"`) {
		t.Fatalf("binary download failed: code=%d ct=%q cd=%q len=%d", dlRec.Code, dlRec.Header().Get("Content-Type"), dlRec.Header().Get("Content-Disposition"), dlRec.Body.Len())
	}

	dlBridgeExplicitRec := httptest.NewRecorder()
	router.ServeHTTP(dlBridgeExplicitRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/darwin/arm64?component=bridge", nil))
	if dlBridgeExplicitRec.Code != http.StatusOK || !bytes.Equal(dlBridgeExplicitRec.Body.Bytes(), hostedPayload) {
		t.Fatalf("explicit bridge component download failed: code=%d len=%d", dlBridgeExplicitRec.Code, dlBridgeExplicitRec.Body.Len())
	}

	dlMCPRec := httptest.NewRecorder()
	router.ServeHTTP(dlMCPRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/darwin/arm64?component=mcp", nil))
	if dlMCPRec.Code != http.StatusOK || !bytes.Equal(dlMCPRec.Body.Bytes(), hostedMCPPayload) || dlMCPRec.Header().Get("Content-Type") != "application/octet-stream" || !strings.Contains(dlMCPRec.Header().Get("Content-Disposition"), `filename="controlhub-mcp"`) {
		t.Fatalf("mcp binary download failed: code=%d ct=%q cd=%q len=%d", dlMCPRec.Code, dlMCPRec.Header().Get("Content-Type"), dlMCPRec.Header().Get("Content-Disposition"), dlMCPRec.Body.Len())
	}

	escapeRec := httptest.NewRecorder()
	router.ServeHTTP(escapeRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/linux/amd64", nil))
	assertAPIError(t, escapeRec, http.StatusNotFound, "not_found")

	escapeMCPRec := httptest.NewRecorder()
	router.ServeHTTP(escapeMCPRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/linux/amd64?component=mcp", nil))
	assertAPIError(t, escapeMCPRec, http.StatusNotFound, "not_found")

	missingRec := httptest.NewRecorder()
	router.ServeHTTP(missingRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/windows/amd64", nil))
	assertAPIError(t, missingRec, http.StatusNotFound, "not_found")

	badOSRec := httptest.NewRecorder()
	router.ServeHTTP(badOSRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/freebsd/amd64", nil))
	assertAPIError(t, badOSRec, http.StatusBadRequest, "validation_failed")

	for _, badQuery := range []string{
		"?component=invalid",
		"?component=",
		"?component=bridge&component=mcp",
		"?component=mcp;id",
	} {
		badCompRec := httptest.NewRecorder()
		router.ServeHTTP(badCompRec, httptest.NewRequest(http.MethodGet, "/agent-bridge/binary/darwin/arm64"+badQuery, nil))
		assertAPIError(t, badCompRec, http.StatusBadRequest, "validation_failed")
	}
}

func TestAIProxyHandlerErrorMappingAndPayloadLimits(t *testing.T) {
	now := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer bad-key":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "Bearer forbidden-key":
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "gpt-4o-mini",
			"choices": []map[string]any{{"message": map[string]any{"content": "ok"}}},
		})
	}))
	defer upstream.Close()

	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.AIProxyService = service.NewAIProxyService([]string{upstream.URL})
	router := NewRouter(server.deps)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	postProxy := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/ai-assistant/proxy/chat", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+viewerToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// SSRF blocked -> 403 ai_proxy_ssrf_blocked.
	rec := postProxy(`{"provider":"openai","baseUrl":"http://169.254.169.254/latest","apiKey":"sk-1","model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	assertAPIError(t, rec, http.StatusForbidden, "ai_proxy_ssrf_blocked")

	// Upstream 401 -> 502 ai_proxy_auth_failed (NOT 401 so Console BFF keeps session cookie!).
	rec = postProxy(`{"provider":"openai","baseUrl":"` + upstream.URL + `/v1","apiKey":"bad-key","model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	assertAPIError(t, rec, http.StatusBadGateway, "ai_proxy_auth_failed")

	// Upstream 403 -> 502 ai_proxy_auth_failed as well.
	rec = postProxy(`{"provider":"openai","baseUrl":"` + upstream.URL + `/v1","apiKey":"forbidden-key","model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	assertAPIError(t, rec, http.StatusBadGateway, "ai_proxy_auth_failed")

	// Oversized (>256 KiB) -> 413 payload_too_large.
	rec = postProxy(`{"provider":"openai","baseUrl":"` + upstream.URL + `/v1","apiKey":"sk-ok","model":"gpt-4o-mini","messages":[{"role":"user","content":"` + strings.Repeat("a", 270*1024) + `"}]}`)
	assertAPIError(t, rec, http.StatusRequestEntityTooLarge, "payload_too_large")

	// Allowlisted OpenAI success -> 200 OK.
	rec = postProxy(`{"provider":"openai","baseUrl":"` + upstream.URL + `/v1","apiKey":"sk-ok","model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"ok"`) {
		t.Fatalf("proxy chat = %d %s", rec.Code, rec.Body.String())
	}
}
