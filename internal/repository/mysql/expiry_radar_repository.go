package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ExpiryRadarRepository powers scope-isolated GET /ops/expiry-radar queries,
// keyset-paginated expiry_radar_sweep candidate discovery, fresh-lock per-item
// alert dispatch deduplication, serialized production TLS auto-incidents, and
// 180d ledger pruning.
type ExpiryRadarRepository struct {
	db *sql.DB
}

// NewExpiryRadarRepository constructs a MySQL-backed ExpiryRadarRepository.
func NewExpiryRadarRepository(db *sql.DB) *ExpiryRadarRepository {
	return &ExpiryRadarRepository{db: db}
}

type kindSummaryCounts struct {
	total    int
	expired  int
	critical int
	warning  int
	healthy  int
}

// ListVisibleExpiryPage computes exact SQL-aggregated scope-honest summary
// counts and globally urgency-ordered pagination across visible TLS certs,
// machine credentials, and approved query access grants without dropping items
// behind an early prefix LIMIT (ADR-6 / Astra P1-6).
func (r *ExpiryRadarRepository) ListVisibleExpiryPage(
	ctx context.Context,
	actor service.AuthenticatedUser,
	q model.ExpiryRadarListQuery,
	_ time.Time,
) (service.ExpiryRadarPageResult, error) {
	nowUTC, err := queryDBUTCNowTx(ctx, r.db)
	if err != nil {
		return service.ExpiryRadarPageResult{}, err
	}
	horizonEnd := nowUTC.Add(time.Duration(q.HorizonDays) * 24 * time.Hour)
	need := (q.Page-1)*q.PageSize + q.PageSize

	var (
		summary model.ExpiryRadarSummary
		merged  []model.ExpiryRadarItem
	)

	if q.ItemKind == "" || q.ItemKind == model.ExpiryItemKindTLSCert {
		counts, items, err := r.queryVisibleTLSCerts(ctx, q.EnvironmentID, q.Bucket, horizonEnd, nowUTC, need)
		if err != nil {
			return service.ExpiryRadarPageResult{}, err
		}
		summary.Total += counts.total
		summary.Expired += counts.expired
		summary.Critical += counts.critical
		summary.Warning += counts.warning
		summary.Healthy += counts.healthy
		summary.TLSCerts += counts.total
		merged = append(merged, items...)
	}

	// Machine credentials are workspace/user scoped (not environment-bound), so skip
	// them cleanly when an explicit environmentId filter is requested.
	if (q.ItemKind == "" || q.ItemKind == model.ExpiryItemKindMachineCredential) && q.EnvironmentID == nil {
		counts, items, err := r.queryVisibleMachineCredentials(ctx, actor, q.Bucket, horizonEnd, nowUTC, need)
		if err != nil {
			return service.ExpiryRadarPageResult{}, err
		}
		summary.Total += counts.total
		summary.Expired += counts.expired
		summary.Critical += counts.critical
		summary.Warning += counts.warning
		summary.Healthy += counts.healthy
		summary.MachineCredentials += counts.total
		merged = append(merged, items...)
	}

	if q.ItemKind == "" || q.ItemKind == model.ExpiryItemKindQueryAccessGrant {
		counts, items, err := r.queryVisibleQueryAccessGrants(ctx, actor, q.EnvironmentID, q.Bucket, horizonEnd, nowUTC, need)
		if err != nil {
			return service.ExpiryRadarPageResult{}, err
		}
		summary.Total += counts.total
		summary.Expired += counts.expired
		summary.Critical += counts.critical
		summary.Warning += counts.warning
		summary.Healthy += counts.healthy
		summary.QueryAccessGrants += counts.total
		merged = append(merged, items...)
	}

	sort.Slice(merged, func(i, j int) bool {
		ri := model.ExpiryBucketRank(merged[i].Bucket)
		rj := model.ExpiryBucketRank(merged[j].Bucket)
		if ri != rj {
			return ri < rj
		}
		if !merged[i].ExpiresAt.Equal(merged[j].ExpiresAt) {
			return merged[i].ExpiresAt.Before(merged[j].ExpiresAt)
		}
		if merged[i].ItemKind != merged[j].ItemKind {
			return merged[i].ItemKind < merged[j].ItemKind
		}
		return merged[i].ItemID < merged[j].ItemID
	})

	start := (q.Page - 1) * q.PageSize
	if start >= len(merged) {
		return service.ExpiryRadarPageResult{
			Summary: summary,
			Items:   []model.ExpiryRadarItem{},
			Total:   summary.Total,
		}, nil
	}
	end := start + q.PageSize
	if end > len(merged) {
		end = len(merged)
	}
	return service.ExpiryRadarPageResult{
		Summary: summary,
		Items:   merged[start:end],
		Total:   summary.Total,
	}, nil
}

