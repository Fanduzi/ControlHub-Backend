package consolebff

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func writeMaybeGzipped(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	h := w.Header()
	if r.Method == http.MethodHead ||
		!statusAllowsBody(status) ||
		len(body) < gzipMinBytes ||
		r.Header.Get("Range") != "" ||
		r.Header.Get("Upgrade") != "" ||
		h.Get("Content-Encoding") != "" ||
		!acceptsGzip(r.Header.Get("Accept-Encoding")) {
		w.WriteHeader(status)
		if r.Method != http.MethodHead && statusAllowsBody(status) && len(body) > 0 {
			_, _ = w.Write(body)
		}
		return
	}

	ct := h.Get("Content-Type")
	if ct == "" {
		ct = http.DetectContentType(body)
		h.Set("Content-Type", ct)
	}
	if !isCompressibleContentType(ct) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}

	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	addVaryHeader(h, "Accept-Encoding")
	w.WriteHeader(status)

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w)
	_, _ = gz.Write(body)
	_ = gz.Close()
	gz.Reset(io.Discard)
	gzipWriterPool.Put(gz)
}

func statusAllowsBody(code int) bool {
	return code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified
}

func isCompressibleContentType(raw string) bool {
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(raw, ";")[0])
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json",
		"application/problem+json",
		"application/yaml",
		"application/x-yaml",
		"application/javascript",
		"application/xml",
		"image/svg+xml":
		return true
	default:
		return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
	}
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		segments := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(segments[0]))
		if coding != "gzip" {
			continue
		}
		q := 1.0
		validQ := true
		for _, param := range segments[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || strings.ToLower(strings.TrimSpace(k)) != "q" {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				validQ = false
				break
			}
			q = parsed
		}
		if validQ && q > 0 {
			return true
		}
	}
	return false
}

func addVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}
