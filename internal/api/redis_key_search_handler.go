package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

func handleSearchRedisKeys(svc *service.RedisWorksheet) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok || svc == nil {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		query := r.URL.Query()
		modes, hasMode := query["mode"]
		if !hasMode {
			// Legacy flat mode (mode omitted): preserve backward-compatible parsing
			// by reading only pattern and not rejecting unrelated extra parameters
			// before authorization/service evaluation.
			patterns := query["pattern"]
			if len(patterns) != 1 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			result, err := svc.SearchKeys(r.Context(), identity, targetID, patterns[0])
			if err != nil {
				writeQueryExecutionError(w, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, result)
			return
		}
		for key := range query {
			switch key {
			case "mode", "pattern", "prefix", "delimiter", "cursor", "maxKeys":
			default:
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
		}
		if len(modes) != 1 || (modes[0] != "flat" && modes[0] != "tree") {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		mode := modes[0]
		if mode == "flat" {
			if len(query["prefix"]) > 0 || len(query["delimiter"]) > 0 || len(query["cursor"]) > 0 || len(query["maxKeys"]) > 0 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			patterns := query["pattern"]
			if len(patterns) != 1 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			result, err := svc.SearchKeys(r.Context(), identity, targetID, patterns[0])
			if err != nil {
				writeQueryExecutionError(w, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, result)
			return
		}

		// mode=tree
		var req service.RedisKeyTreeRequest
		prefixes, hasPrefix := query["prefix"]
		patterns, hasPattern := query["pattern"]
		if hasPrefix && hasPattern {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		if hasPrefix {
			if len(prefixes) != 1 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			req.Prefix = prefixes[0]
		} else if hasPattern {
			if len(patterns) != 1 || len(patterns[0]) < 2 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			cut, hasStar := strings.CutSuffix(patterns[0], "*")
			if !hasStar || cut == "" {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			req.Prefix = cut
		}
		if delims, present := query["delimiter"]; present {
			if len(delims) != 1 || (delims[0] != ":" && delims[0] != "_" && delims[0] != "-") {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			req.Delimiter = delims[0]
		}
		if cursors, present := query["cursor"]; present {
			if len(cursors) != 1 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			_, _, canonical, parseErr := service.ParseRedisTreeCursor(cursors[0])
			if parseErr != nil {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			req.Cursor = canonical
		}
		if maxKeysVals, present := query["maxKeys"]; present {
			if len(maxKeysVals) != 1 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			n, parseErr := strconv.Atoi(maxKeysVals[0])
			if parseErr != nil || strconv.Itoa(n) != maxKeysVals[0] || n < 1 || n > 100 {
				writeQueryExecutionError(w, service.ErrQueryValidationFailed)
				return
			}
			req.MaxKeys = n
		}
		result, err := svc.SearchKeysTree(r.Context(), identity, targetID, req)
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
	}
}
