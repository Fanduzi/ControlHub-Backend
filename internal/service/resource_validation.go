package service

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/fan/controlhub/internal/model"
)

var resourceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// ValidateResourceUpdate applies the normal resource update rules to a
// current resource without performing another repository read.
func ValidateResourceUpdate(existing model.Resource, patch model.ResourcePatchRequest) (model.ResourceUpdateInput, error) {
	if existing.IsArchived() {
		return model.ResourceUpdateInput{}, ErrResourceArchived
	}
	if patch.HasImmutableFields() {
		return model.ResourceUpdateInput{}, wrapValidation("immutable resource fields cannot be updated")
	}
	if !patch.HasMutableFields() {
		return model.ResourceUpdateInput{}, wrapValidation("at least one mutable field is required")
	}
	if patch.Name != nil {
		if *patch.Name == "" {
			return model.ResourceUpdateInput{}, wrapValidation("name is required")
		}
		if !resourceNamePattern.MatchString(*patch.Name) {
			return model.ResourceUpdateInput{}, wrapValidation("name must be operations-friendly")
		}
	}
	if patch.ResourceSubtype != nil {
		if err := model.ValidateResourceSubtype(string(existing.ResourceType), *patch.ResourceSubtype); err != nil {
			return model.ResourceUpdateInput{}, wrapValidation(err.Error())
		}
	}
	if patch.DisplayName != nil && *patch.DisplayName == "" {
		return model.ResourceUpdateInput{}, wrapValidation("displayName is required")
	}
	if patch.EnvironmentID != nil && *patch.EnvironmentID == 0 {
		return model.ResourceUpdateInput{}, wrapValidation("environmentId is required")
	}
	if patch.OwnerID != nil && *patch.OwnerID == 0 {
		return model.ResourceUpdateInput{}, wrapValidation("ownerId is required")
	}
	if patch.Source != nil && *patch.Source != "manual" {
		return model.ResourceUpdateInput{}, wrapValidation("source must be manual")
	}
	if patch.LifecycleStatus != nil {
		if err := patch.LifecycleStatus.Validate(); err != nil {
			return model.ResourceUpdateInput{}, wrapValidation("lifecycleStatus is not supported")
		}
	}
	if patch.HealthStatus != nil {
		if err := patch.HealthStatus.Validate(); err != nil {
			return model.ResourceUpdateInput{}, wrapValidation("healthStatus is not supported")
		}
	}
	if patch.ClearHealthStatus && patch.HealthStatus != nil {
		return model.ResourceUpdateInput{}, wrapValidation("healthStatus cannot be set and cleared together")
	}
	if patch.Labels != nil {
		if err := validateResourceLabels(*patch.Labels); err != nil {
			return model.ResourceUpdateInput{}, wrapValidation(err.Error())
		}
	}
	if patch.Aliases != nil {
		normalized, err := normalizeAliases(*patch.Aliases)
		if err != nil {
			return model.ResourceUpdateInput{}, wrapValidation(err.Error())
		}
		patch.Aliases = &normalized
	}
	if patch.ExternalIdentifiers != nil {
		normalized, err := normalizeExternalIdentifiers(*patch.ExternalIdentifiers)
		if err != nil {
			return model.ResourceUpdateInput{}, wrapValidation(err.Error())
		}
		patch.ExternalIdentifiers = &normalized
	}
	if patch.ExternalID != nil {
		next := make([]model.ResourceExternalIdentifier, 0, len(existing.ExternalIdentifiers)+1)
		for _, identifier := range existing.ExternalIdentifiers {
			if identifier.System != "legacy" {
				next = append(next, identifier)
			}
		}
		if value := strings.TrimSpace(*patch.ExternalID); value != "" {
			next = append(next, model.ResourceExternalIdentifier{System: "legacy", Value: value})
		}
		patch.ExternalIdentifiers = &next
		patch.ExternalID = nil
	}
	return patch.ToUpdateInput(), nil
}

