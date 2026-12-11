package mysql

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func fmtNullUint64(v sql.Null[uint64]) string {
	if !v.Valid {
		return ""
	}
	return strconv.FormatUint(v.V, 10)
}

func fmtNullInt64(v sql.NullInt64) string {
	if !v.Valid {
		return ""
	}
	return strconv.FormatInt(v.Int64, 10)
}

func fmtNullTime(v sql.NullTime) string {
	if !v.Valid {
		return ""
	}
	return v.Time.UTC().Format(time.RFC3339)
}

// redactComplianceWebhookOrigin strips userinfo, path, query, and fragment from
// any webhook URL so embedded path/query tokens on self-hosted or SaaS webhooks
// can never leak into compliance evidence packs (ADR-2).
func redactComplianceWebhookOrigin(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil || parsed.Scheme == "" || parsed.Host == "" {
		return "[redacted]"
	}
	return parsed.Scheme + "://" + parsed.Host + "/[redacted]"
}

func sanitizeAuditChangesForCompliance(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return "[redacted]"
	}
	cleaned := scrubComplianceJSONValue("", parsed)
	out, err := json.Marshal(cleaned)
	if err != nil {
		return "[redacted]"
	}
	return string(out)
}

func scrubComplianceJSONValue(parentKey string, v any) any {
	switch val := v.(type) {
	case map[string]any:
		res := make(map[string]any, len(val))
		// AuditChange structs have {"field":"...","operation":"...","before":...,"after":...}.
		effectiveKey := parentKey
		if f, ok := val["field"].(string); ok && f != "" {
			effectiveKey = f
		}
		for k, elem := range val {
			childKey := k
			if k == "before" || k == "after" || k == "old" || k == "new" {
				childKey = effectiveKey
			}
			res[k] = scrubComplianceJSONValue(childKey, elem)
		}
		return res
	case []any:
		res := make([]any, len(val))
		for i, elem := range val {
			res[i] = scrubComplianceJSONValue(parentKey, elem)
		}
		return res
	case string:
		return scrubComplianceString(parentKey, val)
	default:
		return v
	}
}

var complianceSensitiveValueMarkers = []string{
	"cv1.",
	"ev1.",
	"wh1.",
	"$argon2",
	"$2a$",
	"$2b$",
	"$2y$",
	"chmp_",
	"chci_",
	"mysql://",
	"postgres://",
	"postgresql://",
	"redis://",
	"rediss://",
	"mongodb://",
	"mongodb+srv://",
}

func scrubComplianceString(key, val string) string {
	lowerKey := strings.ToLower(key)
	trimmed := strings.TrimSpace(val)
	lowerVal := strings.ToLower(trimmed)

	for _, marker := range complianceSensitiveValueMarkers {
		if strings.Contains(lowerVal, marker) {
			return "[redacted]"
		}
	}
	if strings.HasPrefix(lowerVal, "http://") || strings.HasPrefix(lowerVal, "https://") {
		if !strings.ContainsAny(trimmed, " \t\r\n") {
			return redactComplianceWebhookOrigin(trimmed)
		}
		return "[redacted]"
	}
	if containsURIWithUserinfo(trimmed) {
		return "[redacted]"
	}
	for _, secretKey := range []string{"secret", "password", "token", "ciphertext", "dsn", "statement", "postmortem"} {
		if strings.Contains(lowerKey, secretKey) {
			return "[redacted]"
		}
	}
	if strings.Contains(lowerKey, "url") || strings.Contains(lowerKey, "endpoint") {
		return redactComplianceWebhookOrigin(trimmed)
	}
	return val
}

// containsURIWithUserinfo reports whether s contains any scheme://... authority
// carrying an '@' credential separator before the path/query/fragment/whitespace.
func containsURIWithUserinfo(s string) bool {
	rest := s
	for {
		idx := strings.Index(rest, "://")
		if idx < 0 {
			return false
		}
		after := rest[idx+3:]
		end := strings.IndexAny(after, "/?# \t\r\n\"'")
		authority := after
		if end >= 0 {
			authority = after[:end]
		}
		if strings.Contains(authority, "@") {
			return true
		}
		rest = after
	}
}
