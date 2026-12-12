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
	"github.com/fan/controlhub/internal/service"
)

// ListSweepCandidates loads all global expiring items within horizonDays for
// global admin expiry_radar_sweep background execution.
func (r *ExpiryRadarRepository) ListSweepCandidates(ctx context.Context, horizonDays int, now time.Time) ([]service.ExpirySweepCandidate, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	horizonEnd := nowUTC.Add(time.Duration(horizonDays) * 24 * time.Hour)
	out := make([]service.ExpirySweepCandidate, 0)

	// 1. Active resource TLS certificates (also include unverified prod certs even if > horizonDays).
	tlsRows, err := r.db.QueryContext(ctx, `
		select c.resource_id, coalesce(nullif(r.display_name, ''), r.name),
		       c.not_after, c.chain_verified,
		       r.environment_id, e.slug, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1)
		from resource_tls_certificates c
		join resources r on r.id = c.resource_id
		join environments e on e.id = r.environment_id
		where r.archived_at is null
		  and c.not_after is not null
		  and (c.not_after <= ? or (c.chain_verified = 0 and e.tier = 'production'))
		order by c.not_after asc, c.resource_id asc
		limit 500
	`, horizonEnd)
	if err != nil {
		return nil, fmt.Errorf("list sweep tls candidates: %w", err)
	}
	for tlsRows.Next() {
		var (
			resID    uint64
			disp     string
			notAfter time.Time
			verified int
			envID    uint64
			envSlug  string
			envTier  string
			ownerID  sql.Null[uint64]
			teamID   sql.Null[uint64]
		)
		if scanErr := tlsRows.Scan(&resID, &disp, &notAfter, &verified, &envID, &envSlug, &envTier, &ownerID, &teamID); scanErr != nil {
			tlsRows.Close()
			return nil, fmt.Errorf("scan sweep tls candidate: %w", scanErr)
		}
		resIDCopy := resID
		envIDCopy := envID
		out = append(out, service.ExpirySweepCandidate{
			ItemKind:        model.ExpiryItemKindTLSCert,
			ItemID:          resID,
			DisplayName:     disp,
			ExpiresAt:       notAfter.UTC(),
			ResourceID:      &resIDCopy,
			EnvironmentID:   &envIDCopy,
			EnvironmentSlug: envSlug,
			EnvironmentTier: envTier,
			OwnerID:         nullUint64ToPtr(ownerID),
			TeamID:          nullUint64ToPtr(teamID),
			ChainVerified:   verified != 0,
		})
	}
	if err := tlsRows.Err(); err != nil {
		tlsRows.Close()
		return nil, err
	}
	tlsRows.Close()

	// 2. Active non-revoked, non-owner-invalidated machine principal credentials.
	credRows, err := r.db.QueryContext(ctx, `
		select c.id, p.name, c.expires_at
		from machine_principal_credentials c
		join machine_principals p on p.id = c.machine_principal_id
		left join users u on u.id = p.owner_user_id
		where c.revoked_at is null
		  and c.expires_at >= ?
		  and c.expires_at <= ?
		  and (p.owner_user_id is null or (u.id is not null and u.is_active = 1 and u.authorization_version = p.owner_authorization_version))
		order by c.expires_at asc, c.id asc
		limit 500
	`, nowUTC.Add(-30*24*time.Hour), horizonEnd)
	if err != nil {
		return nil, fmt.Errorf("list sweep credential candidates: %w", err)
	}
	for credRows.Next() {
		var (
			credID    uint64
			pName     string
			expiresAt time.Time
		)
		if scanErr := credRows.Scan(&credID, &pName, &expiresAt); scanErr != nil {
			credRows.Close()
			return nil, fmt.Errorf("scan sweep credential candidate: %w", scanErr)
		}
		out = append(out, service.ExpirySweepCandidate{
			ItemKind:    model.ExpiryItemKindMachineCredential,
			ItemID:      credID,
			DisplayName: pName,
			ExpiresAt:   expiresAt.UTC(),
		})
	}
	if err := credRows.Err(); err != nil {
		credRows.Close()
		return nil, err
	}
	credRows.Close()

	// 3. Approved JIT query access grants within 24h window.
	grantRows, err := r.db.QueryContext(ctx, `
		select qar.id, coalesce(nullif(r.display_name, ''), r.name),
		       qar.expires_at, coalesce(qar.approved_duration_minutes, 60),
		       qar.target_resource_id, r.environment_id, e.slug, e.tier
		from query_access_requests qar
		join resources r on r.id = qar.target_resource_id
		join environments e on e.id = r.environment_id
		where qar.status = 'approved'
		  and qar.expires_at is not null
		  and qar.expires_at >= ?
		  and qar.expires_at <= ?
		  and r.archived_at is null
		order by qar.expires_at asc, qar.id asc
		limit 500
	`, nowUTC.Add(-24*time.Hour), horizonEnd)
	if err != nil {
		return nil, fmt.Errorf("list sweep query grant candidates: %w", err)
	}
	for grantRows.Next() {
		var (
			grantID     uint64
			disp        string
			expiresAt   time.Time
			durationMin int
			resID       uint64
			envID       uint64
			envSlug     string
			envTier     string
		)
		if scanErr := grantRows.Scan(&grantID, &disp, &expiresAt, &durationMin, &resID, &envID, &envSlug, &envTier); scanErr != nil {
			grantRows.Close()
			return nil, fmt.Errorf("scan sweep query grant candidate: %w", scanErr)
		}
		resIDCopy := resID
		envIDCopy := envID
		out = append(out, service.ExpirySweepCandidate{
			ItemKind:                model.ExpiryItemKindQueryAccessGrant,
			ItemID:                  grantID,
			DisplayName:             disp,
			ExpiresAt:               expiresAt.UTC(),
			ResourceID:              &resIDCopy,
			EnvironmentID:           &envIDCopy,
			EnvironmentSlug:         envSlug,
			EnvironmentTier:         envTier,
			ApprovedDurationMinutes: durationMin,
		})
	}
	if err := grantRows.Err(); err != nil {
		grantRows.Close()
		return nil, err
	}
	grantRows.Close()

	return out, nil
}

