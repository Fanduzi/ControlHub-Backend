package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ExpiryRadarRepository powers scope-isolated GET /ops/expiry-radar queries,
// global expiry_radar_sweep candidate loading, idempotent alert dispatch
// deduplication, serialized production TLS auto-incidents, and 180d pruning.
type ExpiryRadarRepository struct {
	db *sql.DB
}

// NewExpiryRadarRepository constructs a MySQL-backed ExpiryRadarRepository.
func NewExpiryRadarRepository(db *sql.DB) *ExpiryRadarRepository {
	return &ExpiryRadarRepository{db: db}
}

// ListVisibleExpiryItems loads expiring TLS certs, machine credentials, and
// approved query access grants strictly isolated to actor and live AccessScope (ADR-6).
func (r *ExpiryRadarRepository) ListVisibleExpiryItems(
	ctx context.Context,
	actor service.AuthenticatedUser,
	q model.ExpiryRadarListQuery,
	now time.Time,
) ([]model.ExpiryRadarItem, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	horizonEnd := nowUTC.Add(time.Duration(q.HorizonDays) * 24 * time.Hour)
	out := make([]model.ExpiryRadarItem, 0)

	if q.ItemKind == "" || q.ItemKind == model.ExpiryItemKindTLSCert {
		tlsItems, err := r.listVisibleTLSCertItems(ctx, q.EnvironmentID, horizonEnd, nowUTC)
		if err != nil {
			return nil, err
		}
		out = append(out, tlsItems...)
	}

	// Machine credentials are workspace/user scoped (not environment-bound), so skip
	// them cleanly when an explicit environmentId filter is requested.
	if (q.ItemKind == "" || q.ItemKind == model.ExpiryItemKindMachineCredential) && q.EnvironmentID == nil {
		credItems, err := r.listVisibleMachineCredentialItems(ctx, actor, horizonEnd, nowUTC)
		if err != nil {
			return nil, err
		}
		out = append(out, credItems...)
	}

	if q.ItemKind == "" || q.ItemKind == model.ExpiryItemKindQueryAccessGrant {
		grantItems, err := r.listVisibleQueryAccessGrantItems(ctx, actor, q.EnvironmentID, horizonEnd, nowUTC)
		if err != nil {
			return nil, err
		}
		out = append(out, grantItems...)
	}

	return out, nil
}