func appendStandardBucketFilter(col, bucket string, nowUTC time.Time, conds []string, args []any) ([]string, []any, bool) {
	if bucket == "" {
		return conds, args, true
	}
	switch bucket {
	case model.ExpiryBucketExpired:
		return append(conds, col+" <= ?"), append(args, nowUTC), true
	case model.ExpiryBucket1d:
		return append(conds, col+" > ?", col+" <= ?"), append(args, nowUTC, nowUTC.Add(24*time.Hour)), true
	case model.ExpiryBucket7d:
		return append(conds, col+" > ?", col+" <= ?"), append(args, nowUTC.Add(24*time.Hour), nowUTC.Add(7*24*time.Hour)), true
	case model.ExpiryBucket14d:
		return append(conds, col+" > ?", col+" <= ?"), append(args, nowUTC.Add(7*24*time.Hour), nowUTC.Add(14*24*time.Hour)), true
	case model.ExpiryBucket30d:
		return append(conds, col+" > ?", col+" <= ?"), append(args, nowUTC.Add(14*24*time.Hour), nowUTC.Add(30*24*time.Hour)), true
	case model.ExpiryBucketHealthy:
		return append(conds, col+" > ?"), append(args, nowUTC.Add(30*24*time.Hour)), true
	default:
		// e.g. expiring_1h never applies to TLS certs or machine credentials.
		return conds, args, false
	}
}

func appendGrantBucketFilter(bucket string, nowUTC time.Time, conds []string, args []any) ([]string, []any, bool) {
	if bucket == "" {
		return conds, args, true
	}
	oneHour := nowUTC.Add(time.Hour)
	switch bucket {
	case model.ExpiryBucketExpired:
		return append(conds, "qar.expires_at <= ?"), append(args, nowUTC), true
	case model.ExpiryBucketExpiring1h:
		return append(conds, "qar.expires_at > ?", "qar.expires_at <= ?", "coalesce(qar.approved_duration_minutes, 60) >= 240"),
			append(args, nowUTC, oneHour), true
	case model.ExpiryBucketHealthy:
		return append(conds, "qar.expires_at > ?", "not (qar.expires_at <= ? and coalesce(qar.approved_duration_minutes, 60) >= 240)"),
			append(args, nowUTC, oneHour), true
	default:
		// 1d, 7d, 14d, 30d never apply to 24h query access grants.
		return conds, args, false
	}
}