func validateResourceCreateInput(input model.ResourceCreateInput) error {
	var ve *ValidationError

	if err := input.ResourceType.Validate(); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("resourceType", "Resource type is not supported")
	}
	if input.Name == "" {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("name", "Name is required")
	} else if !resourceNamePattern.MatchString(input.Name) {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("name", "Must match pattern: lowercase letters, numbers, dots, hyphens, underscores")
	}
	if input.DisplayName == "" {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("displayName", "Display name is required")
	}
	if input.EnvironmentID == 0 {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("environmentId", "Environment is required")
	}
	if input.OwnerID == 0 {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("ownerId", "Owner is required")
	}
	if err := input.LifecycleStatus.Validate(); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("lifecycleStatus", "Lifecycle status is not supported")
	}
	if err := input.HealthStatus.Validate(); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("healthStatus", "Health status is not supported")
	}
	if err := input.Origin.Validate(); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("origin", "Origin must be manual, imported, or discovered")
	}
	if _, err := normalizeAliases(input.Aliases); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("aliases", err.Error())
	}
	if _, err := normalizeExternalIdentifiers(input.ExternalIdentifiers); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("externalIdentifiers", err.Error())
	}
	if err := model.ValidateResourceSubtype(string(input.ResourceType), input.ResourceSubtype); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("resourceSubtype", err.Error())
	}
	if err := validateResourceLabels(input.Labels); err != nil {
		if ve == nil {
			ve = newValidationError("validation failed")
		}
		ve.WithField("labels", err.Error())
	}

	if input.ResourceType.Validate() == nil {
		fields := input.Profile
		if fields == nil && profileRequiresIdentity(input.ResourceType) {
			fields = map[string]any{}
		}
		if fields != nil {
			if err := validateProfileFields(input.ResourceType, fields, true); err != nil {
				var pe *ValidationError
				if errors.As(err, &pe) {
					if ve == nil {
						ve = newValidationError("validation failed")
					}
					for field, message := range pe.Fields {
						ve.WithField(field, message)
					}
				} else {
					return err // ErrProfileNotSupported for types without a profile table
				}
			}
		}
		if err := validateMinimumManualIdentity(input.ResourceType, input.Profile); err != nil {
			var pe *ValidationError
			if errors.As(err, &pe) {
				if ve == nil {
					ve = newValidationError("validation failed")
				}
				for field, message := range pe.Fields {
					if ve.Fields[field] == "" {
						ve.WithField(field, message)
					}
				}
			} else {
				return err
			}
		}
	}

	if ve != nil {
		return ve
	}
	return nil
}

func profileRequiresIdentity(resourceType model.ResourceType) bool {
	specs, ok := profileFieldSchemas[resourceType]
	if !ok {
		return false
	}
	for _, spec := range specs {
		if spec.required {
			return true
		}
	}
	return false
}

func normalizeResourceCreateInput(input model.ResourceCreateInput) model.ResourceCreateInput {
	input.ApplyLegacyCreateFields()
	input.Source = string(input.Origin)
	if normalized, err := normalizeAliases(input.Aliases); err == nil {
		input.Aliases = normalized
	}
	if normalized, err := normalizeExternalIdentifiers(input.ExternalIdentifiers); err == nil {
		input.ExternalIdentifiers = normalized
	}
	return input
}

func normalizeAliases(aliases []string) ([]string, error) {
	result := make([]string, 0, len(aliases))
	seen := make(map[string]bool, len(aliases))
	for _, raw := range aliases {
		alias := strings.ToLower(strings.TrimSpace(raw))
		if alias == "" || len(alias) > 255 || !resourceNamePattern.MatchString(alias) {
			return nil, errors.New("aliases must be non-empty operations-friendly names of at most 255 characters")
		}
		if !seen[alias] {
			seen[alias] = true
			result = append(result, alias)
		}
	}
	return result, nil
}

func normalizeExternalIdentifiers(identifiers []model.ResourceExternalIdentifier) ([]model.ResourceExternalIdentifier, error) {
	result := make([]model.ResourceExternalIdentifier, 0, len(identifiers))
	seen := make(map[string]bool, len(identifiers))
	for _, identifier := range identifiers {
		system := strings.ToLower(strings.TrimSpace(identifier.System))
		value := strings.TrimSpace(identifier.Value)
		if system == "" || value == "" || len(system) > 128 || len(value) > 255 || !resourceNamePattern.MatchString(system) {
			return nil, errors.New("external identifiers require an operations-friendly system and non-empty value")
		}
		key := system + "\x00" + value
		if !seen[key] {
			seen[key] = true
			result = append(result, model.ResourceExternalIdentifier{System: system, Value: value})
		}
	}
	return result, nil
}

// ValidationError carries field-level validation details.
type ValidationError struct {
	Message string
	Fields  map[string]string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", ErrValidationFailed, e.Message)
}

func (e *ValidationError) Unwrap() error {
	return ErrValidationFailed
}

func newValidationError(msg string) *ValidationError {
	return &ValidationError{Message: msg, Fields: map[string]string{}}
}

func (e *ValidationError) WithField(field, msg string) *ValidationError {
	e.Fields[field] = msg
	return e
}

func wrapValidation(message string) error {
	return fmt.Errorf("%w: %s", ErrValidationFailed, message)
}

func validateResourceLabels(labels map[string]string) error {
	for key, value := range labels {
		if containsControlChars(key) {
			return fmt.Errorf("label key %q contains control characters", key)
		}
		if containsControlChars(value) {
			return fmt.Errorf("label value for key %q contains control characters", key)
		}
		lowerKey := strings.ToLower(key)
		for _, reserved := range []string{"credential", "password", "token", "dsn", "secret"} {
			if strings.Contains(lowerKey, reserved) {
				return fmt.Errorf("label key %q is reserved for sensitive data", key)
			}
		}
	}
	return nil
}

func containsControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
