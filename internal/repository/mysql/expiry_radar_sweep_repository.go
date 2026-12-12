package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

const expirySweepCandidatePageSize = 500

func normalizeSweepHorizonDays(horizonDays int) int {
	if horizonDays <= 0 || horizonDays > model.MaxExpiryHorizonDays {
		return model.DefaultExpiryHorizonDays
	}
	return horizonDays
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// expiryOutboxAggregateID encodes an injective kind-tagged aggregate_id so:
//   - unrelated item kinds sharing a numeric ID never FIFO head-of-line block each other; and
//   - sequential threshold alerts (e.g. warning -> critical) for the SAME item preserve strict FIFO order.
func expiryOutboxAggregateID(itemKind string, itemID uint64) uint64 {
	var tag uint64
	switch itemKind {
	case model.ExpiryItemKindTLSCert:
		tag = 1
	case model.ExpiryItemKindMachineCredential:
		tag = 2
	case model.ExpiryItemKindQueryAccessGrant:
		tag = 3
	}
	return (tag << 56) | (itemID & 0x00ffffffffffffff)
}

// ListSweepCandidateIDs discovers pending expiring candidate IDs across TLS
// certificates, machine credentials, and approved query access grants using
// bounded keyset pagination (id > lastID ORDER BY id ASC LIMIT 500) while
// skipping rows whose current (bucket, expires_at) is already in
// expiry_alert_dispatches (preserving production TLS auto-incident eligibility),
// guaranteeing bounded forward progress across timeouts (Astra #6b).
func (r *ExpiryRadarRepository) ListSweepCandidateIDs(
	ctx context.Context,
	horizonDays int,
	autoCreateProdTLSIncidents bool,
	_ time.Time,
) ([]service.ExpirySweepCandidateRef, error) {
	horizonDays = normalizeSweepHorizonDays(horizonDays)
	nowUTC, err := queryDBUTCNowTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	horizonEnd := nowUTC.Add(time.Duration(horizonDays) * 24 * time.Hour)
	d1 := nowUTC.Add(24 * time.Hour)
	d7 := nowUTC.Add(7 * 24 * time.Hour)
	d14 := nowUTC.Add(14 * 24 * time.Hour)
	d30 := nowUTC.Add(30 * 24 * time.Hour)
	alertCeiling := minTime(horizonEnd, d30)
	prodIncCeiling := minTime(horizonEnd, d7)
	grantCeiling := minTime(horizonEnd, nowUTC.Add(time.Hour))
	out := make([]service.ExpirySweepCandidateRef, 0)

	// 1. Active TLS certificates needing a new threshold alert or a production TLS incident/upgrade.
	var lastTLSID uint64
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tlsQuery := `
			select c.resource_id
			from resource_tls_certificates c
			join resources r on r.id = c.resource_id
			join environments e on e.id = r.environment_id
			where r.archived_at is null
			  and c.not_after is not null
			  and (
			      (
			          c.not_after <= ?
			          and not exists (
			              select 1 from expiry_alert_dispatches d
			              where d.item_kind = 'tls_cert'
			                and d.item_id = c.resource_id
			                and d.target_expires_at = c.not_after
			                and d.threshold_bucket = (
			                    case
			                        when c.not_after <= ? then 'expired'
			                        when c.not_after <= ? then '1d'
			                        when c.not_after <= ? then '7d'
			                        when c.not_after <= ? then '14d'
			                        else '30d'
			                    end
			                )
			          )
			      )`
		tlsArgs := []any{
			formatMySQLUTC(alertCeiling),
			formatMySQLUTC(nowUTC),
			formatMySQLUTC(d1),
			formatMySQLUTC(d7),
			formatMySQLUTC(d14),
		}
		if autoCreateProdTLSIncidents {
			tlsQuery += `
			      or (
			          e.tier = 'production'
			          and (c.not_after <= ? or c.chain_verified = 0)
			          and not exists (
			              select 1 from incidents i
			              where i.open_internal_group_key = unhex(sha2(concat(
			                  'controlhub:tls_expiry:', c.resource_id,
			                  ':env:', coalesce(r.environment_id, 0),
			                  ':owner:', coalesce(r.owner_id, 0),
			                  ':team:', coalesce((
			                      select t.id from teams t
			                      where t.owner_id = r.owner_id and t.archived_at is null
			                      order by t.id asc limit 1
			                  ), 0)
			              ), 256))
			                and (c.not_after > ? or i.severity in ('p1','p2'))
			          )
			      )`
			tlsArgs = append(tlsArgs, formatMySQLUTC(prodIncCeiling), formatMySQLUTC(nowUTC))
		}
		tlsQuery += `
			  )
			  and c.resource_id > ?
			order by c.resource_id asc
			limit ?
		`
		tlsArgs = append(tlsArgs, lastTLSID, expirySweepCandidatePageSize)

		rows, err := r.db.QueryContext(ctx, tlsQuery, tlsArgs...)
		if err != nil {
			return nil, fmt.Errorf("list sweep tls candidate ids: %w", err)
		}
		count := 0
		for rows.Next() {
			var resID uint64
			if scanErr := rows.Scan(&resID); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan sweep tls candidate id: %w", scanErr)
			}
			out = append(out, service.ExpirySweepCandidateRef{
				ItemKind: model.ExpiryItemKindTLSCert,
				ItemID:   resID,
			})
			lastTLSID = resID
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if count < expirySweepCandidatePageSize {
			break
		}
	}

	// 2. Active non-revoked, non-owner-invalidated machine credentials pending alert dispatch.
	credWindowStart := nowUTC.Add(-30 * 24 * time.Hour)
	var lastCredID uint64
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rows, err := r.db.QueryContext(ctx, `
			select c.id
			from machine_principal_credentials c
			join machine_principals p on p.id = c.machine_principal_id
			left join users u on u.id = p.owner_user_id
			where c.revoked_at is null
			  and c.expires_at >= ?
			  and c.expires_at <= ?
			  and (p.owner_user_id is null or (u.id is not null and u.is_active = 1 and u.authorization_version = p.owner_authorization_version))
			  and not exists (
			      select 1 from expiry_alert_dispatches d
			      where d.item_kind = 'machine_credential'
			        and d.item_id = c.id
			        and d.target_expires_at = c.expires_at
			        and d.threshold_bucket = (
			            case
			                when c.expires_at <= ? then 'expired'
			                when c.expires_at <= ? then '1d'
			                when c.expires_at <= ? then '7d'
			                when c.expires_at <= ? then '14d'
			                else '30d'
			            end
			        )
			  )
			  and c.id > ?
			order by c.id asc
			limit ?
		`, formatMySQLUTC(credWindowStart), formatMySQLUTC(alertCeiling), formatMySQLUTC(nowUTC), formatMySQLUTC(d1), formatMySQLUTC(d7), formatMySQLUTC(d14), lastCredID, expirySweepCandidatePageSize)
		if err != nil {
			return nil, fmt.Errorf("list sweep credential candidate ids: %w", err)
		}
		count := 0
		for rows.Next() {
			var credID uint64
			if scanErr := rows.Scan(&credID); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan sweep credential candidate id: %w", scanErr)
			}
			out = append(out, service.ExpirySweepCandidateRef{
				ItemKind: model.ExpiryItemKindMachineCredential,
				ItemID:   credID,
			})
			lastCredID = credID
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if count < expirySweepCandidatePageSize {
			break
		}
	}

	// 3. Approved >=4h JIT query access grants entering the 1h warning window without a dispatch row.
	var lastGrantID uint64
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rows, err := r.db.QueryContext(ctx, `
			select qar.id
			from query_access_requests qar
			join resources r on r.id = qar.target_resource_id
			where qar.status = 'approved'
			  and qar.expires_at is not null
			  and qar.expires_at > ?
			  and qar.expires_at <= ?
			  and coalesce(qar.approved_duration_minutes, 60) >= 240
			  and r.archived_at is null
			  and not exists (
			      select 1 from expiry_alert_dispatches d
			      where d.item_kind = 'query_access_grant'
			        and d.item_id = qar.id
			        and d.threshold_bucket = 'expiring_1h'
			        and d.target_expires_at = qar.expires_at
			  )
			  and qar.id > ?
			order by qar.id asc
			limit ?
		`, formatMySQLUTC(nowUTC), formatMySQLUTC(grantCeiling), lastGrantID, expirySweepCandidatePageSize)
		if err != nil {
			return nil, fmt.Errorf("list sweep query grant candidate ids: %w", err)
		}
		count := 0
		for rows.Next() {
			var grantID uint64
			if scanErr := rows.Scan(&grantID); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan sweep query grant candidate id: %w", scanErr)
			}
			out = append(out, service.ExpirySweepCandidateRef{
				ItemKind: model.ExpiryItemKindQueryAccessGrant,
				ItemID:   grantID,
			})
			lastGrantID = grantID
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if count < expirySweepCandidatePageSize {
			break
		}
	}

	return out, nil
}

