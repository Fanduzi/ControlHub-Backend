package openapi

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/model"
)

func TestV1130OpenAPIContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.13.1" {
		t.Fatalf("info.version = %v, want 1.13.1", doc.Info)
	}

	// Protected human-operator-session-only endpoints (no machineCredential).
	protectedPaths := map[string][]string{
		"/me/profile":                {"GET", "PATCH"},
		"/presence/heartbeat":        {"POST"},
		"/presence":                  {"GET"},
		"/agent-bridge/install-info": {"GET"},
		"/ai-assistant/proxy/chat":   {"POST"},
	}
	for path, methods := range protectedPaths {
		item := doc.Paths.Find(path)
		if item == nil {
			t.Fatalf("missing path %s", path)
		}
		for _, m := range methods {
			op := item.GetOperation(m)
			if op == nil {
				t.Fatalf("missing %s %s", m, path)
			}
			if op.Security == nil || len(*op.Security) != 1 {
				t.Fatalf("%s %s must require bearerAuth only", m, path)
			}
			if _, ok := (*op.Security)[0]["bearerAuth"]; !ok {
				t.Fatalf("%s %s must require bearerAuth", m, path)
			}
			if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
				t.Fatalf("%s %s must not declare x-machine-scope", m, path)
			}
		}
	}

	// Public GET installer & binary distribution routes.
	for _, pubPath := range []string{
		"/agent-bridge/install.sh",
		"/agent-bridge/install.ps1",
		"/agent-bridge/binary/{os}/{arch}",
	} {
		item := doc.Paths.Find(pubPath)
		if item == nil || item.Get == nil {
			t.Fatalf("missing public GET %s", pubPath)
		}
		if item.Get.Security == nil || len(*item.Get.Security) != 0 {
			t.Fatalf("GET %s must declare public security: []", pubPath)
		}
	}

	// v1.13.1: GET /agent-bridge/binary/{os}/{arch} declares optional ?component=bridge|mcp.
	binOp := doc.Paths.Find("/agent-bridge/binary/{os}/{arch}").Get
	var compParam *openapi3.Parameter
	for _, p := range binOp.Parameters {
		if p != nil && p.Value != nil && p.Value.In == "query" && p.Value.Name == "component" {
			compParam = p.Value
			break
		}
	}
	if compParam == nil || compParam.Required || compParam.Schema == nil || compParam.Schema.Value == nil {
		t.Fatal("GET /agent-bridge/binary/{os}/{arch} missing optional query parameter component")
	}
	gotCompEnum := make([]string, 0, len(compParam.Schema.Value.Enum))
	for _, raw := range compParam.Schema.Value.Enum {
		if s, ok := raw.(string); ok {
			gotCompEnum = append(gotCompEnum, s)
		}
	}
	if !slices.Equal(gotCompEnum, []string{"bridge", "mcp"}) {
		t.Fatalf("component enum = %v, want [bridge mcp]", gotCompEnum)
	}

	// AvatarKey enum must match "" + all 40 curated keys in model.AllowedAvatarKeys().
	avatarSchema := doc.Components.Schemas["AvatarKey"]
	if avatarSchema == nil || avatarSchema.Value == nil {
		t.Fatal("missing AvatarKey schema")
	}
	wantAvatars := append([]string{""}, model.AllowedAvatarKeys()...)
	gotAvatars := make([]string, 0, len(avatarSchema.Value.Enum))
	for _, raw := range avatarSchema.Value.Enum {
		if s, ok := raw.(string); ok {
			gotAvatars = append(gotAvatars, s)
		}
	}
	if !slices.Equal(gotAvatars, wantAvatars) {
		t.Fatalf("AvatarKey enum len=%d mismatch with model.AllowedAvatarKeys() len=%d", len(gotAvatars), len(wantAvatars))
	}

	// AIProxyChatRequest.apiKey must be writeOnly so credentials stay write-only in docs.
	aiReq := doc.Components.Schemas["AIProxyChatRequest"]
	if aiReq == nil || aiReq.Value == nil || aiReq.Value.Properties["apiKey"] == nil || !aiReq.Value.Properties["apiKey"].Value.WriteOnly {
		t.Fatal("AIProxyChatRequest.apiKey must be writeOnly")
	}

	// ErrorResponse.error enum count = 214 including the 3 new AI proxy codes.
	errSchema := doc.Components.Schemas["ErrorResponse"]
	codeProp := errSchema.Value.Properties["error"].Value
	codes := make([]string, 0, len(codeProp.Enum))
	for _, v := range codeProp.Enum {
		if s, ok := v.(string); ok {
			codes = append(codes, s)
		}
	}
	if len(codes) != 214 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 214", len(codes))
	}
	for _, want := range []string{"ai_proxy_auth_failed", "ai_proxy_ssrf_blocked", "ai_proxy_upstream_error"} {
		if !slices.Contains(codes, want) {
			t.Fatalf("ErrorResponse.error missing %q", want)
		}
	}
}