func (r *ExpiryRadarRepository) listVisibleTLSCertItems(
	ctx context.Context,
	envID *uint64,
	horizonEnd, nowUTC time.Time,
) ([]model.ExpiryRadarItem, error) {
	conds := []string{
		"r.archived_at is null",
		"c.not_after is not null",
		"c.not_after <= ?",
	}
	args := []any{horizonEnd}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		conds = append(conds, "("+pred+")")
		args = append(args, predArgs...)
	}
	if envID != nil {
		conds = append(conds, "r.environment_id = ?")
		args = append(args, *envID)
	}

	rows, err := r.db.QueryContext(ctx, `
		select c.resource_id, r.display_name, r.name, r.resource_type,
		       r.environment_id, e.slug, e.tier, o.name,
		       c.target_host, c.port, c.server_name, c.subject_cn, c.issuer_cn,
		       c.serial_hex, c.fingerprint_sha256, c.tls_version,
		       c.not_before, c.not_after, c.chain_verified, c.scan_status, c.last_error, c.scanned_at
		from resource_tls_certificates c
		join resources r on r.id = c.resource_id
		join environments e on e.id = r.environment_id
		left join owners o on o.id = r.owner_id
		where `+strings.Join(conds, " and ")+`
		order by c.not_after asc, c.resource_id asc
		limit 500
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list expiry radar tls certs: %w", err)
	}
	defer rows.Close()

	var items []model.ExpiryRadarItem
	for rows.Next() {
		var (
			resID       uint64
			displayName string
			resName     string
			resTypeRaw  string
			eID         uint64
			envSlug     string
			envTier     string
			ownerName   sql.NullString
			targetHost  string
			port        int
			serverName  string
			subjectCN   string
			issuerCN    string
			serialHex   string
			fpSHA256    string
			tlsVersion  string
			notBefore   sql.NullTime
			notAfter    time.Time
			chainVerInt int
			scanStatus  string
			lastErr     sql.NullString
			scannedAt   time.Time
		)
		if err := rows.Scan(
			&resID, &displayName, &resName, &resTypeRaw,
			&eID, &envSlug, &envTier, &ownerName,
			&targetHost, &port, &serverName, &subjectCN, &issuerCN,
			&serialHex, &fpSHA256, &tlsVersion,
			&notBefore, &notAfter, &chainVerInt, &scanStatus, &lastErr, &scannedAt,
		); err != nil {
			return nil, fmt.Errorf("scan expiry radar tls cert: %w", err)
		}
		if strings.TrimSpace(displayName) == "" {
			displayName = resName
		}
		notAfterUTC := notAfter.UTC()
		bucket, _, _ := model.ClassifyExpiryBucket(model.ExpiryItemKindTLSCert, notAfterUTC, nowUTC, 0)
		rt := model.ResourceType(resTypeRaw)
		resIDCopy := resID
		eIDCopy := eID
		envSlugCopy := envSlug
		envTierCopy := envTier
		var ownerPtr *string
		if ownerName.Valid && ownerName.String != "" {
			v := ownerName.String
			ownerPtr = &v
		}
		var notBeforePtr *time.Time
		if notBefore.Valid {
			t := notBefore.Time.UTC()
			notBeforePtr = &t
		}
		var lastErrPtr *string
		if lastErr.Valid && lastErr.String != "" {
			v := lastErr.String
			lastErrPtr = &v
		}

		items = append(items, model.ExpiryRadarItem{
			ItemKind:        model.ExpiryItemKindTLSCert,
			ItemID:          resID,
			DisplayName:     displayName,
			ResourceID:      &resIDCopy,
			ResourceType:    &rt,
			EnvironmentID:   &eIDCopy,
			EnvironmentSlug: &envSlugCopy,
			EnvironmentTier: &envTierCopy,
			OwnerName:       ownerPtr,
			Bucket:          bucket,
			ExpiresAt:       notAfterUTC,
			DaysRemaining:   model.ExpiryDaysRemaining(notAfterUTC, nowUTC),
			HoursRemaining:  model.ExpiryHoursRemaining(notAfterUTC, nowUTC),
			TLS: &model.ExpiryRadarTLSMetadata{
				TargetHost:        targetHost,
				Port:              port,
				ServerName:        serverName,
				SubjectCN:         subjectCN,
				IssuerCN:          issuerCN,
				SerialHex:         serialHex,
				FingerprintSHA256: fpSHA256,
				TLSVersion:        tlsVersion,
				NotBefore:         notBeforePtr,
				ChainVerified:     chainVerInt != 0,
				ScanStatus:        scanStatus,
				LastError:         lastErrPtr,
				ScannedAt:         scannedAt.UTC(),
			},
		})
	}
	return items, rows.Err()
}

func (r *ExpiryRadarRepository) listVisibleMachineCredentialItems(
	ctx context.Context,
	actor service.AuthenticatedUser,
	horizonEnd, nowUTC time.Time,
) ([]model.ExpiryRadarItem, error) {
	windowStart := nowUTC.Add(-30 * 24 * time.Hour)
	conds := []string{
		"c.revoked_at is null",
		"c.expires_at >= ?",
		"c.expires_at <= ?",
		"(p.owner_user_id is null or (u.id is not null and u.is_active = 1 and u.authorization_version = p.owner_authorization_version))",
	}
	args := []any{windowStart, horizonEnd}
	if actor.Role != "admin" {
		// Non-admins strictly see ONLY their own active personal tokens (ADR-6).
		conds = append(conds, "p.owner_user_id = ?")
		args = append(args, actor.ID)
	}

	// Strictly NEVER select lookup_id, secret_hash, or owner emails.
	rows, err := r.db.QueryContext(ctx, `
		select c.id, p.id, p.name, p.owner_user_id, c.scopes, c.expires_at, c.last_used_at
		from machine_principal_credentials c
		join machine_principals p on p.id = c.machine_principal_id
		left join users u on u.id = p.owner_user_id
		where `+strings.Join(conds, " and ")+`
		order by c.expires_at asc, c.id asc
		limit 500
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list expiry radar machine credentials: %w", err)
	}
	defer rows.Close()

	var items []model.ExpiryRadarItem
	for rows.Next() {
		var (
			credID        uint64
			principalID   uint64
			principalName string
			ownerUserID   sql.Null[uint64]
			scopesRaw     []byte
			expiresAt     time.Time
			lastUsedAt    sql.NullTime
		)
		if err := rows.Scan(&credID, &principalID, &principalName, &ownerUserID, &scopesRaw, &expiresAt, &lastUsedAt); err != nil {
			return nil, fmt.Errorf("scan expiry radar machine credential: %w", err)
		}
		var scopes []string
		_ = json.Unmarshal(scopesRaw, &scopes)
		if scopes == nil {
			scopes = []string{}
		}
		kind := "service"
		if ownerUserID.Valid && ownerUserID.V > 0 {
			kind = "personal"
		}
		expiresUTC := expiresAt.UTC()
		bucket, _, _ := model.ClassifyExpiryBucket(model.ExpiryItemKindMachineCredential, expiresUTC, nowUTC, 0)
		var lastUsedPtr *time.Time
		if lastUsedAt.Valid {
			t := lastUsedAt.Time.UTC()
			lastUsedPtr = &t
		}
		items = append(items, model.ExpiryRadarItem{
			ItemKind:       model.ExpiryItemKindMachineCredential,
			ItemID:         credID,
			DisplayName:    principalName,
			Bucket:         bucket,
			ExpiresAt:      expiresUTC,
			DaysRemaining:  model.ExpiryDaysRemaining(expiresUTC, nowUTC),
			HoursRemaining: model.ExpiryHoursRemaining(expiresUTC, nowUTC),
			Credential: &model.ExpiryRadarCredentialMetadata{
				PrincipalID:   principalID,
				PrincipalName: principalName,
				PrincipalKind: kind,
				Scopes:        scopes,
				LastUsedAt:    lastUsedPtr,
			},
		})
	}
	return items, rows.Err()
}

