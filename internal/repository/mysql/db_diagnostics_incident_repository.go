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

// UpsertDBDiagAutoIncident creates a deduplicated internal incident for a
// measured critical database diagnostic signal when auto_incident_enabled = 1.
//
// Concurrency & deduplication guarantees:
//   - Locks db_diagnostic_targets FOR SHARE and re-verifies enabled=1,
//     auto_incident_enabled=1, and resource not archived before creating.
//   - Hashes "dbdiag:<resource_id>:<category>" into incidents.group_key_sha256
//     with integration_id IS NULL (internal source) so
//     incidents.open_internal_group_key enforces zero duplicate open incidents
//     across competing HA replicas.
func (r *DBDiagnosticsRepository) UpsertDBDiagAutoIncident(
	ctx context.Context,
	sig service.DBDiagIncidentSignal,
	now time.Time,
) (uint64, bool, error) {
	if sig.ResourceID == 0 || sig.Category == "" {
		return 0, false, nil
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC().Truncate(time.Microsecond)
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, false, fmt.Errorf("begin db diag auto incident tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		enabledInt, autoIncInt int
		targetGen, targetVer   uint64
		archivedAt             sql.NullTime
		resName                string
		envID                  uint64
		envSlug                string
		ownerID                sql.Null[uint64]
		teamID                 sql.Null[uint64]
	)
	whereClause := "where t.resource_id = ?"
	queryArgs := []any{sig.ResourceID}
	if scopeSQL, scopeArgs, applied := accessScopePredicate(ctx, "r"); applied {
		whereClause += " and (" + scopeSQL + ")"
		queryArgs = append(queryArgs, scopeArgs...)
	}
	err = tx.QueryRowContext(ctx, `
		select t.enabled, t.auto_incident_enabled, t.target_generation, t.version,
		       r.archived_at, r.name, r.environment_id, e.slug, r.owner_id,
		       (select tm.id from teams tm where tm.owner_id = r.owner_id and tm.archived_at is null order by tm.id asc limit 1)
		from db_diagnostic_targets t
		join resources r on r.id = t.resource_id
		join environments e on e.id = r.environment_id
		`+whereClause+`
		for share
	`, queryArgs...).Scan(&enabledInt, &autoIncInt, &targetGen, &targetVer, &archivedAt, &resName, &envID, &envSlug, &ownerID, &teamID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("lock db diagnostic target for auto incident: %w", err)
	}
	if enabledInt == 0 || autoIncInt == 0 || archivedAt.Valid {
		return 0, false, nil
	}
	if sig.ExpectedGeneration > 0 && targetGen != sig.ExpectedGeneration {
		return 0, false, nil
	}
	if sig.ExpectedTargetVersion > 0 && targetVer != sig.ExpectedTargetVersion {
		return 0, false, nil
	}

	groupKey := sha256.Sum256([]byte(fmt.Sprintf("dbdiag:%d:%s", sig.ResourceID, sig.Category)))

	// Check for an existing open internal incident for this exact group key.
	var existingID uint64
	lookupErr := tx.QueryRowContext(ctx, `
		select id
		from incidents
		where integration_id is null
		  and group_key_sha256 = ?
		  and status <> 'resolved'
		order by id desc
		limit 1
		for update
	`, groupKey[:]).Scan(&existingID)
	if lookupErr == nil {
		if cErr := tx.Commit(); cErr != nil {
			return 0, false, cErr
		}
		return existingID, false, nil
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("lookup existing db diag auto incident: %w", lookupErr)
	}

	ownerPtr := nullUint64ToPtr(ownerID)
	teamPtr := nullUint64ToPtr(teamID)
	var owningTeamSlug string
	if teamPtr != nil && *teamPtr > 0 {
		_ = tx.QueryRowContext(ctx, `select slug from teams where id = ? and archived_at is null`, *teamPtr).Scan(&owningTeamSlug)
	}

	sev := sig.Severity
	if sev != "p1" && sev != "p2" && sev != "p3" && sev != "p4" {
		sev = "p2"
	}
	title := model.CleanAlertText(fmt.Sprintf("Database diagnostics %s: %s", sig.Category, resName), 200, false)
	summary := model.CleanAlertText(sig.Summary, 500, false)
	if summary == "" {
		summary = model.CleanAlertText(fmt.Sprintf("Automated DB diagnostics sweep detected critical %s on %s", sig.Category, sig.Engine), 500, false)
	}

	var envIDPtr *uint64
	if envID > 0 {
		v := envID
		envIDPtr = &v
	}

	tmpKey := newTempEntityKey("TMPINC")
	res, err := tx.ExecContext(ctx, `
		insert into incidents (
			incident_key, integration_id, title, summary, severity, status, source,
			group_key_sha256, resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			triggered_at, created_by_user_id, version, created_at, updated_at
		) values (?, null, ?, ?, ?, 'triggered', 'alert', ?, ?, ?, ?, ?, ?, null, 1, ?, ?)
	`, tmpKey, title, summary, sev, groupKey[:], sig.ResourceID,
		nullableUint64Ptr(envIDPtr), nullableUint64Ptr(ownerPtr), nullableUint64Ptr(teamPtr),
		nowUTC, nowUTC, nowUTC)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			var dupID uint64
			if lErr := tx.QueryRowContext(ctx, `
				select id
				from incidents
				where integration_id is null
				  and group_key_sha256 = ?
				  and status <> 'resolved'
				order by id desc
				limit 1
			`, groupKey[:]).Scan(&dupID); lErr == nil {
				_ = tx.Rollback()
				return dupID, false, nil
			}
		}
		return 0, false, fmt.Errorf("insert db diag auto incident: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	incID := uint64(id64)
	incKey := fmt.Sprintf("INC-%06d", incID)
	if _, err := tx.ExecContext(ctx, `update incidents set incident_key = ?, updated_at = utc_timestamp(6) where id = ?`, incKey, incID); err != nil {
		return 0, false, fmt.Errorf("assign db diag incident key: %w", err)
	}

	if err := attachDefaultEscalationPolicyTx(ctx, tx, incID, teamPtr); err != nil {
		return 0, false, err
	}

	metaJSON, _ := json.Marshal(map[string]any{
		"source":     "db_diagnostics_sweep",
		"resourceId": sig.ResourceID,
		"engine":     sig.Engine,
		"category":   sig.Category,
	})
	if _, err := tx.ExecContext(ctx, `
		insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
		values (?, 'incident_triggered', null, ?, ?, ?)
	`, incID, summary, string(metaJSON), nowUTC); err != nil {
		return 0, false, fmt.Errorf("insert db diag incident timeline: %w", err)
	}

	resIDCopy := sig.ResourceID
	payloadJSON, err := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentTriggered,
		OccurredAt:          nowUTC,
		IncidentID:          incID,
		IncidentKey:         incKey,
		Title:               title,
		Priority:            sev,
		State:               model.IncidentStatusTriggered,
		StateVersion:        1,
		TeamSlug:            owningTeamSlug,
		EnvironmentSlug:     envSlug,
		ResourceID:          &resIDCopy,
		ResourceDisplayName: resName,
	})
	if err != nil {
		return 0, false, err
	}
	dedupeKey := fmt.Sprintf("incident:%d:v1:triggered", incID)
	if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentTriggered, incID, 1, dedupeKey, teamPtr, payloadJSON); err != nil {
		return 0, false, err
	}

	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit db diag auto incident tx: %w", err)
	}
	return incID, true, nil
}