// ProcessSweepCandidate locks and re-reads the current authoritative row inside
// a short READ COMMITTED transaction, re-applies the configured horizonDays
// window against DB UTC_TIMESTAMP(6), and atomically persists deduplicated
// expiry_alert_dispatches, kind-tagged FIFO ops_event_outbox rows, and optional
// scoped production TLS auto-incidents (ADR-6, ADR-7, Astra #1/#3/#4/#15/#19).
func (r *ExpiryRadarRepository) ProcessSweepCandidate(
	ctx context.Context,
	ref service.ExpirySweepCandidateRef,
	horizonDays int,
	autoCreateProdTLSIncidents bool,
	_ time.Time,
) (service.ExpiryAlertOutcome, error) {
	horizonDays = normalizeSweepHorizonDays(horizonDays)
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("begin expiry sweep candidate tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return service.ExpiryAlertOutcome{}, err
	}
	horizonEnd := nowUTC.Add(time.Duration(horizonDays) * 24 * time.Hour)

	switch ref.ItemKind {
	case model.ExpiryItemKindTLSCert:
		return r.processTLSSweepCandidateTx(ctx, tx, ref.ItemID, horizonEnd, autoCreateProdTLSIncidents, nowUTC)
	case model.ExpiryItemKindMachineCredential:
		return r.processCredentialSweepCandidateTx(ctx, tx, ref.ItemID, horizonEnd, nowUTC)
	case model.ExpiryItemKindQueryAccessGrant:
		return r.processQueryGrantSweepCandidateTx(ctx, tx, ref.ItemID, horizonEnd, nowUTC)
	default:
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
}

func (r *ExpiryRadarRepository) processTLSSweepCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	resourceID uint64,
	horizonEnd time.Time,
	autoCreateProdTLSIncidents bool,
	nowUTC time.Time,
) (service.ExpiryAlertOutcome, error) {
	// Lock resource_tls_certificates FIRST for ALL TLS alert & incident paths (Astra #3).
	var (
		lockedResID uint64
		notAfter    sql.NullTime
		verifiedInt int
		archivedAt  sql.NullTime
		displayName string
		envID       uint64
		envSlug     string
		envTier     string
		ownerID     sql.Null[uint64]
		teamID      sql.Null[uint64]
	)
	err := tx.QueryRowContext(ctx, `
		select c.resource_id, c.not_after, c.chain_verified,
		       r.archived_at, coalesce(nullif(r.display_name, ''), r.name),
		       r.environment_id, e.slug, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1)
		from resource_tls_certificates c
		join resources r on r.id = c.resource_id
		join environments e on e.id = r.environment_id
		where c.resource_id = ?
		for update of c
	`, resourceID).Scan(
		&lockedResID, &notAfter, &verifiedInt,
		&archivedAt, &displayName,
		&envID, &envSlug, &envTier, &ownerID, &teamID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
	if err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("lock tls cert candidate %d: %w", resourceID, err)
	}
	if archivedAt.Valid || !notAfter.Valid {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}

	targetExpiresUTC := notAfter.Time.UTC().Truncate(time.Microsecond)
	chainVerified := verifiedInt != 0
	withinHorizon := !targetExpiresUTC.After(horizonEnd)
	unverifiedProd := envTier == model.EnvironmentTierProduction && !chainVerified
	if !withinHorizon && !unverifiedProd {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}

	bucket, eventType, shouldAlert := model.ClassifyExpiryBucket(model.ExpiryItemKindTLSCert, targetExpiresUTC, nowUTC, 0)
	if !withinHorizon {
		// Unverified production certs outside horizonDays still qualify for
		// auto-incident creation, but do not emit an out-of-horizon expiry alert.
		shouldAlert = false
	}
	needsProdIncident := autoCreateProdTLSIncidents &&
		envTier == model.EnvironmentTierProduction &&
		((withinHorizon && (bucket == model.ExpiryBucketExpired ||
			bucket == model.ExpiryBucket1d ||
			bucket == model.ExpiryBucket7d)) ||
			!chainVerified)

	if !shouldAlert && !needsProdIncident {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}

	var outcome service.ExpiryAlertOutcome
	var linkedIncidentID *uint64
	envIDCopy := envID
	resIDCopy := lockedResID
	ownerPtr := nullUint64ToPtr(ownerID)
	teamPtr := nullUint64ToPtr(teamID)

	if needsProdIncident {
		incID, created, upgraded, err := upsertProdTLSExpiryIncidentTx(ctx, tx, lockedProdTLSCandidate{
			ResourceID:      lockedResID,
			DisplayName:     displayName,
			ExpiresAt:       targetExpiresUTC,
			ChainVerified:   chainVerified,
			EnvironmentID:   &envIDCopy,
			EnvironmentSlug: envSlug,
			EnvironmentTier: envTier,
			OwnerID:         ownerPtr,
			TeamID:          teamPtr,
		}, bucket, nowUTC)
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
		dispatched, dedupeHit, err := enqueueExpiryAlertTx(ctx, tx, expiryAlertEnqueueInput{
			ItemKind:         model.ExpiryItemKindTLSCert,
			ItemID:           lockedResID,
			DisplayName:      displayName,
			Bucket:           bucket,
			EventType:        eventType,
			TargetExpiresUTC: targetExpiresUTC,
			TargetResourceID: &resIDCopy,
			EnvironmentSlug:  envSlug,
			OutboxTeamID:     teamPtr,
			LinkedIncidentID: linkedIncidentID,
			NowUTC:           nowUTC,
		})
		if err != nil {
			return service.ExpiryAlertOutcome{}, err
		}
		outcome.AlertDispatched = dispatched
		outcome.AlertDedupeHit = dedupeHit
		if dispatched {
			outcome.AlertBucket = bucket
		}
	}

	if err := tx.Commit(); err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("commit tls expiry dispatch tx: %w", err)
	}
	return outcome, nil
}

