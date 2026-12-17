// Package api provides the HTTP handler for the optional stateless SSRF-guarded AI chat proxy.
package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const aiProxyMaxBodyBytes = 256 * 1024

type aiProxyAPI interface {
	Chat(ctx context.Context, req model.AIProxyChatRequest) (model.AIProxyChatResponse, error)
}

func handleAIProxyChat(svc aiProxyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Body == nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "request body is required")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, aiProxyMaxBodyBytes+1))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "failed to read request body")
			return
		}
		if int64(len(body)) > aiProxyMaxBodyBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds 256 KiB limit")
			return
		}
		if !utf8.Valid(body) {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "request body must be valid UTF-8")
			return
		}
		if len(bytes.TrimSpace(body)) == 0 {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "request body is required")
			return
		}
		var req model.AIProxyChatRequest
		if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}

		resp, err := svc.Chat(r.Context(), req)
		if err != nil {
			writeAIProxyError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func writeAIProxyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrAIProxySSRFBlocked):
		writeJSONError(w, http.StatusForbidden, "ai_proxy_ssrf_blocked", err.Error())
	case errors.Is(err, service.ErrAIProxyAuthFailed):
		// Never return 401 here so consolebff preserves the operator's ControlHub session cookie.
		writeJSONError(w, http.StatusBadGateway, "ai_proxy_auth_failed", err.Error())
	case errors.Is(err, service.ErrAIProxyUpstreamError):
		writeJSONError(w, http.StatusBadGateway, "ai_proxy_upstream_error", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
