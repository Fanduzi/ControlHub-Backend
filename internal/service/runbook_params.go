package service

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

// ValidateRunbookParametersSchema validates a runbook's parameter schema
// against the closed validator format allowlist (max 16 params, zero arbitrary regex).
func ValidateRunbookParametersSchema(schema []model.RunbookParamSchema) ([]model.RunbookParamSchema, error) {
	if len(schema) > model.MaxRunbookParametersCount {
		return nil, fmt.Errorf("%w: parametersSchema cannot exceed %d parameters", ErrValidationFailed, model.MaxRunbookParametersCount)
	}
	seen := make(map[string]struct{}, len(schema))
	clean := make([]model.RunbookParamSchema, 0, len(schema))
	for _, p := range schema {
		name, err := model.ValidateRunbookParamName(p.Name)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("%w: duplicate parameter %q", ErrValidationFailed, name)
		}
		seen[name] = struct{}{}

		format, err := model.ValidateRunbookParamFormat(p.Format)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		desc, err := model.ValidateGovernanceText("parameter description", p.Description, 0, 256, false)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		p.Name = name
		p.Format = format
		p.Description = desc

		switch format {
		case model.RunbookParamFormatIntRange:
			if p.MinInt != nil && p.MaxInt != nil && *p.MinInt > *p.MaxInt {
				return nil, fmt.Errorf("%w: parameter %q minInt cannot exceed maxInt", ErrValidationFailed, name)
			}
		case model.RunbookParamFormatEnum:
			if len(p.EnumValues) == 0 || len(p.EnumValues) > 32 {
				return nil, fmt.Errorf("%w: enum parameter %q must define 1..32 enumValues", ErrValidationFailed, name)
			}
			for i, v := range p.EnumValues {
				v = strings.TrimSpace(v)
				if v == "" || len(v) > 64 {
					return nil, fmt.Errorf("%w: enum parameter %q has invalid value", ErrValidationFailed, name)
				}
				p.EnumValues[i] = v
			}
			p.EnumValues = model.DedupStrings(p.EnumValues)
		}

		if p.Default != nil {
			normDefault, vErr := validateSingleRunbookParam(p, p.Default)
			if vErr != nil {
				return nil, fmt.Errorf("%w: invalid default for parameter %q: %v", ErrValidationFailed, name, vErr)
			}
			p.Default = normDefault
		}
		clean = append(clean, p)
	}
	return clean, nil
}

// ValidateAndCanonicalizeRunbookParams enforces closed parameter allowlisting,
// strict format validation, and bounded canonical JSON (<= 8 KiB) + SHA-256.
func ValidateAndCanonicalizeRunbookParams(schema []model.RunbookParamSchema, input map[string]any) (map[string]any, []byte, [32]byte, error) {
	byName := make(map[string]model.RunbookParamSchema, len(schema))
	for _, p := range schema {
		byName[p.Name] = p
	}
	for key := range input {
		if _, ok := byName[key]; !ok {
			return nil, nil, [32]byte{}, fmt.Errorf("%w: unknown runbook parameter %q", ErrValidationFailed, key)
		}
	}

	out := make(map[string]any, len(schema))
	for _, p := range schema {
		rawVal, provided := input[p.Name]
		if !provided || rawVal == nil {
			if p.Default != nil {
				out[p.Name] = p.Default
				continue
			}
			if p.Required {
				return nil, nil, [32]byte{}, fmt.Errorf("%w: required runbook parameter %q is missing", ErrValidationFailed, p.Name)
			}
			continue
		}
		normVal, err := validateSingleRunbookParam(p, rawVal)
		if err != nil {
			return nil, nil, [32]byte{}, fmt.Errorf("%w: parameter %q: %v", ErrValidationFailed, p.Name, err)
		}
		out[p.Name] = normVal
	}

	raw, sum, err := model.CanonicalizeParamsJSON(out)
	if err != nil {
		return nil, nil, [32]byte{}, fmt.Errorf("%w: encode params: %v", ErrValidationFailed, err)
	}
	if len(raw) > model.MaxRunbookParamsJSONBytes {
		return nil, nil, [32]byte{}, fmt.Errorf("%w: params payload exceeds %d bytes", ErrValidationFailed, model.MaxRunbookParamsJSONBytes)
	}
	return out, raw, sum, nil
}

func validateSingleRunbookParam(p model.RunbookParamSchema, raw any) (any, error) {
	switch p.Format {
	case model.RunbookParamFormatPlainText:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		if !utf8.ValidString(s) || len(s) > model.MaxRunbookParamStringBytes {
			return nil, fmt.Errorf("must be valid UTF-8 <= %d bytes", model.MaxRunbookParamStringBytes)
		}
		s = strings.TrimSpace(s)
		for _, r := range s {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("must not contain control characters")
			}
		}
		return s, nil

	case model.RunbookParamFormatK8sDNSLabel:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if len(s) == 0 || len(s) > 63 || !model.K8sDNSLabelRegexp.MatchString(s) {
			return nil, fmt.Errorf("must be a valid Kubernetes DNS-1123 label")
		}
		return s, nil

	case model.RunbookParamFormatK8sDNSSubdomain:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if len(s) == 0 || len(s) > 253 || strings.Contains(s, "..") || strings.Contains(s, "/") || !model.K8sDNSSubdomainRegexp.MatchString(s) {
			return nil, fmt.Errorf("must be a valid Kubernetes DNS subdomain")
		}
		return s, nil

	case model.RunbookParamFormatGitRef:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if !validGitRefValue(s) {
			return nil, fmt.Errorf("must be a valid git ref")
		}
		return s, nil

	case model.RunbookParamFormatAlnumSlug:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if !validSafeSegment(s) {
			return nil, fmt.Errorf("must be a valid alphanumeric slug")
		}
		return s, nil

	case model.RunbookParamFormatIntRange:
		iv, ok := asStrictInt(raw)
		if !ok {
			return nil, fmt.Errorf("must be an integer")
		}
		if p.MinInt != nil && iv < *p.MinInt {
			return nil, fmt.Errorf("must be >= %d", *p.MinInt)
		}
		if p.MaxInt != nil && iv > *p.MaxInt {
			return nil, fmt.Errorf("must be <= %d", *p.MaxInt)
		}
		return iv, nil

	case model.RunbookParamFormatEnum:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if !slices.Contains(p.EnumValues, s) {
			return nil, fmt.Errorf("must be one of %v", p.EnumValues)
		}
		return s, nil

	case model.RunbookParamFormatBool:
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("must be a boolean")
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported parameter format %q", p.Format)
	}
}

const maxSafeJSONInt int64 = (1 << 53) - 1

func asStrictInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		if int64(v) < -maxSafeJSONInt || int64(v) > maxSafeJSONInt {
			return 0, false
		}
		return v, true
	case int64:
		if v < -maxSafeJSONInt || v > maxSafeJSONInt || v < int64(math.MinInt) || v > int64(math.MaxInt) {
			return 0, false
		}
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		if v < -float64(maxSafeJSONInt) || v > float64(maxSafeJSONInt) {
			return 0, false
		}
		iv := int64(v)
		if iv < int64(math.MinInt) || iv > int64(math.MaxInt) {
			return 0, false
		}
		return int(iv), true
	default:
		return 0, false
	}
}