func (r *ExpiryRadarRepository) processCredentialSweepCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	credID uint64,
	horizonEnd time.Time,
	nowUTC time.Time,
) (service.ExpiryAlertOutcome, error) {
	var (
		expiresAt     time.Time
		revokedAt     sql.NullTime
		ownerUserID   sql.Null[uint64]
		ownerActive   sql.NullInt64
		ownerAuthVer  sql.NullInt64
		pOwnerAuthVer sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		select c.expires_at, c.revoked_at,
		       p.owner_user_id, u.is_active, u.authorization_version, p.owner_authorization_version
		from machine_principal_credentials c
		join machine_principals p on p.id = c.machine_principal_id
		left join users u on u.id = p.owner_user_id
		where c.id = ?
		for share of c
	`, credID).Scan(&expiresAt, &revokedAt, &ownerUserID, &ownerActive, &ownerAuthVer, &pOwnerAuthVer)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
	if err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("re-read machine credential candidate %d: %w", credID, err)
	}
	if revokedAt.Valid {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
	if ownerUserID.Valid && ownerUserID.V > 0 {
		if !ownerActive.Valid || ownerActive.Int64 != 1 || !ownerAuthVer.Valid || !pOwnerAuthVer.Valid || ownerAuthVer.Int64 != pOwnerAuthVer.Int64 {
			return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
		}
	}

	targetExpiresUTC := expiresAt.UTC().Truncate(time.Microsecond)
	if targetExpiresUTC.Before(nowUTC.Add(-30*24*time.Hour)) || targetExpiresUTC.After(horizonEnd) {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
	bucket, eventType, shouldAlert := model.ClassifyExpiryBucket(model.ExpiryItemKindMachineCredential, targetExpiresUTC, nowUTC, 0)
	if !shouldAlert {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}

	dispatched, dedupeHit, err := enqueueExpiryAlertTx(ctx, tx, expiryAlertEnqueueInput{
		ItemKind:         model.ExpiryItemKindMachineCredential,
		ItemID:           credID,
		DisplayName:      fmt.Sprintf("credential#%d", credID),
		Bucket:           bucket,
		EventType:        eventType,
		TargetExpiresUTC: targetExpiresUTC,
		OutboxTeamID:     nil, // strictly global webhooks only (ADR-6)
		NowUTC:           nowUTC,
	})
	if err != nil {
		return service.ExpiryAlertOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("commit credential expiry dispatch tx: %w", err)
	}
	outcome := service.ExpiryAlertOutcome{
		AlertDispatched: dispatched,
		AlertDedupeHit:  dedupeHit,
	}
	if dispatched {
		outcome.AlertBucket = bucket
	}
	return outcome, nil
}

func (r *ExpiryRadarRepository) processQueryGrantSweepCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	grantID uint64,
	horizonEnd time.Time,
	nowUTC time.Time,
) (service.ExpiryAlertOutcome, error) {
	var (
		status      string
		expiresAt   sql.NullTime
		durationMin int
		resID       uint64
		archivedAt  sql.NullTime
		displayName string
		envSlug     string
	)
	err := tx.QueryRowContext(ctx, `
		select qar.status, qar.expires_at, coalesce(qar.approved_duration_minutes, 60),
		       qar.target_resource_id, r.archived_at,
		       coalesce(nullif(r.display_name, ''), r.name), e.slug
		from query_access_requests qar
		join resources r on r.id = qar.target_resource_id
		join environments e on e.id = r.environment_id
		where qar.id = ?
		for share of qar
	`, grantID).Scan(&status, &expiresAt, &durationMin, &resID, &archivedAt, &displayName, &envSlug)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
	if err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("re-read query grant candidate %d: %w", grantID, err)
	}
	if status != "approved" || !expiresAt.Valid || archivedAt.Valid {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}

	targetExpiresUTC := expiresAt.Time.UTC().Truncate(time.Microsecond)
	if !targetExpiresUTC.After(nowUTC) || targetExpiresUTC.After(horizonEnd) {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}
	bucket, eventType, shouldAlert := model.ClassifyExpiryBucket(model.ExpiryItemKindQueryAccessGrant, targetExpiresUTC, nowUTC, durationMin)
	if !shouldAlert {
		return service.ExpiryAlertOutcome{StaleSkipped: true}, nil
	}

	resIDCopy := resID
	dispatched, dedupeHit, err := enqueueExpiryAlertTx(ctx, tx, expiryAlertEnqueueInput{
		ItemKind:         model.ExpiryItemKindQueryAccessGrant,
		ItemID:           grantID,
		DisplayName:      displayName,
		Bucket:           bucket,
		EventType:        eventType,
		TargetExpiresUTC: targetExpiresUTC,
		TargetResourceID: &resIDCopy,
		EnvironmentSlug:  envSlug,
		OutboxTeamID:     nil, // strictly global webhooks only (ADR-6)
		NowUTC:           nowUTC,
	})
	if err != nil {
		return service.ExpiryAlertOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return service.ExpiryAlertOutcome{}, fmt.Errorf("commit query grant expiry dispatch tx: %w", err)
	}
	outcome := service.ExpiryAlertOutcome{
		AlertDispatched: dispatched,
		AlertDedupeHit:  dedupeHit,
	}
	if dispatched {
		outcome.AlertBucket = bucket
	}
	return outcome, nil
}

type expiryAlertEnqueueInput struct {
	ItemKind         string
	ItemID           uint64
	DisplayName      string
	Bucket           string
	EventType        string
	TargetExpiresUTC time.Time
	TargetResourceID *uint64
	EnvironmentSlug  string
	OutboxTeamID     *uint64
	LinkedIncidentID *uint64
	NowUTC           time.Time
}

func enqueueExpiryAlertTx(ctx context.Context, tx *sql.Tx, in expiryAlertEnqueueInput) (dispatched bool, dedupeHit bool, err error) {
	var existingDispatchID uint64
	err = tx.QueryRowContext(ctx, `
		select id from expiry_alert_dispatches
		where item_kind = ? and item_id = ? and threshold_bucket = ? and target_expires_at = ?
		for update
	`, in.ItemKind, in.ItemID, in.Bucket, in.TargetExpiresUTC).Scan(&existingDispatchID)
	if err == nil {
		return false, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, false, fmt.Errorf("check existing expiry dispatch: %w", err)
	}

	_, insErr := tx.ExecContext(ctx, `
		insert into expiry_alert_dispatches (
			item_kind, item_id, threshold_bucket, target_expires_at, event_type, linked_incident_id, dispatched_at
		) values (?, ?, ?, ?, ?, ?, ?)
	`, in.ItemKind, in.ItemID, in.Bucket, in.TargetExpiresUTC, in.EventType, nullableUint64Ptr(in.LinkedIncidentID), in.NowUTC)
	if insErr != nil {
		if isMySQLDuplicateKey(insErr) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("insert expiry alert dispatch: %w", insErr)
	}

	dedupeKey := fmt.Sprintf("expiry:%s:%d:%s:%d", in.ItemKind, in.ItemID, in.Bucket, in.TargetExpiresUTC.UnixMicro())
	// Check whether ops_event_outbox already holds this dedupe_key (e.g. after 180d
	// ledger pruning of an expired certificate, Astra #19) so we accurately report
	// a dedupe hit rather than inflating AlertsDispatched.
	var existingOutboxID uint64
	obErr := tx.QueryRowContext(ctx, `select id from ops_event_outbox where dedupe_key = ? limit 1`, dedupeKey).Scan(&existingOutboxID)
	if obErr == nil {
		return false, true, nil
	}
	if !errors.Is(obErr, sql.ErrNoRows) {
		return false, false, fmt.Errorf("check existing expiry outbox dedupe key: %w", obErr)
	}

	payloadJSON, pErr := outbox.MarshalSanitizedExpiryPayload(outbox.ExpiryPayloadInput{
		EventType:        in.EventType,
		OccurredAt:       in.NowUTC,
		TargetResourceID: in.TargetResourceID,
		ItemKind:         in.ItemKind,
		ItemID:           in.ItemID,
		DisplayName:      in.DisplayName,
		Bucket:           in.Bucket,
		ExpiresAt:        in.TargetExpiresUTC,
		DaysRemaining:    model.ExpiryDaysRemaining(in.TargetExpiresUTC, in.NowUTC),
		EnvironmentSlug:  in.EnvironmentSlug,
	})
	if pErr != nil {
		return false, false, pErr
	}
	// Use an injective kind-tagged aggregate_id so unrelated kinds sharing numeric
	// IDs never head-of-line block each other while sequential alerts for the same
	// item preserve strict FIFO order (Astra #15).
	aggID := expiryOutboxAggregateID(in.ItemKind, in.ItemID)
	if oErr := insertOutboxEventWithTypeTx(ctx, tx, "expiry_radar", in.EventType, aggID, 1, dedupeKey, in.OutboxTeamID, payloadJSON); oErr != nil {
		return false, false, oErr
	}
	return true, false, nil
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
