package consolebff

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func readProxyRequestBody(r *http.Request, maxBytes int64) ([]byte, int) {
	if r.ContentLength > maxBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, 0
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		if r.Context().Err() != nil {
			return nil, 499
		}
		return nil, http.StatusServiceUnavailable
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	return data, 0
}

func isBlockedUpstreamContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	_, blocked := blockedUpstreamContentTypes[mediaType]
	return blocked
}

func connectionHeaderTokens(h http.Header) map[string]struct{} {
	tokens := make(map[string]struct{})
	for _, value := range h.Values("Connection") {
		for _, part := range strings.Split(value, ",") {
			token := strings.ToLower(strings.TrimSpace(part))
			if token != "" {
				tokens[token] = struct{}{}
			}
		}
	}
	return tokens
}

func copyUpstreamResponseHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for name, values := range src {
		lower := strings.ToLower(name)
		if lower == "set-cookie" ||
			lower == "content-encoding" ||
			lower == "content-length" ||
			strings.HasPrefix(lower, "access-control-") {
			continue
		}
		if _, hop := hopByHopResponseHeaders[lower]; hop {
			continue
		}
		if _, conn := connTokens[lower]; conn {
			continue
		}
		for _, v := range values {
			dst.Add(name, v)
		}
	}
	dst.Set("Cache-Control", "no-store")
	dst.Set("X-Content-Type-Options", "nosniff")
	if dst.Get("Content-Type") == "" {
		dst.Set("Content-Type", "application/json")
	}
}

func setSessionCookie(w http.ResponseWriter, value string, secure bool, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, secure bool) {
	// In Go net/http, MaxAge < 0 emits Max-Age=0 in Set-Cookie.
	setSessionCookie(w, "", secure, -1)
}

type consoleFeatures struct {
	DeploymentInvestigation bool `json:"deploymentInvestigation"`
}

type identityResponse struct {
	UserID      uint64          `json:"userId,omitempty"`
	Email       string          `json:"email,omitempty"`
	DisplayName string          `json:"displayName,omitempty"`
	AvatarKey   string          `json:"avatarKey"`
	Role        string          `json:"role"`
	Features    consoleFeatures `json:"features"`
}

func writeBFFJSON(w http.ResponseWriter, status int, message string) {
	writeJSONNoStore(w, status, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{
		Error:   strings.ReplaceAll(message, "-", "_"),
		Message: message,
	})
}

func writeJSONNoStore(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeClientGone(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(499)
}

// boundedResponseRecorder captures an in-process HTTP response up to maxBytes
// without allowing unbounded memory allocation.
type boundedResponseRecorder struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
	maxBytes    int64
	overflow    bool
}

func newBoundedResponseRecorder(maxBytes int64) *boundedResponseRecorder {
	return &boundedResponseRecorder{
		header:   make(http.Header),
		maxBytes: maxBytes,
	}
}

func (r *boundedResponseRecorder) Header() http.Header {
	return r.header
}

func (r *boundedResponseRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.status = code
	r.wroteHeader = true
	if rawLen := strings.TrimSpace(r.header.Get("Content-Length")); rawLen != "" {
		if n, err := strconv.ParseInt(rawLen, 10, 64); err == nil && n > r.maxBytes {
			r.overflow = true
		}
	}
}

func (r *boundedResponseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.overflow {
		return len(p), nil
	}
	if int64(r.body.Len())+int64(len(p)) > r.maxBytes {
		r.overflow = true
		r.body.Reset()
		return len(p), nil
	}
	return r.body.Write(p)
}
