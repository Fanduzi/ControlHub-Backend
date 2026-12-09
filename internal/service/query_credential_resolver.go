// Package service provides credential resolvers for the query sandbox:
// environment-backed lookup and composite managed-vault + env-fallback lookup.
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

// credentialEnvPrefix is the environment-variable prefix the resolver reads.
// A credential_ref ORDER_MYSQL_RO resolves from
// CONTROLHUB_QUERY_CREDENTIAL_ORDER_MYSQL_RO.
const credentialEnvPrefix = "CONTROLHUB_QUERY_CREDENTIAL_"

// ErrQueryCredentialSecretNotFound indicates no managed encrypted secret row
// exists for the requested credential_ref.
var ErrQueryCredentialSecretNotFound = errors.New("managed query credential secret not found")

// QueryCredentialSecretReader fetches an encrypted managed credential secret
// row by its validated credentialRef.
type QueryCredentialSecretReader interface {
	GetSecretByRef(ctx context.Context, credentialRef string) (model.QueryCredentialSecretRecord, error)
}

// QueryCredentialSecretSourceInspector is an optional capability implemented by
// credential resolvers that can report whether a validated credentialRef is
// currently backed by a managed vault secret, an environment variable, or
// neither. Implementations never return or log DSN material.
type QueryCredentialSecretSourceInspector interface {
	InspectSecretSource(ctx context.Context, credentialRef string) model.QueryCredentialSecretSource
}

// EnvCredentialResolver resolves a credential_ref to a DSN held in the process
// environment. The DSN/password is never persisted in ControlHub tables, never
// logged, and never returned through any API.
type EnvCredentialResolver struct {
	lookup func(key string) string
}

// NewEnvCredentialResolver builds a resolver that reads os.Getenv.
func NewEnvCredentialResolver() *EnvCredentialResolver {
	return &EnvCredentialResolver{lookup: os.Getenv}
}

// NewEnvCredentialResolverWithLookup builds an EnvCredentialResolver with a
// custom environment lookup function (primarily for deterministic testing).
func NewEnvCredentialResolverWithLookup(lookup func(key string) string) *EnvCredentialResolver {
	if lookup == nil {
		lookup = os.Getenv
	}
	return &EnvCredentialResolver{lookup: lookup}
}

// Resolve validates the ref first (fail closed — never performs an env lookup
// with an unvalidated key) and then reads the DSN from the environment. A
// missing or unset credential fails closed; the DSN never appears in the error.
func (r *EnvCredentialResolver) Resolve(_ context.Context, credentialRef string) (string, error) {
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return "", err
	}
	dsn := r.lookup(credentialEnvPrefix + credentialRef)
	if dsn == "" {
		return "", fmt.Errorf("credential %s is not configured", credentialRef)
	}
	return dsn, nil
}

// HasEnv reports whether a non-empty environment fallback exists for a
// validated credentialRef without returning or logging the DSN.
func (r *EnvCredentialResolver) HasEnv(credentialRef string) bool {
	if r == nil || r.lookup == nil {
		return false
	}
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return false
	}
	return r.lookup(credentialEnvPrefix+credentialRef) != ""
}

// InspectSecretSource reports "env" when the process environment defines a
// non-empty DSN for the validated credentialRef, or "unconfigured" otherwise.
func (r *EnvCredentialResolver) InspectSecretSource(_ context.Context, credentialRef string) model.QueryCredentialSecretSource {
	if r.HasEnv(credentialRef) {
		return model.QueryCredentialSecretSourceEnv
	}
	return model.QueryCredentialSecretSourceUnconfigured
}

// CompositeCredentialResolver resolves query target credentials by checking
// the encrypted managed secret store first and falling back to process
// environment variables when no managed row exists.
type CompositeCredentialResolver struct {
	store   QueryCredentialSecretReader
	keyring *credvault.Keyring
	env     *EnvCredentialResolver
}

// NewCompositeCredentialResolver wires a managed encrypted secret reader, an
// AES-256-GCM keyring, and an optional EnvCredentialResolver fallback.
func NewCompositeCredentialResolver(
	store QueryCredentialSecretReader,
	keyring *credvault.Keyring,
	env *EnvCredentialResolver,
) *CompositeCredentialResolver {
	return &CompositeCredentialResolver{
		store:   store,
		keyring: keyring,
		env:     env,
	}
}

// Resolve validates credentialRef fail-closed, checks the managed encrypted
// secret store first, and falls back to EnvCredentialResolver only when no
// managed row exists. Decryption or persistence errors fail closed without
// falling back to potentially stale env values or leaking secret material.
func (r *CompositeCredentialResolver) Resolve(ctx context.Context, credentialRef string) (string, error) {
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return "", err
	}
	if r.store != nil {
		rec, err := r.store.GetSecretByRef(ctx, credentialRef)
		switch {
		case err == nil:
			if r.keyring == nil {
				return "", fmt.Errorf("managed credential %s cannot be decrypted", credentialRef)
			}
			plain, decErr := r.keyring.Decrypt(credentialRef, rec.DSNCiphertext)
			if decErr != nil || plain == "" {
				return "", fmt.Errorf("managed credential %s cannot be decrypted", credentialRef)
			}
			return plain, nil
		case errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrQueryCredentialSecretNotFound):
			// No managed secret configured; fall through to env fallback.
		default:
			return "", fmt.Errorf("managed credential %s lookup failed", credentialRef)
		}
	}
	if r.env != nil {
		return r.env.Resolve(ctx, credentialRef)
	}
	return "", fmt.Errorf("credential %s is not configured", credentialRef)
}

// InspectSecretSource reports whether credentialRef resolves from the managed
// encrypted secret store ("managed"), environment variable fallback ("env"),
// or neither ("unconfigured"). It never returns or logs DSN material.
func (r *CompositeCredentialResolver) InspectSecretSource(ctx context.Context, credentialRef string) model.QueryCredentialSecretSource {
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return model.QueryCredentialSecretSourceUnconfigured
	}
	if r.store != nil {
		rec, err := r.store.GetSecretByRef(ctx, credentialRef)
		switch {
		case err == nil:
			if r.keyring != nil {
				if plain, decErr := r.keyring.Decrypt(credentialRef, rec.DSNCiphertext); decErr == nil && plain != "" {
					return model.QueryCredentialSecretSourceManaged
				}
			}
			return model.QueryCredentialSecretSourceUnconfigured
		case errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrQueryCredentialSecretNotFound):
			// Fall through to env check.
		default:
			return model.QueryCredentialSecretSourceUnconfigured
		}
	}
	if r.env != nil && r.env.HasEnv(credentialRef) {
		return model.QueryCredentialSecretSourceEnv
	}
	return model.QueryCredentialSecretSourceUnconfigured
}
