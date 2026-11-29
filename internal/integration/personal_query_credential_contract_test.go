//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/openapi"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/oasdiff/yaml"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

func TestPersonalCredentialResponseContract(t *testing.T) {
	db := setupTestDB(t)
	const email = "personal-contract@example.invalid"
	owner := insertAuthzTestUser(t, db, email, "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, owner) })
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true})
	router := api.NewRouter(deps)
	session := mustLogin(t, router, email, "secret123")
	const path = "/me/machine-principals"
	issued := doBearerWithBody(t, router, http.MethodPost, path, session, `{"name":"contract fixture"}`)
	listed := doBearer(t, router, http.MethodGet, path, session)
	if issued.Code != http.StatusCreated || listed.Code != http.StatusOK {
		t.Fatalf("issue/list returned HTTP %d/%d", issued.Code, listed.Code)
	}

	// Resolve each operation's response schema in the published document, so
	// local references and the 3.1 null semantics are exercised together.
	doc, err := yaml.YAMLToJSON(openapi.YAML)
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	compiler.AssertFormat = true
	const spec = "https://controlhub.test/openapi.json"
	if err := compiler.AddResource(spec, bytes.NewReader(doc)); err != nil {
		t.Fatal(err)
	}
	const operation = spec + "#/paths/~1me~1machine-principals/"
	const media = "/content/application~1json/schema"
	// Read the ID outside the subtests so either operation can run independently.
	var receipt struct {
		Credential struct{ ID json.Number } `json:"credential"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &receipt); err != nil || receipt.Credential.ID == "" {
		t.Fatal("missing issued credential ID")
	}
	legacyRouter := responseContractRouter(t)
	for _, tc := range []struct {
		method    string
		operation string
		response  *httptest.ResponseRecorder
		fields    []string
	}{
		{http.MethodPost, "post/responses/201", issued, []string{"lastUsedAt", "revokedAt", "rotatedFromCredentialId"}},
		{http.MethodGet, "get/responses/200", listed, []string{"lastUsedAt", "revokedAt"}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			schema, err := compiler.Compile(operation + tc.operation + media)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			decoder := json.NewDecoder(bytes.NewReader(tc.response.Body.Bytes()))
			decoder.UseNumber()
			if err := decoder.Decode(&body); err != nil {
				t.Fatal("invalid response JSON")
			}
			var credential map[string]any
			if tc.response == issued {
				credential = body["credential"].(map[string]any)
			} else {
				items := body["items"].([]any)
				if len(items) != 1 {
					t.Fatal("expected only the freshly issued principal")
				}
				credentials := items[0].(map[string]any)["credentials"].([]any)
				if len(credentials) != 1 {
					t.Fatal("expected one listed credential")
				}
				credential = credentials[0].(map[string]any)
				if credential["id"] != receipt.Credential.ID {
					t.Fatal("list returned a different credential")
				}
			}
			if err := schema.Validate(body); err != nil {
				// A validator's error message can include the one-time secret.
				var invalid *jsonschema.ValidationError
				if errors.As(err, &invalid) {
					for _, cause := range invalid.BasicOutput().Errors {
						if cause.InstanceLocation != "" {
							t.Logf("invalid response at %s", cause.InstanceLocation)
						}
					}
				}
				t.Fatal("fresh response violates its JSON Schema 2020-12 contract")
			}
			if err := validateResp(legacyRouter, tc.method, path, tc.response); err != nil {
				t.Fatal("existing OpenAPI reader rejected the fresh response")
			}
			for _, key := range tc.fields {
				if value, present := credential[key]; !present || value != nil {
					t.Fatalf("expected explicit null for %s", key)
				}
				delete(credential, key)
				if schema.Validate(body) == nil {
					t.Errorf("missing %s accepted", key)
				}
				credential[key] = false
				if schema.Validate(body) == nil {
					t.Errorf("boolean %s accepted", key)
				}
				var valid, malformed any = credential["createdAt"], "invalid date"
				if key == "rotatedFromCredentialId" {
					valid, malformed = receipt.Credential.ID, json.Number("1.5")
				}
				credential[key] = valid
				if schema.Validate(body) != nil {
					t.Errorf("valid non-null %s rejected", key)
				}
				credential[key] = malformed
				if schema.Validate(body) == nil {
					t.Errorf("malformed %s accepted", key)
				}
				credential[key] = nil
			}
		})
	}
}