func (r *ExpiryRadarRepository) listVisibleQueryAccessGrantItems(
	ctx context.Context,
	actor service.AuthenticatedUser,
	envID *uint64,
	horizonEnd, nowUTC time.Time,
) ([]model.ExpiryRadarItem, error) {
	windowStart := nowUTC.Add(-24 * time.Hour)
	conds := []string{
		"qar.status = 'approved'",
		"qar.expires_at is not null",
		"qar.expires_at >= ?",
		"qar.expires_at <= ?",
		"r.archived_at is null",
	}
	args := []any{windowStart, horizonEnd}
	if actor.Role != "admin" {
		conds = append(conds, "qar.requester_user_id = ?")
		args = append(args, actor.ID)
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			conds = append(conds, "("+pred+")")
			args = append(args, predArgs...)
		}
	}
	if envID != nil {
		conds = append(conds, "r.environment_id = ?")
		args = append(args, *envID)
	}

	rows, err := r.db.QueryContext(ctx, `
		select qar.id, qar.kind, qar.database_name, coalesce(qar.approved_duration_minutes, 60),
		       qar.expires_at, qar.target_resource_id,
		       r.display_name, r.name, r.resource_type,
		       r.environment_id, e.slug, e.tier, o.name
		from query_access_requests qar
		join resources r on r.id = qar.target_resource_id
		join environments e on e.id = r.environment_id
		left join owners o on o.id = r.owner_id
		where `+strings.Join(conds, " and ")+`
		order by qar.expires_at asc, qar.id asc
		limit 500
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list expiry radar query access grants: %w", err)
	}
	defer rows.Close()

	var items []model.ExpiryRadarItem
	for rows.Next() {
		var (
			grantID     uint64
			grantKind   string
			dbName      string
			durationMin int
			expiresAt   time.Time
			resID       uint64
			displayName string
			resName     string
			resTypeRaw  string
			eID         uint64
			envSlug     string
			envTier     string
			ownerName   sql.NullString
		)
		if err := rows.Scan(
			&grantID, &grantKind, &dbName, &durationMin,
			&expiresAt, &resID,
			&displayName, &resName, &resTypeRaw,
			&eID, &envSlug, &envTier, &ownerName,
		); err != nil {
			return nil, fmt.Errorf("scan expiry radar query access grant: %w", err)
		}
		if strings.TrimSpace(displayName) == "" {
			displayName = resName
		}
		expiresUTC := expiresAt.UTC()
		bucket, _, _ := model.ClassifyExpiryBucket(model.ExpiryItemKindQueryAccessGrant, expiresUTC, nowUTC, durationMin)
		rt := model.ResourceType(resTypeRaw)
		resIDCopy := resID
		eIDCopy := eID
		envSlugCopy := envSlug
		envTierCopy := envTier
		var ownerPtr *string
		if ownerName.Valid && ownerName.String != "" {
			v := ownerName.String
			ownerPtr = &v
		}
		items = append(items, model.ExpiryRadarItem{
			ItemKind:        model.ExpiryItemKindQueryAccessGrant,
			ItemID:          grantID,
			DisplayName:     displayName,
			ResourceID:      &resIDCopy,
			ResourceType:    &rt,
			EnvironmentID:   &eIDCopy,
			EnvironmentSlug: &envSlugCopy,
			EnvironmentTier: &envTierCopy,
			OwnerName:       ownerPtr,
			Bucket:          bucket,
			ExpiresAt:       expiresUTC,
			DaysRemaining:   model.ExpiryDaysRemaining(expiresUTC, nowUTC),
			HoursRemaining:  model.ExpiryHoursRemaining(expiresUTC, nowUTC),
			QueryGrant: &model.ExpiryRadarQueryGrantMetadata{
				GrantKind:               grantKind,
				DatabaseName:            dbName,
				ApprovedDurationMinutes: durationMin,
			},
		})
	}
	return items, rows.Err()
}
