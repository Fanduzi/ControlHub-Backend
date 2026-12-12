package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
)

type lockedProdTLSCandidate struct {
	ResourceID      uint64
	DisplayName     string
	ExpiresAt       time.Time
	ChainVerified   bool
	EnvironmentID   *uint64
	EnvironmentSlug string
	EnvironmentTier string
	OwnerID         *uint64
	TeamID          *uint64
}

func sameOptionalUint64(a *uint64, b sql.Null[uint64]) bool {
	if a == nil || *a == 0 {
		return !b.Valid || b.V == 0
	}
	return b.Valid && b.V == *a
}

func derefUint64OrZero(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

// upsertProdTLSExpiryIncidentTx creates or upgrades a scoped production TLS
// auto-incident inside a TX where resource_tls_certificates(resource_id) is
// ALREADY locked FOR UPDATE (ADR-7 / Astra P1-1 / Astra P1-4).
//
// Scope isolation guarantees:
//   - group_key_sha256 includes (resource_id, scope_environment_id, scope_owner_id, owning_team_id)
//     so ownership transfers never collide with or leak into a prior team's incident.
//   - Locked existing incident scope columns are re-verified against current resource scope.
//   - Historical timeline entries remain strictly neutral (zero mutable live resource DisplayName).
//   - Uniqueness is additionally enforced by uk_incidents_open_internal_group across both
//     automatic creation and manual reopen; a concurrent reopen 1062 falls back cleanly.
func upsertProdTLSExpiryIncidentTx(
	ctx context.Context,
	tx *sql.Tx,
	cand lockedProdTLSCandidate,
	bucket string,
	nowUTC time.Time,
) (incidentID uint64, created bool, upgraded bool, err error) {
	resID := cand.ResourceID
	groupKey := sha256.Sum256([]byte(fmt.Sprintf(
		"controlhub:tls_expiry:%d:env:%d:owner:%d:team:%d",
		resID,
		derefUint64OrZero(cand.EnvironmentID),
		derefUint64OrZero(cand.OwnerID),
		derefUint64OrZero(cand.TeamID),
	)))
	targetSev := "p3"
	if bucket == model.ExpiryBucketExpired {
		targetSev = "p2"
	}

	if existingID, upg, found, err := lookupAndUpgradeOpenTLSIncidentTx(ctx, tx, groupKey[:], cand, bucket, targetSev, nowUTC); err != nil {
		return 0, false, false, err
	} else if found {
		return existingID, false, upg, nil
	}

	var owningTeamSlug string
	if cand.TeamID != nil && *cand.TeamID > 0 {
		_ = tx.QueryRowContext(ctx, `select slug from teams where id = ? and archived_at is null`, *cand.TeamID).Scan(&owningTeamSlug)
	}

	title := model.CleanAlertText(fmt.Sprintf("Production TLS certificate %s: %s", bucket, cand.DisplayName), 200, false)
	if !cand.ChainVerified && bucket == model.ExpiryBucketHealthy {
		title = model.CleanAlertText(fmt.Sprintf("Production TLS certificate verification failed: %s", cand.DisplayName), 200, false)
	}
	// Neutral timeline/summary text (zero mutable live display name in historical timelines).
	summary := model.CleanAlertText(
		fmt.Sprintf("Automated Expiry Radar detected production TLS certificate risk (%s, chainVerified=%t, expiresAt=%s)",
			bucket, cand.ChainVerified, cand.ExpiresAt.UTC().Format(time.RFC3339)),
		500, false,
	)

	tmpKey := newTempEntityKey("TMPINC")
	res, err := tx.ExecContext(ctx, `
		insert into incidents (
			incident_key, integration_id, title, summary, severity, status, source,
			group_key_sha256, resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			triggered_at, created_by_user_id, version, created_at, updated_at
		) values (?, null, ?, ?, ?, 'triggered', 'alert', ?, ?, ?, ?, ?, ?, null, 1, ?, ?)
	`, tmpKey, title, summary, targetSev, groupKey[:], resID,
		nullableUint64Ptr(cand.EnvironmentID), nullableUint64Ptr(cand.OwnerID), nullableUint64Ptr(cand.TeamID),
		nowUTC, nowUTC, nowUTC)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			// Concurrent reopen committed an open incident for this exact internal group;
			// re-select and apply any pending p3 -> p2 upgrade cleanly.
			if existingID, upg, found, lErr := lookupAndUpgradeOpenTLSIncidentTx(ctx, tx, groupKey[:], cand, bucket, targetSev, nowUTC); lErr != nil {
				return 0, false, false, lErr
			} else if found {
				return existingID, false, upg, nil
			}
		}
		return 0, false, false, fmt.Errorf("insert tls expiry incident: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return 0, false, false, err
	}
	incID := uint64(id64)
	incKey := fmt.Sprintf("INC-%06d", incID)
	if _, err := tx.ExecContext(ctx, `update incidents set incident_key = ?, updated_at = utc_timestamp(6) where id = ?`, incKey, incID); err != nil {
		return 0, false, false, fmt.Errorf("assign tls incident key: %w", err)
	}

	if err := attachDefaultEscalationPolicyTx(ctx, tx, incID, cand.TeamID); err != nil {
		return 0, false, false, err
	}

	metaJSON, _ := json.Marshal(map[string]any{
		"source":        "expiry_radar",
		"resourceId":    resID,
		"bucket":        bucket,
		"chainVerified": cand.ChainVerified,
	})
	if _, err := tx.ExecContext(ctx, `
		insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
		values (?, 'incident_triggered', null, ?, ?, ?)
	`, incID, summary, string(metaJSON), nowUTC); err != nil {
		return 0, false, false, fmt.Errorf("insert tls incident timeline: %w", err)
	}

	payloadJSON, err := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentTriggered,
		OccurredAt:          nowUTC,
		IncidentID:          incID,
		IncidentKey:         incKey,
		Title:               title,
		Priority:            targetSev,
		State:               model.IncidentStatusTriggered,
		StateVersion:        1,
		TeamSlug:            owningTeamSlug,
		EnvironmentSlug:     cand.EnvironmentSlug,
		ResourceID:          &resID,
		ResourceDisplayName: cand.DisplayName,
	})
	if err != nil {
		return 0, false, false, err
	}
	dedupeKey := fmt.Sprintf("incident:%d:triggered:v1", incID)
	if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentTriggered, incID, 1, dedupeKey, cand.TeamID, payloadJSON); err != nil {
		return 0, false, false, err
	}
	return incID, true, false, nil
}

