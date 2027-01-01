package openapi_test

import (
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

var (
	cachedOpenAPIOnce sync.Once
	cachedOpenAPIDoc  *openapi3.T
	cachedOpenAPIErr  error
)

func loadSharedOpenAPIDoc(t *testing.T) *openapi3.T {
	t.Helper()
	cachedOpenAPIOnce.Do(func() {
		cachedOpenAPIDoc, cachedOpenAPIErr = openapi3.NewLoader().LoadFromData(openapi.YAML)
	})
	if cachedOpenAPIErr != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", cachedOpenAPIErr)
	}
	return cachedOpenAPIDoc
}