func (r *ExpiryRadarRepository) queryVisibleTLSCerts(
	ctx context.Context,
	envID *uint64,
	bucket string,
	horizonEnd, nowUTC time.Time,
	need int,
) (kindSummaryCounts, []model.ExpiryRadarItem, error) {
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
	var possible bool
	conds, args, possible = appendStandardBucketFilter("c.not_after", bucket, nowUTC, conds, args)
	if !possible {
		return kindSummaryCounts{}, nil, nil
	}

	whereSQL := strings.Join(conds, " and ")
	d7 := nowUTC.Add(7 * 24 * time.Hour)
	d30 := nowUTC.Add(30 * 24 * time.Hour)
	sumArgs := append([]any{nowUTC, nowUTC, d7, d7, d30, d30}, args...)
	var counts kindSummaryCounts
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when c.not_after <= ? then 1 else 0 end), 0),
			coalesce(sum(case when c.not_after > ? and c.not_after <= ? then 1 else 0 end), 0),
			coalesce(sum(case when c.not_after > ? and c.not_after <= ? then 1 else 0 end), 0),
			coalesce(sum(case when c.not_after > ? then 1 else 0 end), 0)
		from resource_tls_certificates c
		join resources r on r.id = c.resource_id
		where `+whereSQL, sumArgs...).Scan(&counts.total, &counts.expired, &counts.critical, &counts.warning, &counts.healthy); err != nil {
		return kindSummaryCounts{}, nil, fmt.Errorf("count expiry radar tls certs: %w", err)
	}
	if counts.total == 0 {
		return counts, nil, nil
	}

	listArgs := append(append([]any{}, args...), need)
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
		where `+whereSQL+`
		order by c.not_after asc, c.resource_id asc
		limit ?
	`, listArgs...)
	if err != nil {
		return kindSummaryCounts{}, nil, fmt.Errorf("list expiry radar tls certs: %w", err)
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
			return kindSummaryCounts{}, nil, fmt.Errorf("scan expiry radar tls cert: %w", err)
		}
		if strings.TrimSpace(displayName) == "" {
			displayName = resName
		}
		notAfterUTC := notAfter.UTC()
		itemBucket, _, _ := model.ClassifyExpiryBucket(model.ExpiryItemKindTLSCert, notAfterUTC, nowUTC, 0)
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
			Bucket:          itemBucket,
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
	return counts, items, rows.Err()
}

