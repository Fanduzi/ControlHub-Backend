package opscli

import (
	"context"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
)

// checkDoctorKMSProvider executes Check #10 (kms_provider): validates KMS
// configuration, HTTPS/SSRF rules, unwrap cache TTL bounds, and performs a
// non-mutating read-only provider health check when an external KMS provider is
// configured. Zero tokens, credentials, or raw URLs are ever emitted (ADR-6 / C-W1-P0-6).
func checkDoctorKMSProvider(ctx context.Context, getenv func(string) string) DoctorCheck {
	kmsCfg, err := config.ParseKMSConfig(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "kms_provider",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}

	details := map[string]any{
		"provider":              kmsCfg.Provider,
		"unwrapCacheTtlSeconds": int(kmsCfg.UnwrapCacheTTL / time.Second),
		"allowLoopback":         kmsCfg.AllowLoopback,
	}
	if kmsCfg.LegacyProvider != "" {
		details["legacyProvider"] = kmsCfg.LegacyProvider
	}

	if kmsCfg.Provider == credvault.ProviderNameEnv {
		if kmsCfg.LegacyProvider != "" {
			return DoctorCheck{
				Name:    "kms_provider",
				Status:  DoctorWarn,
				Message: fmt.Sprintf("local env KMS active with rollback legacy provider %s enabled (complete `controlhub vault rewrap` then clear CONTROLHUB_KMS_LEGACY_PROVIDER)", kmsCfg.LegacyProvider),
				Details: details,
			}
		}
		return DoctorCheck{
			Name:    "kms_provider",
			Status:  DoctorOK,
			Message: "local env KMS provider active (no external KMS configured)",
			Details: details,
		}
	}

	kr, err := ResolveVaultKeyring(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "kms_provider",
			Status:  DoctorFail,
			Message: err.Error(),
			Details: details,
		}
	}
	defer kr.Close()

	details["primaryKeyId"] = kr.PrimaryKeyID()
	details["activeEnvelopeVersion"] = kr.ActiveEnvelopeVersion()

	healthCtx, cancel := context.WithTimeout(ctx, credvault.DefaultKMSTimeout)
	defer cancel()
	status, hErr := kr.CheckHealth(healthCtx)
	details["healthy"] = status.Healthy
	details["latencyMs"] = status.LatencyMs
	if status.KeyVersion != "" {
		details["keyVersion"] = status.KeyVersion
	}
	if status.KeyState != "" {
		details["keyState"] = status.KeyState
	}

	if hErr != nil || !status.Healthy {
		msg := status.Message
		if msg == "" {
			msg = "external KMS provider health check failed"
		}
		return DoctorCheck{
			Name:    "kms_provider",
			Status:  DoctorFail,
			Message: fmt.Sprintf("external KMS provider %s unreachable: %s", kmsCfg.Provider, msg),
			Details: details,
		}
	}

	return DoctorCheck{
		Name:    "kms_provider",
		Status:  DoctorOK,
		Message: fmt.Sprintf("external KMS provider %s verified (keyId=%s, latency=%dms)", kmsCfg.Provider, kr.PrimaryKeyID(), status.LatencyMs),
		Details: details,
	}
}
