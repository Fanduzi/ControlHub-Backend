package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

type correlatedCIService struct {
	ID              uint64
	Name            string
	DisplayName     string
	EnvironmentID   uint64
	EnvironmentSlug string
	EnvironmentTier string
	OwnerID         uint64
}

// ProcessCIWebhookTx atomically correlates the inbound CI webhook to a unique
// active in-bounds service CI, records an idempotent service_deployments receipt
// with actor_ci_integration_id on terminal statuses, optionally advances an
// already-approved linked change_request strictly along ADR-8 guardrails (ZERO
// self-approval, ZERO freeze override), and optionally deduplicates a sanitized
// incident on failed production deployments.
func (r *CIIntegrationRepository) ProcessCIWebhookTx(
	ctx context.Context,
	rec model.CIIntegrationRecord,
	ev service.NormalizedCIEvent,
	now time.Time,
) (model.CIWebhookReceiptResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.CIWebhookReceiptResult{}, fmt.Errorf("begin ci webhook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `select now(6)`).Scan(&dbNow); err != nil {
		return model.CIWebhookReceiptResult{}, fmt.Errorf("read db now(6): %w", err)
	}
	dbNow = dbNow.UTC()
	nowUTC := now.UTC().Truncate(time.Microsecond)

	svc, err := correlateCIServiceTx(ctx, tx, rec, ev)
	if err != nil {
		return model.CIWebhookReceiptResult{}, err
	}

	result := model.CIWebhookReceiptResult{
		EventID:         ev.EventID,
		Provider:        rec.Provider,
		Status:          ev.Status,
		ServiceID:       svc.ID,
		ServiceName:     svc.DisplayName,
		EnvironmentID:   svc.EnvironmentID,
		EnvironmentTier: svc.EnvironmentTier,
	}

	// 1. Idempotent service_deployments receipt recording on terminal deployment states.
	if ev.Status == model.CIStatusCompleted || ev.Status == model.CIStatusFailed || ev.Status == model.CIStatusRolledBack {
		recorded, replayed, depErr := recordCIDeploymentReceiptTx(ctx, tx, rec, svc, ev, nowUTC)
		if depErr != nil {
			return model.CIWebhookReceiptResult{}, depErr
		}
		result.DeploymentRecorded = recorded
		result.DeploymentReplayed = replayed
	}

	// 2. Optional linked change_request lifecycle transition (ADR-8: ZERO self-approval, ZERO freeze override).
	if ev.ChangeID != nil || ev.ChangeKey != "" {
		chgID, chgKey, chgStatus, transitioned, chgErr := transitionLinkedChangeFromCITx(ctx, tx, rec, svc, ev, dbNow)
		if chgErr != nil {
			return model.CIWebhookReceiptResult{}, chgErr
		}
		result.ChangeID = &chgID
		result.ChangeKey = chgKey
		result.ChangeStatus = chgStatus
		result.ChangeTransitioned = transitioned
	}

	// 3. Optional deduplicated auto-incident on newly recorded failed production deployments ([W2-P0-6], P1-2).
	// Skip when DeploymentReplayed is true so idempotent retries never spam timeline notes or re-open resolved incidents.
	if result.DeploymentRecorded &&
		rec.AutoCreateIncidentOnFailure &&
		svc.EnvironmentTier == model.EnvironmentTierProduction &&
		(ev.Status == model.CIStatusFailed || ev.Status == model.CIStatusRolledBack) {
		createdInc, incKey, incErr := ensureFailedProdDeployIncidentTx(ctx, tx, rec, svc, ev, nowUTC)
		if incErr != nil {
			return model.CIWebhookReceiptResult{}, incErr
		}
		result.IncidentCreated = createdInc
		result.IncidentKey = incKey
	}

	if _, err := tx.ExecContext(ctx, `update ci_integrations set last_ingested_at = ? where id = ?`, nowUTC, rec.ID); err != nil {
		return model.CIWebhookReceiptResult{}, fmt.Errorf("touch ci integration last_ingested_at: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.CIWebhookReceiptResult{}, fmt.Errorf("commit ci webhook tx: %w", err)
	}
	return result, nil
}

func correlateCIServiceTx(ctx context.Context, tx *sql.Tx, rec model.CIIntegrationRecord, ev service.NormalizedCIEvent) (correlatedCIService, error) {
	// Resolve explicit environment hint if provided.
	var hintedEnvID *uint64
	if ev.EnvironmentID != nil {
		hintedEnvID = ev.EnvironmentID
	} else if ev.EnvironmentSlug != "" {
		var envID uint64
		err := tx.QueryRowContext(ctx, `
			select id from environments
			where lower(slug) = lower(?) or lower(name) = lower(?)
			order by id asc limit 1
		`, ev.EnvironmentSlug, ev.EnvironmentSlug).Scan(&envID)
		if errors.Is(err, sql.ErrNoRows) {
			return correlatedCIService{}, service.ErrCICorrelationFailed
		}
		if err != nil {
			return correlatedCIService{}, fmt.Errorf("lookup ci environment hint: %w", err)
		}
		hintedEnvID = &envID
	} else if rec.DefaultEnvironmentID != nil {
		hintedEnvID = rec.DefaultEnvironmentID
	} else if rec.AllowedEnvironmentID != nil {
		hintedEnvID = rec.AllowedEnvironmentID
	}

	const selectSvcCols = `
		select r.id, r.name, r.display_name, r.environment_id, e.slug, e.tier, r.owner_id
		from resources r
		join environments e on e.id = r.environment_id
	`
	var rows *sql.Rows
	var err error
	switch {
	case ev.ServiceID != nil:
		rows, err = tx.QueryContext(ctx, selectSvcCols+`
			where r.id = ? and r.resource_type = 'service' and r.archived_at is null
			for update of r
		`, *ev.ServiceID)
	case ev.ExternalSystem != "" && ev.ExternalValue != "":
		query := selectSvcCols + `
			join resource_external_identifiers ext on ext.resource_id = r.id
			where ext.system_name = ? and ext.external_id = ?
			  and r.resource_type = 'service' and r.archived_at is null
		`
		args := []any{ev.ExternalSystem, ev.ExternalValue}
		if hintedEnvID != nil {
			query += " and r.environment_id = ?"
			args = append(args, *hintedEnvID)
		}
		query += " limit 2 for update of r"
		rows, err = tx.QueryContext(ctx, query, args...)
	default:
		if hintedEnvID == nil {
			return correlatedCIService{}, service.ErrCICorrelationFailed
		}
		rows, err = tx.QueryContext(ctx, selectSvcCols+`
			where r.environment_id = ? and (r.name = ? or r.display_name = ?)
			  and r.resource_type = 'service' and r.archived_at is null
			limit 2
			for update of r
		`, *hintedEnvID, ev.ServiceName, ev.ServiceName)
	}
	if err != nil {
		return correlatedCIService{}, fmt.Errorf("correlate ci service: %w", err)
	}
	var matches []correlatedCIService
	for rows.Next() {
		var m correlatedCIService
		if scanErr := rows.Scan(&m.ID, &m.Name, &m.DisplayName, &m.EnvironmentID, &m.EnvironmentSlug, &m.EnvironmentTier, &m.OwnerID); scanErr != nil {
			_ = rows.Close()
			return correlatedCIService{}, scanErr
		}
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return correlatedCIService{}, err
	}
	_ = rows.Close()

	if len(matches) != 1 {
		return correlatedCIService{}, service.ErrCICorrelationFailed
	}
	svc := matches[0]

	// Hard boundary check: service MUST stay inside allowed_environment_id and match explicit payload environment.
	if rec.AllowedEnvironmentID != nil && svc.EnvironmentID != *rec.AllowedEnvironmentID {
		return correlatedCIService{}, service.ErrCICorrelationFailed
	}
	if ev.EnvironmentID != nil && svc.EnvironmentID != *ev.EnvironmentID {
		return correlatedCIService{}, service.ErrCICorrelationFailed
	}
	if ev.EnvironmentSlug != "" && hintedEnvID != nil && svc.EnvironmentID != *hintedEnvID {
		return correlatedCIService{}, service.ErrCICorrelationFailed
	}
	return svc, nil
}

func recordCIDeploymentReceiptTx(
	ctx context.Context,
	tx *sql.Tx,
	rec model.CIIntegrationRecord,
	svc correlatedCIService,
	ev service.NormalizedCIEvent,
	nowUTC time.Time,
) (recorded bool, replayed bool, err error) {
	checkReplay := func() (bool, error) {
		stored, scanErr := scanDeployment(tx.QueryRowContext(ctx, `select `+deploymentColumns+` from service_deployments where event_id = ?`, ev.EventID))
		if errors.Is(scanErr, sql.ErrNoRows) {
			return false, nil
		}
		if scanErr != nil {
			return false, scanErr
		}
		if stored.ServiceID != svc.ID || stored.EnvironmentID != svc.EnvironmentID ||
			!stored.DeployedAt.Equal(ev.DeployedAt) || stored.SourceURL != ev.SourceURL {
			return false, service.ErrDeploymentReceiptConflict
		}
		return true, nil
	}

	if isReplay, err := checkReplay(); err != nil {
		return false, false, err
	} else if isReplay {
		return false, true, nil
	}

	_, err = tx.ExecContext(ctx, `
		insert into service_deployments (
			`+deploymentColumns+`, actor_user_id, actor_machine_principal_id, actor_ci_integration_id, recorded_at
		) values (?, ?, ?, ?, ?, NULL, NULL, ?, ?)
	`, ev.EventID, svc.ID, svc.EnvironmentID, ev.DeployedAt, ev.SourceURL, rec.ID, nowUTC)
	if isDuplicateKey(err) {
		isReplay, rErr := checkReplay()
		if rErr != nil {
			return false, false, rErr
		}
		if isReplay {
			return false, true, nil
		}
	}
	if err != nil {
		return false, false, fmt.Errorf("insert ci service deployment: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "channel", Operation: model.AuditChangeAdd, After: "ci_webhook"},
		{Field: "ci.integrationId", Operation: model.AuditChangeAdd, After: rec.ID},
		{Field: "ci.provider", Operation: model.AuditChangeAdd, After: rec.Provider},
		{Field: "deployment.eventId", Operation: model.AuditChangeAdd, After: ev.EventID},
		{Field: "deployment.status", Operation: model.AuditChangeAdd, After: ev.Status},
		{Field: "deployment.environmentId", Operation: model.AuditChangeAdd, After: svc.EnvironmentID},
		{Field: "deployment.sourceUrl", Operation: model.AuditChangeAdd, After: ev.SourceURL},
	}
	targetID := svc.ID
	if err := insertOperationalAuditTx(ctx, tx, 0, &targetID, "service.deployment.ci_recorded", changes); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func transitionLinkedChangeFromCITx(
	ctx context.Context,
	tx *sql.Tx,
	rec model.CIIntegrationRecord,
	svc correlatedCIService,
	ev service.NormalizedCIEvent,
	dbNow time.Time,
) (changeID uint64, changeKey string, status string, transitioned bool, err error) {
	var (
		cur        model.ChangeRequest
		storedHash []byte
	)
	if ev.ChangeID != nil {
		cur, storedHash, err = scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ? for update of c`, *ev.ChangeID))
	} else {
		cur, storedHash, err = scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.change_key = ? for update of c`, ev.ChangeKey))
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", "", false, service.ErrChangeRequestNotFound
		}
		return 0, "", "", false, fmt.Errorf("lock linked change request for ci webhook: %w", err)
	}

	// ADR-8 Guardrail 1: exact (resource_id, scope_environment_id) match.
	if cur.ResourceID == nil || *cur.ResourceID != svc.ID || cur.ScopeEnvironmentID == nil || *cur.ScopeEnvironmentID != svc.EnvironmentID {
		return 0, "", "", false, service.ErrCIChangeScopeMismatch
	}
	// ADR-8 Guardrail 2: anti-TOCTOU spec digest integrity.
	if !verifyChangeSpecHash(cur, storedHash) {
		return 0, "", "", false, service.ErrChangeSpecChanged
	}

	targetStatus := model.ChangeStatusCompleted
	switch ev.Status {
	case model.CIStatusInProgress:
		targetStatus = model.ChangeStatusExecuting
	case model.CIStatusCompleted:
		targetStatus = model.ChangeStatusCompleted
	case model.CIStatusFailed:
		targetStatus = model.ChangeStatusFailed
	case model.CIStatusRolledBack:
		targetStatus = model.ChangeStatusRolledBack
	}

	// Idempotent replay: already at the exact target state.
	if cur.Status == targetStatus {
		return cur.ID, cur.ChangeKey, cur.Status, false, nil
	}

	// ADR-8 Guardrail 3: ZERO self-approval! Only already-approved (or executing for terminal) changes may advance.
	switch targetStatus {
	case model.ChangeStatusExecuting:
		if cur.Status != model.ChangeStatusApproved {
			return 0, "", "", false, service.ErrChangeInvalidTransition
		}
	default:
		if cur.Status != model.ChangeStatusApproved && cur.Status != model.ChangeStatusExecuting {
			return 0, "", "", false, service.ErrChangeInvalidTransition
		}
	}

	// ADR-8 Guardrail 4 & 5: when entering execution from approved, enforce non-nil unexpired approval AND zero active freezes under FOR SHARE (P2-2)!
	if cur.Status == model.ChangeStatusApproved {
		if cur.ApprovalExpiresAt == nil || !cur.ApprovalExpiresAt.UTC().After(dbNow) {
			return 0, "", "", false, service.ErrChangeApprovalExpired
		}
		freezes, fErr := listActiveChangeFreezesForShareTx(ctx, tx)
		if fErr != nil {
			return 0, "", "", false, fErr
		}
		if len(findBlockingChangeFreezes(freezes, cur.Scope())) > 0 {
			return 0, "", "", false, service.ErrChangeFreezeActive
		}
	}

	nextVersion := cur.Version + 1
	if targetStatus == model.ChangeStatusExecuting {
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'executing', started_at = ?, version = ?, updated_at = ?
			where id = ?
		`, dbNow, nextVersion, dbNow, cur.ID); err != nil {
			return 0, "", "", false, fmt.Errorf("ci start change request: %w", err)
		}
		changes := []model.AuditChange{
			{Field: "channel", Operation: model.AuditChangeAdd, After: "ci_webhook"},
			{Field: "ci.integrationId", Operation: model.AuditChangeAdd, After: rec.ID},
			{Field: "deployment.eventId", Operation: model.AuditChangeAdd, After: ev.EventID},
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusExecuting},
		}
		if err := insertOperationalAuditTx(ctx, tx, 0, cur.ResourceID, "change.started", changes); err != nil {
			return 0, "", "", false, err
		}
		payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeStarted,
			OccurredAt:       dbNow,
			TargetResourceID: cur.ResourceID,
			EntityType:       model.IMCallbackEntityChangeRequest,
			EntityID:         cur.ID,
			EntityKey:        cur.ChangeKey,
			Title:            cur.Title,
			Status:           model.ChangeStatusExecuting,
			RiskLevel:        cur.RiskLevel,
			ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
		})
		if err != nil {
			return 0, "", "", false, err
		}
		dedupeKey := fmt.Sprintf("change:%d:started:v%d", cur.ID, nextVersion)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeStarted, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
			return 0, "", "", false, err
		}
		return cur.ID, cur.ChangeKey, model.ChangeStatusExecuting, true, nil
	}

	outcomeSummary := fmt.Sprintf("CI %s deployment %s (%s)", rec.Provider, ev.Status, ev.EventID)
	startedAt := cur.StartedAt
	if startedAt == nil {
		ts := dbNow
		startedAt = &ts
	}
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = ?, started_at = coalesce(started_at, ?), completed_at = ?, outcome_summary = ?,
		    version = ?, updated_at = ?
		where id = ?
	`, targetStatus, *startedAt, dbNow, outcomeSummary, nextVersion, dbNow, cur.ID); err != nil {
		return 0, "", "", false, fmt.Errorf("ci complete change request: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "channel", Operation: model.AuditChangeAdd, After: "ci_webhook"},
		{Field: "ci.integrationId", Operation: model.AuditChangeAdd, After: rec.ID},
		{Field: "deployment.eventId", Operation: model.AuditChangeAdd, After: ev.EventID},
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: targetStatus},
	}
	if err := insertOperationalAuditTx(ctx, tx, 0, cur.ResourceID, "change.completed", changes); err != nil {
		return 0, "", "", false, err
	}
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeCompleted,
		OccurredAt:       dbNow,
		TargetResourceID: cur.ResourceID,
		EntityType:       model.IMCallbackEntityChangeRequest,
		EntityID:         cur.ID,
		EntityKey:        cur.ChangeKey,
		Title:            cur.Title,
		Status:           targetStatus,
		RiskLevel:        cur.RiskLevel,
		ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
	})
	if err != nil {
		return 0, "", "", false, err
	}
	dedupeKey := fmt.Sprintf("change:%d:completed:v%d", cur.ID, nextVersion)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
		return 0, "", "", false, err
	}
	return cur.ID, cur.ChangeKey, targetStatus, true, nil
}