func (r *ExpiryRadarRepository) queryVisibleMachineCredentials(
	ctx context.Context,
	actor service.AuthenticatedUser,
	bucket string,
	horizonEnd, nowUTC time.Time,
	need int,
) (kindSummaryCounts, []model.ExpiryRadarItem, error) {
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
	var possible bool
	conds, args, possible = appendStandardBucketFilter("c.expires_at", bucket, nowUTC, conds, args)
	if !possible {
		return kindSummaryCounts{}, nil, nil
	}

	whereSQL := strings.Join(conds, " and ")
	d7 := nowUTC.Add(7 * 24 * time.Hour)
	d30 := nowUTC.Add(30 * 24 * time.Hour)
	sumArgs := append([]any{nowUTC, nowUTC, d7, d7, d30, d30}, args...)
	var counts kindSummaryCounts
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when c.expires_at <= ? then 1 else 0 end), 0),
			coalesce(sum(case when c.expires_at > ? and c.expires_at <= ? then 1 else 0 end), 0),
			coalesce(sum(case when c.expires_at > ? and c.expires_at <= ? then 1 else 0 end), 0),
			coalesce(sum(case when c.expires_at > ? then 1 else 0 end), 0)
		from machine_principal_credentials c
		join machine_principals p on p.id = c.machine_principal_id
		left join users u on u.id = p.owner_user_id
		where `+whereSQL, sumArgs...).Scan(&counts.total, &counts.expired, &counts.critical, &counts.warning, &counts.healthy); err != nil {
		return kindSummaryCounts{}, nil, fmt.Errorf("count expiry radar machine credentials: %w", err)
	}
	if counts.total == 0 {
		return counts, nil, nil
	}

	// Strictly NEVER select lookup_id, secret_hash, or owner emails.
	listArgs := append(append([]any{}, args...), need)
	rows, err := r.db.QueryContext(ctx, `
		select c.id, p.id, p.name, p.owner_user_id, c.scopes, c.expires_at, c.last_used_at
		from machine_principal_credentials c
		join machine_principals p on p.id = c.machine_principal_id
		left join users u on u.id = p.owner_user_id
		where `+whereSQL+`
		order by c.expires_at asc, c.id asc
		limit ?
	`, listArgs...)
	if err != nil {
		return kindSummaryCounts{}, nil, fmt.Errorf("list expiry radar machine credentials: %w", err)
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
			return kindSummaryCounts{}, nil, fmt.Errorf("scan expiry radar machine credential: %w", err)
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
		itemBucket, _, _ := model.ClassifyExpiryBucket(model.ExpiryItemKindMachineCredential, expiresUTC, nowUTC, 0)
		var lastUsedPtr *time.Time
		if lastUsedAt.Valid {
			t := lastUsedAt.Time.UTC()
			lastUsedPtr = &t
		}
		items = append(items, model.ExpiryRadarItem{
			ItemKind:       model.ExpiryItemKindMachineCredential,
			ItemID:         credID,
			DisplayName:    principalName,
			Bucket:         itemBucket,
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
	return counts, items, rows.Err()
}

func (r *ExpiryRadarRepository) queryVisibleQueryAccessGrants(
	ctx context.Context,
	actor service.AuthenticatedUser,
	envID *uint64,
	bucket string,
	horizonEnd, nowUTC time.Time,
	need int,
) (kindSummaryCounts, []model.ExpiryRadarItem, error) {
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
	var possible bool
	conds, args, possible = appendGrantBucketFilter(bucket, nowUTC, conds, args)
	if !possible {
		return kindSummaryCounts{}, nil, nil
	}

	whereSQL := strings.Join(conds, " and ")
	oneHour := nowUTC.Add(time.Hour)
	sumArgs := append([]any{nowUTC, nowUTC, oneHour, nowUTC, oneHour}, args...)
	var counts kindSummaryCounts
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when qar.expires_at <= ? then 1 else 0 end), 0),
			0,
			coalesce(sum(case when qar.expires_at > ? and qar.expires_at <= ? and coalesce(qar.approved_duration_minutes, 60) >= 240 then 1 else 0 end), 0),
			coalesce(sum(case when qar.expires_at > ? and not (qar.expires_at <= ? and coalesce(qar.approved_duration_minutes, 60) >= 240) then 1 else 0 end), 0)
		from query_access_requests qar
		join resources r on r.id = qar.target_resource_id
		where `+whereSQL, sumArgs...).Scan(&counts.total, &counts.expired, &counts.critical, &counts.warning, &counts.healthy); err != nil {
		return kindSummaryCounts{}, nil, fmt.Errorf("count expiry radar query access grants: %w", err)
	}
	if counts.total == 0 {
		return counts, nil, nil
	}

	listArgs := append(append([]any{}, args...), nowUTC, oneHour, need)
	rows, err := r.db.QueryContext(ctx, `
		select qar.id, qar.kind, qar.database_name, coalesce(qar.approved_duration_minutes, 60),
		       qar.expires_at, qar.target_resource_id,
		       r.display_name, r.name, r.resource_type,
		       r.environment_id, e.slug, e.tier, o.name
		from query_access_requests qar
		join resources r on r.id = qar.target_resource_id
		join environments e on e.id = r.environment_id
		left join owners o on o.id = r.owner_id
		where `+whereSQL+`
		order by
			case
				when qar.expires_at <= ? then 0
				when qar.expires_at <= ? and coalesce(qar.approved_duration_minutes, 60) >= 240 then 1
				else 6
			end asc,
			qar.expires_at asc,
			qar.id asc
		limit ?
	`, listArgs...)
	if err != nil {
		return kindSummaryCounts{}, nil, fmt.Errorf("list expiry radar query access grants: %w", err)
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
			return kindSummaryCounts{}, nil, fmt.Errorf("scan expiry radar query access grant: %w", err)
		}
		if strings.TrimSpace(displayName) == "" {
			displayName = resName
		}
		expiresUTC := expiresAt.UTC()
		itemBucket, _, _ := model.ClassifyExpiryBucket(model.ExpiryItemKindQueryAccessGrant, expiresUTC, nowUTC, durationMin)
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
			Bucket:          itemBucket,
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
	return counts, items, rows.Err()
}