func lookupAndUpgradeOpenTLSIncidentTx(
	ctx context.Context,
	tx *sql.Tx,
	groupKey []byte,
	cand lockedProdTLSCandidate,
	bucket, targetSev string,
	nowUTC time.Time,
) (uint64, bool, bool, error) {
	var (
		existingID    uint64
		existingSev   string
		existingEnvID sql.Null[uint64]
		existingOwnID sql.Null[uint64]
		existingTeam  sql.Null[uint64]
	)
	err := tx.QueryRowContext(ctx, `
		select id, severity, scope_environment_id, scope_owner_id, owning_team_id
		from incidents
		where open_internal_group_key = ?
		for update
	`, groupKey).Scan(&existingID, &existingSev, &existingEnvID, &existingOwnID, &existingTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, fmt.Errorf("lookup open tls expiry incident: %w", err)
	}

	// Defense-in-depth: confirm locked incident scope still matches current resource scope.
	if !sameOptionalUint64(cand.EnvironmentID, existingEnvID) ||
		!sameOptionalUint64(cand.OwnerID, existingOwnID) ||
		!sameOptionalUint64(cand.TeamID, existingTeam) {
		return 0, false, false, nil
	}

	if existingSev == "p3" && targetSev == "p2" {
		if _, updErr := tx.ExecContext(ctx, `
			update incidents
			set severity = 'p2', version = version + 1, updated_at = utc_timestamp(6)
			where id = ?
		`, existingID); updErr != nil {
			return 0, false, false, fmt.Errorf("upgrade tls expiry incident %d to p2: %w", existingID, updErr)
		}
		metaJSON, _ := json.Marshal(map[string]any{
			"source":        "expiry_radar",
			"resourceId":    cand.ResourceID,
			"bucket":        bucket,
			"chainVerified": cand.ChainVerified,
		})
		// Keep timeline message strictly neutral without live mutable DisplayName (Astra P1-1).
		if _, tlErr := tx.ExecContext(ctx, `
			insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
			values (?, 'severity_upgraded', null, ?, ?, ?)
		`, existingID, "Production TLS certificate expired; upgraded severity p3 -> p2", string(metaJSON), nowUTC); tlErr != nil {
			return 0, false, false, fmt.Errorf("append tls upgrade timeline: %w", tlErr)
		}
		return existingID, true, true, nil
	}
	return existingID, false, true, nil
}