// ensureFailedProdDeployIncidentTx deduplicates an automated incident for a
// failed production deployment strictly using sanitized metadata (zero raw CI logs).
func ensureFailedProdDeployIncidentTx(
	ctx context.Context,
	tx *sql.Tx,
	rec model.CIIntegrationRecord,
	svc correlatedCIService,
	ev service.NormalizedCIEvent,
	nowUTC time.Time,
) (created bool, incidentKey string, err error) {
	groupKey := sha256.Sum256([]byte(fmt.Sprintf("controlhub:ci_deploy_failure:%d:%d:%d", rec.ID, svc.ID, svc.EnvironmentID)))

	var existingID uint64
	var existingKey string
	err = tx.QueryRowContext(ctx, `
		select id, incident_key
		from incidents
		where integration_id is null
		  and status <> 'resolved'
		  and group_key_sha256 = ?
		order by id asc
		limit 1
		for update
	`, groupKey[:]).Scan(&existingID, &existingKey)
	if err == nil {
		metaJSON, _ := json.Marshal(map[string]any{
			"ciIntegrationId": rec.ID,
			"provider":        rec.Provider,
			"eventId":         ev.EventID,
			"status":          ev.Status,
		})
		if _, err := tx.ExecContext(ctx, `
			insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
			values (?, 'ci_deploy_failure', NULL, ?, ?, ?)
		`, existingID, fmt.Sprintf("Production deployment %s (%s)", ev.Status, ev.EventID), string(metaJSON), nowUTC); err != nil {
			return false, "", fmt.Errorf("append deduplicated ci incident timeline: %w", err)
		}
		return false, existingKey, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, "", fmt.Errorf("lookup open ci failure incident: %w", err)
	}

	var owningTeamID *uint64
	var owningTeamSlug string
	if rec.DefaultTeamID != nil {
		var slug string
		if sErr := tx.QueryRowContext(ctx, `select slug from teams where id = ? and archived_at is null`, *rec.DefaultTeamID).Scan(&slug); sErr == nil {
			owningTeamID = rec.DefaultTeamID
			owningTeamSlug = slug
		}
	}

	title := model.CleanAlertText("Production deployment "+ev.Status+": "+svc.DisplayName, 200, false)
	summary := model.CleanAlertText(fmt.Sprintf("Automated CI deployment %s via %s (event %s)", ev.Status, rec.Provider, ev.EventID), 500, false)
	tmpKey := newTempEntityKey("TMPINC")
	res, err := tx.ExecContext(ctx, `
		insert into incidents (
			incident_key, integration_id, title, summary, severity, status, source,
			group_key_sha256, resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			triggered_at, created_by_user_id, version, created_at, updated_at
		) values (?, NULL, ?, ?, 'p2', 'triggered', 'alert', ?, ?, ?, ?, ?, ?, NULL, 1, ?, ?)
	`, tmpKey, title, summary, groupKey[:], svc.ID, svc.EnvironmentID, svc.OwnerID, nullableUint64Ptr(owningTeamID), nowUTC, nowUTC, nowUTC)
	if err != nil {
		return false, "", fmt.Errorf("insert ci failure incident: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return false, "", err
	}
	incID := uint64(id64)
	incKey := fmt.Sprintf("INC-%06d", incID)
	if _, err := tx.ExecContext(ctx, `update incidents set incident_key = ? where id = ?`, incKey, incID); err != nil {
		return false, "", fmt.Errorf("assign ci incident key: %w", err)
	}

	metaJSON, _ := json.Marshal(map[string]any{
		"ciIntegrationId": rec.ID,
		"provider":        rec.Provider,
		"eventId":         ev.EventID,
		"status":          ev.Status,
	})
	if _, err := tx.ExecContext(ctx, `
		insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
		values (?, 'incident_triggered', NULL, ?, ?, ?)
	`, incID, summary, string(metaJSON), nowUTC); err != nil {
		return false, "", fmt.Errorf("insert ci incident timeline: %w", err)
	}

	resID := svc.ID
	payloadJSON, err := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentTriggered,
		OccurredAt:          nowUTC,
		IncidentID:          incID,
		IncidentKey:         incKey,
		Title:               strings.TrimSpace(title),
		Priority:            "p2",
		State:               model.IncidentStatusTriggered,
		StateVersion:        1,
		TeamSlug:            owningTeamSlug,
		EnvironmentSlug:     svc.EnvironmentSlug,
		ResourceID:          &resID,
		ResourceDisplayName: svc.DisplayName,
	})
	if err != nil {
		return false, "", err
	}
	dedupeKey := fmt.Sprintf("incident:%d:triggered:v1", incID)
	if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentTriggered, incID, 1, dedupeKey, owningTeamID, payloadJSON); err != nil {
		return false, "", err
	}
	return true, incKey, nil
}