// DispatchExpiryAlertAndIncident atomically serializes production TLS incident
// dedupe (locking resource_tls_certificates FOR UPDATE to close MySQL's NULL
// unique-key hole per ADR-7) and writes deduplicated expiry_alert_dispatches +
// ops_event_outbox rows (ADR-6).
func (r *ExpiryRadarRepository) DispatchExpiryAlertAndIncident(
	ctx context.Context,
	cand service.ExpirySweepCandidate,
	bucket string,
	eventType string,
	shouldAlert bool,
	autoCreateProdTLSIncidents bool,
	now time.Time,
) (service.ExpiryAlertOutcome, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("begin expiry dispatch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := now.UTC().Truncate(time.Microsecond)
	targetExpiresUTC := cand.ExpiresAt.UTC().Truncate(time.Microsecond)
	var outcome service.ExpiryAlertOutcome
	var linkedIncidentID *uint64

	if autoCreateProdTLSIncidents && cand.ItemKind == model.ExpiryItemKindTLSCert &&
		cand.EnvironmentTier == model.EnvironmentTierProduction && cand.ResourceID != nil {
		incID, created, upgraded, err := upsertProdTLSExpiryIncidentTx(ctx, tx, cand, bucket, nowUTC)
		if err != nil {
			return service.ExpiryAlertOutcome{}, err
		}
		if incID > 0 {
			linkedIncidentID = &incID
		}
		outcome.IncidentCreated = created
		outcome.IncidentUpgraded = upgraded
	}

	if shouldAlert {
		var existingDispatchID uint64
		err := tx.QueryRowContext(ctx, `
			select id from expiry_alert_dispatches
			where item_kind = ? and item_id = ? and threshold_bucket = ? and target_expires_at = ?
			for update
		`, cand.ItemKind, cand.ItemID, bucket, targetExpiresUTC).Scan(&existingDispatchID)
		if errors.Is(err, sql.ErrNoRows) {
			_, insErr := tx.ExecContext(ctx, `
				insert into expiry_alert_dispatches (
					item_kind, item_id, threshold_bucket, target_expires_at, event_type, linked_incident_id, dispatched_at
				) values (?, ?, ?, ?, ?, ?, ?)
			`, cand.ItemKind, cand.ItemID, bucket, targetExpiresUTC, eventType, nullableUint64Ptr(linkedIncidentID), nowUTC)
			if insErr != nil {
				if !isMySQLDuplicateKey(insErr) {
					return service.ExpiryAlertOutcome{}, fmt.Errorf("insert expiry alert dispatch: %w", insErr)
				}
			} else {
				payloadJSON, pErr := outbox.MarshalSanitizedExpiryPayload(outbox.ExpiryPayloadInput{
					EventType:        eventType,
					OccurredAt:       nowUTC,
					TargetResourceID: cand.ResourceID,
					ItemKind:         cand.ItemKind,
					ItemID:           cand.ItemID,
					DisplayName:      cand.DisplayName,
					Bucket:           bucket,
					ExpiresAt:        targetExpiresUTC,
					DaysRemaining:    model.ExpiryDaysRemaining(targetExpiresUTC, nowUTC),
					EnvironmentSlug:  cand.EnvironmentSlug,
				})
				if pErr != nil {
					return service.ExpiryAlertOutcome{}, pErr
				}
				// Team routing (ADR-6): tls_cert routes to owning team + global webhooks;
				// machine_credential and query_access_grant route strictly to global webhooks (team_id=NULL).
				var outboxTeamID *uint64
				if cand.ItemKind == model.ExpiryItemKindTLSCert {
					outboxTeamID = cand.TeamID
				}
				dedupeKey := fmt.Sprintf("expiry:%s:%d:%s:%d", cand.ItemKind, cand.ItemID, bucket, targetExpiresUTC.UnixMicro())
				if oErr := insertOutboxEventWithTypeTx(ctx, tx, "expiry_radar", eventType, cand.ItemID, 1, dedupeKey, outboxTeamID, payloadJSON); oErr != nil {
					return service.ExpiryAlertOutcome{}, oErr
				}
				outcome.AlertDispatched = true
			}
		} else if err != nil {
			return service.ExpiryAlertOutcome{}, fmt.Errorf("check existing expiry dispatch: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("commit expiry dispatch tx: %w", err)
	}
	return outcome, nil
}

func upsertProdTLSExpiryIncidentTx(
	ctx context.Context,
	tx *sql.Tx,
	cand service.ExpirySweepCandidate,
	bucket string,
	nowUTC time.Time,
) (incidentID uint64, created bool, upgraded bool, err error) {
	resID := *cand.ResourceID
	// Lock the deterministic certificate row FIRST to serialize concurrent sweeps
	// and eliminate MySQL's UNIQUE KEY (NULL, open_group_key) race (ADR-7 / W1-P0-12).
	var lockedResID uint64
	if err := tx.QueryRowContext(ctx, `select resource_id from resource_tls_certificates where resource_id = ? for update`, resID).Scan(&lockedResID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, false, nil
		}
		return 0, false, false, fmt.Errorf("lock tls cert row for prod incident: %w", err)
	}

	groupKey := sha256.Sum256([]byte(fmt.Sprintf("controlhub:tls_expiry:%d", resID)))
	targetSev := "p3"
	if bucket == model.ExpiryBucketExpired {
		targetSev = "p2"
	}

	var (
		existingID  uint64
		existingKey string
		existingSev string
	)
	err = tx.QueryRowContext(ctx, `
		select id, incident_key, severity
		from incidents
		where integration_id is null
		  and status <> 'resolved'
		  and group_key_sha256 = ?
		order by id asc
		limit 1
		for update
	`, groupKey[:]).Scan(&existingID, &existingKey, &existingSev)
	if err == nil {
		if existingSev == "p3" && targetSev == "p2" {
			if _, updErr := tx.ExecContext(ctx, `
				update incidents
				set severity = 'p2', version = version + 1, updated_at = ?
				where id = ?
			`, nowUTC, existingID); updErr != nil {
				return 0, false, false, fmt.Errorf("upgrade tls expiry incident %d to p2: %w", existingID, updErr)
			}
			metaJSON, _ := json.Marshal(map[string]any{
				"source":        "expiry_radar",
				"resourceId":    resID,
				"bucket":        bucket,
				"chainVerified": cand.ChainVerified,
			})
			if _, tlErr := tx.ExecContext(ctx, `
				insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
				values (?, 'severity_upgraded', null, ?, ?, ?)
			`, existingID, fmt.Sprintf("Production TLS certificate expired for %s; upgraded severity p3 -> p2", cand.DisplayName), string(metaJSON), nowUTC); tlErr != nil {
				return 0, false, false, fmt.Errorf("append tls upgrade timeline: %w", tlErr)
			}
			return existingID, false, true, nil
		}
		return existingID, false, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, fmt.Errorf("lookup open tls expiry incident: %w", err)
	}

	var owningTeamSlug string
	if cand.TeamID != nil && *cand.TeamID > 0 {
		_ = tx.QueryRowContext(ctx, `select slug from teams where id = ? and archived_at is null`, *cand.TeamID).Scan(&owningTeamSlug)
	}

	title := model.CleanAlertText(fmt.Sprintf("Production TLS certificate %s: %s", bucket, cand.DisplayName), 200, false)
	if !cand.ChainVerified && bucket == model.ExpiryBucketHealthy {
		title = model.CleanAlertText(fmt.Sprintf("Production TLS certificate verification failed: %s", cand.DisplayName), 200, false)
	}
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
		return 0, false, false, fmt.Errorf("insert tls expiry incident: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return 0, false, false, err
	}
	incID := uint64(id64)
	incKey := fmt.Sprintf("INC-%06d", incID)
	if _, err := tx.ExecContext(ctx, `update incidents set incident_key = ? where id = ?`, incKey, incID); err != nil {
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

// PruneExpiryAlertDispatches deletes historical expiry_alert_dispatches rows
// whose target_expires_at is older than cutoff in bounded LIMIT 5000 batches (W1-P0-13).
func (r *ExpiryRadarRepository) PruneExpiryAlertDispatches(ctx context.Context, cutoff time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	for i := 0; i < 20; i++ {
		res, err := r.db.ExecContext(ctx, `
			delete from expiry_alert_dispatches
			where target_expires_at < ?
			order by target_expires_at asc, id asc
			limit 5000
		`, cutoffUTC)
		if err != nil {
			return fmt.Errorf("prune expiry alert dispatches: %w", err)
		}
		affected, _ := res.RowsAffected()
		if affected < 5000 {
			break
		}
	}
	return nil
}

var _ service.ExpiryRadarRepository = (*ExpiryRadarRepository)(nil)
