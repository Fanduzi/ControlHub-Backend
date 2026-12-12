package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/service"
)

// SchedulerProbeRepository loads in-scope probe/TLS targets and persists TLS
// certificate snapshots and batched health observations for built-in scheduled jobs.
type SchedulerProbeRepository struct {
	db           *sql.DB
	resourceRepo *ResourceRepository
}

// NewSchedulerProbeRepository constructs a SchedulerProbeRepository.
func NewSchedulerProbeRepository(db *sql.DB, resourceRepo *ResourceRepository) *SchedulerProbeRepository {
	return &SchedulerProbeRepository{
		db:           db,
		resourceRepo: resourceRepo,
	}
}

// UpsertHealthObservationNoNotify delegates to ResourceRepository's single-TX
// observation + hourly SLO bucket writer without per-row RCU notifications.
func (r *SchedulerProbeRepository) UpsertHealthObservationNoNotify(ctx context.Context, resourceID uint64, obs model.HealthObservation) error {
	if r.resourceRepo == nil {
		return fmt.Errorf("resource repository unavailable")
	}
	return r.resourceRepo.UpsertHealthObservationNoNotify(ctx, resourceID, obs)
}

// NotifyReadModelOnce emits at most one RCU control-plane refresh per batch.
func (r *SchedulerProbeRepository) NotifyReadModelOnce(ctx context.Context) {
	if r.resourceRepo != nil {
		r.resourceRepo.NotifyReadModelOnce(ctx)
	}
}

// resolvableProbeTargetHostSQL filters out resources whose profile/config lacks
// a resolvable target host BEFORE applying LIMIT maxTargets so unresolvable
// rows (e.g. an enabled service probe without target_host) cannot starve valid
// targets behind the oldest-attempt sort order (Astra #6a).
const resolvableProbeTargetHostSQL = `(
	(r.resource_type in ('service','database_cluster','control_plane_component') and nullif(trim(pc.target_host), '') is not null)
	or (r.resource_type = 'database_instance' and nullif(trim(dbi.host), '') is not null)
	or (r.resource_type = 'database_proxy' and nullif(trim(dbp.host), '') is not null)
	or (r.resource_type = 'host' and (nullif(trim(h.ip_address), '') is not null or nullif(trim(h.hostname), '') is not null))
	or (r.resource_type = 'virtual_ip' and nullif(trim(vip.ip_address), '') is not null)
	or (r.resource_type = 'domain_name' and nullif(trim(dn.fqdn), '') is not null)
)`

// ListActiveProbeTargets loads non-archived in-scope resolvable resources with
// enabled resource_probe_configs (plus default database_instance/database_proxy/
// domain_name targets when includeDefaultTargets is true). Never reads service.repository_url.
// Keyset-pages in (observed_at, id) order past any Go-rejected rows (e.g.
// portless TCP services or malformed profile hosts) until maxTargets resolve or
// rows are exhausted (Astra #6a).
func (r *SchedulerProbeRepository) ListActiveProbeTargets(ctx context.Context, includeDefaultTargets bool, maxTargets int) ([]service.SchedulerProbeTarget, error) {
	if maxTargets <= 0 || maxTargets > model.MaxScheduledJobTargetsPerRun {
		maxTargets = model.MaxScheduledJobTargetsPerRun
	}

	baseConds := []string{"r.archived_at is null", resolvableProbeTargetHostSQL}
	baseArgs := []any{service.BuiltinSchedulerObserver}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		baseConds = append(baseConds, "("+pred+")")
		baseArgs = append(baseArgs, predArgs...)
	}
	if includeDefaultTargets {
		baseConds = append(baseConds, `(pc.enabled = 1 or (pc.resource_id is null and r.resource_type in ('database_instance','database_proxy','domain_name')))`)
	} else {
		baseConds = append(baseConds, `pc.enabled = 1`)
	}

	batchSize := maxTargets * 2
	if batchSize < 50 {
		batchSize = 50
	}
	if batchSize > 500 {
		batchSize = 500
	}

	out := make([]service.SchedulerProbeTarget, 0, maxTargets)
	hasCursor := false
	cursorTS := ""
	var cursorID uint64
	const epochDT = `cast('1970-01-01 00:00:00.000000' as datetime(6))`

	for len(out) < maxTargets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conds := append([]string(nil), baseConds...)
		args := append([]any(nil), baseArgs...)
		if hasCursor {
			conds = append(conds, `(coalesce(obs.observed_at, `+epochDT+`) > cast(? as datetime(6)) or (coalesce(obs.observed_at, `+epochDT+`) = cast(? as datetime(6)) and r.id > ?))`)
			args = append(args, cursorTS, cursorTS, cursorID)
		}
		args = append(args, batchSize)

		rows, err := r.db.QueryContext(ctx, `
			select r.id, r.resource_type, r.name, r.display_name, r.environment_id, r.owner_id,
			       pc.resource_id, pc.protocol, pc.port, pc.path, pc.expected_status,
			       pc.tls_server_name, pc.target_host, pc.enabled,
			       dbi.host, dbi.port,
			       dbp.host, dbp.port,
			       h.hostname, h.ip_address,
			       vip.ip_address,
			       dn.fqdn,
			       date_format(coalesce(obs.observed_at, `+epochDT+`), '%Y-%m-%d %H:%i:%s.%f')
			from resources r
			left join resource_health_observations obs on obs.resource_id = r.id and obs.observer = ?
			left join resource_probe_configs pc on pc.resource_id = r.id
			left join resource_profiles_database_instance dbi on dbi.resource_id = r.id
			left join resource_profiles_database_proxy dbp on dbp.resource_id = r.id
			left join resource_profiles_host h on h.resource_id = r.id
			left join resource_profiles_virtual_ip vip on vip.resource_id = r.id
			left join resource_profiles_domain_name dn on dn.resource_id = r.id
			where `+strings.Join(conds, " and ")+`
			order by coalesce(obs.observed_at, `+epochDT+`) asc, r.id asc
			limit ?
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("list scheduler active probe targets: %w", err)
		}

		rowsRead := 0
		for rows.Next() {
			rowsRead++
			var (
				res          model.Resource
				resType      string
				ownerID      sql.Null[uint64]
				pcResID      sql.Null[uint64]
				pcProto      sql.NullString
				pcPort       sql.NullInt64
				pcPath       sql.NullString
				pcExpStatus  sql.NullInt64
				pcTLSName    sql.NullString
				pcTargetHost sql.NullString
				pcEnabled    sql.NullInt64
				dbiHost      sql.NullString
				dbiPort      sql.NullInt64
				dbpHost      sql.NullString
				dbpPort      sql.NullInt64
				hostName     sql.NullString
				hostIP       sql.NullString
				vipIP        sql.NullString
				domainFQDN   sql.NullString
				rowTS        string
			)
			if err := rows.Scan(
				&res.ID, &resType, &res.Name, &res.DisplayName, &res.EnvironmentID, &ownerID,
				&pcResID, &pcProto, &pcPort, &pcPath, &pcExpStatus,
				&pcTLSName, &pcTargetHost, &pcEnabled,
				&dbiHost, &dbiPort,
				&dbpHost, &dbpPort,
				&hostName, &hostIP,
				&vipIP,
				&domainFQDN,
				&rowTS,
			); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan scheduler active probe target: %w", err)
			}
			hasCursor = true
			cursorTS = rowTS
			cursorID = res.ID

			res.ResourceType = model.ResourceType(resType)
			if ownerID.Valid && ownerID.V > 0 {
				res.OwnerID = ownerID.V
			}

			profile := buildSafeProfileMap(res.ResourceType, dbiHost, dbiPort, dbpHost, dbpPort, hostName, hostIP, vipIP, domainFQDN)
			var cfg *model.ResourceProbeConfig
			if pcResID.Valid && pcProto.Valid {
				c := model.ResourceProbeConfig{
					ResourceID:    res.ID,
					ResourceType:  res.ResourceType,
					ResourceName:  res.Name,
					EnvironmentID: res.EnvironmentID,
					Protocol:      model.ProbeProtocol(pcProto.String),
					Enabled:       pcEnabled.Valid && pcEnabled.Int64 != 0,
				}
				if pcPort.Valid {
					v := int(pcPort.Int64)
					c.Port = &v
				}
				if pcPath.Valid {
					v := pcPath.String
					c.Path = &v
				}
				if pcExpStatus.Valid {
					v := int(pcExpStatus.Int64)
					c.ExpectedStatus = &v
				}
				if pcTLSName.Valid {
					v := pcTLSName.String
					c.TLSServerName = &v
				}
				if pcTargetHost.Valid {
					v := pcTargetHost.String
					c.TargetHost = &v
				}
				cfg = &c
			}

			if _, _, ok := netprobe.ResolveTarget(res, profile, cfg); !ok {
				continue
			}
			if len(out) < maxTargets {
				out = append(out, service.SchedulerProbeTarget{
					Resource:    res,
					Profile:     profile,
					ProbeConfig: cfg,
				})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate scheduler active probe targets: %w", err)
		}
		_ = rows.Close()
		if rowsRead < batchSize {
			break
		}
	}
	return out, nil
}

// ListTLSScanTargets loads in-scope active domain_name CIs and resources with
// enabled https/tls resource_probe_configs (including service CIs using target_host).
// Keyset-pages in (scanned_at, id) order past any Go-rejected targets until
// maxTargets resolve or rows are exhausted (Astra #6a).
func (r *SchedulerProbeRepository) ListTLSScanTargets(ctx context.Context, maxTargets int) ([]service.SchedulerTLSTarget, error) {
	if maxTargets <= 0 || maxTargets > model.MaxScheduledJobTargetsPerRun {
		maxTargets = model.MaxScheduledJobTargetsPerRun
	}

	baseConds := []string{
		"r.archived_at is null",
		resolvableProbeTargetHostSQL,
		`((pc.enabled = 1 and pc.protocol in ('https','tls')) or (r.resource_type = 'domain_name' and dn.fqdn is not null and dn.fqdn <> '' and (pc.resource_id is null or pc.enabled = 1)))`,
	}
	var baseArgs []any
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		baseConds = append(baseConds, "("+pred+")")
		baseArgs = append(baseArgs, predArgs...)
	}

	batchSize := maxTargets * 2
	if batchSize < 50 {
		batchSize = 50
	}
	if batchSize > 500 {
		batchSize = 500
	}

	out := make([]service.SchedulerTLSTarget, 0, maxTargets)
	hasCursor := false
	cursorTS := ""
	var cursorID uint64
	const epochDT = `cast('1970-01-01 00:00:00.000000' as datetime(6))`

	for len(out) < maxTargets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conds := append([]string(nil), baseConds...)
		args := append([]any(nil), baseArgs...)
		if hasCursor {
			conds = append(conds, `(coalesce(cert.scanned_at, `+epochDT+`) > cast(? as datetime(6)) or (coalesce(cert.scanned_at, `+epochDT+`) = cast(? as datetime(6)) and r.id > ?))`)
			args = append(args, cursorTS, cursorTS, cursorID)
		}
		args = append(args, batchSize)

		rows, err := r.db.QueryContext(ctx, `
			select r.id, r.resource_type,
			       pc.protocol, pc.port, pc.tls_server_name, pc.target_host, pc.enabled,
			       dbi.host, dbp.host, h.hostname, h.ip_address, vip.ip_address, dn.fqdn,
			       date_format(coalesce(cert.scanned_at, `+epochDT+`), '%Y-%m-%d %H:%i:%s.%f')
			from resources r
			left join resource_tls_certificates cert on cert.resource_id = r.id
			left join resource_probe_configs pc on pc.resource_id = r.id
			left join resource_profiles_database_instance dbi on dbi.resource_id = r.id
			left join resource_profiles_database_proxy dbp on dbp.resource_id = r.id
			left join resource_profiles_host h on h.resource_id = r.id
			left join resource_profiles_virtual_ip vip on vip.resource_id = r.id
			left join resource_profiles_domain_name dn on dn.resource_id = r.id
			where `+strings.Join(conds, " and ")+`
			order by coalesce(cert.scanned_at, `+epochDT+`) asc, r.id asc
			limit ?
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("list scheduler TLS scan targets: %w", err)
		}

		rowsRead := 0
		for rows.Next() {
			rowsRead++
			var (
				resID        uint64
				resTypeRaw   string
				pcProto      sql.NullString
				pcPort       sql.NullInt64
				pcTLSName    sql.NullString
				pcTargetHost sql.NullString
				pcEnabled    sql.NullInt64
				dbiHost      sql.NullString
				dbpHost      sql.NullString
				hostName     sql.NullString
				hostIP       sql.NullString
				vipIP        sql.NullString
				domainFQDN   sql.NullString
				rowTS        string
			)
			if err := rows.Scan(
				&resID, &resTypeRaw,
				&pcProto, &pcPort, &pcTLSName, &pcTargetHost, &pcEnabled,
				&dbiHost, &dbpHost, &hostName, &hostIP, &vipIP, &domainFQDN,
				&rowTS,
			); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan scheduler TLS target: %w", err)
			}
			hasCursor = true
			cursorTS = rowTS
			cursorID = resID

			rt := model.ResourceType(resTypeRaw)
			profile := buildSafeProfileMap(rt, dbiHost, sql.NullInt64{}, dbpHost, sql.NullInt64{}, hostName, hostIP, vipIP, domainFQDN)
			host, port, serverName, ok := deriveTLSEndpoint(rt, profile, pcProto, pcPort, pcTLSName, pcTargetHost, pcEnabled)
			if !ok {
				continue
			}
			if len(out) < maxTargets {
				out = append(out, service.SchedulerTLSTarget{
					ResourceID: resID,
					TargetHost: host,
					Port:       port,
					ServerName: serverName,
				})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate scheduler TLS targets: %w", err)
		}
		_ = rows.Close()
		if rowsRead < batchSize {
			break
		}
	}
	return out, nil
}

// UpsertResourceTLSCertificate persists a handshake-only TLS metadata snapshot
// monotonically by scanned_at (Astra P1-5, Internal P1-1, Internal P2-2):
//   - Stale observations (scanned_at < existing scanned_at) are ignored.
//   - Failed scans on the SAME endpoint (target_host, port, server_name)
//     preserve last-known certificate metadata (not_before, not_after, subject,
//     issuer, serial, fingerprint, tls_version, chain_verified) so expiring
//     certs never disappear from Expiry Radar during transient outages.
//   - Failed scans on a CHANGED endpoint clear unrelated previous cert metadata.
//   - Peer certificate timestamps outside MySQL DATETIME(6) bounds [1000..9999]
//     are safely NULL-guarded so malformed certs cannot trigger MySQL 1292.
func (r *SchedulerProbeRepository) UpsertResourceTLSCertificate(ctx context.Context, cert model.ResourceTLSCertificate) error {
	notBeforeArg := clampMySQLDateTimePtr(cert.NotBefore)
	notAfterArg := clampMySQLDateTimePtr(cert.NotAfter)
	var lastErrArg any
	if cert.LastError != nil && strings.TrimSpace(*cert.LastError) != "" {
		s := strings.TrimSpace(*cert.LastError)
		if len(s) > 255 {
			s = s[:255]
		}
		lastErrArg = s
	}
	scanStatus := cert.ScanStatus
	if scanStatus != "ok" {
		scanStatus = "error"
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin upsert resource tls certificate tx %d: %w", cert.ResourceID, err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return err
	}
	scannedAt := cert.ScannedAt.UTC().Truncate(time.Microsecond)
	if scannedAt.IsZero() {
		scannedAt = dbNowUTC
	}

	// Verify the resource is still active and its live effective TLS endpoint
	// matches the scanned (target_host, port, server_name) inside the locked TX
	// so delayed scans of a superseded endpoint cannot overwrite or clear the
	// current endpoint's certificate snapshot (Astra #5). Lock order: resources
	// (FOR SHARE) -> resource_tls_certificates (FOR UPDATE).
	liveHost, livePort, liveSNI, liveOK, err := loadCurrentEffectiveTLSEndpointTx(ctx, tx, cert.ResourceID)
	if err != nil {
		return err
	}
	if !liveOK || liveHost != cert.TargetHost || livePort != cert.Port || liveSNI != cert.ServerName {
		return tx.Commit()
	}

	var (
		existingHost   string
		existingPort   int
		existingSNI    string
		existingScanAt time.Time
	)
	exists := true
	err = tx.QueryRowContext(ctx, `
		select target_host, port, server_name, scanned_at
		from resource_tls_certificates
		where resource_id = ?
		for update
	`, cert.ResourceID).Scan(&existingHost, &existingPort, &existingSNI, &existingScanAt)
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
	} else if err != nil {
		return fmt.Errorf("lock resource tls certificate %d: %w", cert.ResourceID, err)
	}

	if !exists {
		_, insErr := tx.ExecContext(ctx, `
			insert into resource_tls_certificates (
				resource_id, target_host, port, server_name,
				subject_cn, issuer_cn, serial_hex, fingerprint_sha256, tls_version,
				not_before, not_after, chain_verified, scan_status, last_error,
				scanned_at, updated_at
			) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, cert.ResourceID, cert.TargetHost, cert.Port, cert.ServerName,
			cert.SubjectCN, cert.IssuerCN, cert.SerialHex, cert.FingerprintSHA256, cert.TLSVersion,
			notBeforeArg, notAfterArg, boolToTinyInt(cert.ChainVerified), scanStatus, lastErrArg,
			scannedAt, dbNowUTC)
		if insErr == nil {
			return tx.Commit()
		}
		if !isMySQLDuplicateKey(insErr) {
			return fmt.Errorf("insert resource tls certificate %d: %w", cert.ResourceID, insErr)
		}
		// Concurrent insert race: re-lock and apply monotonic update rules.
		if err := tx.QueryRowContext(ctx, `
			select target_host, port, server_name, scanned_at
			from resource_tls_certificates
			where resource_id = ?
			for update
		`, cert.ResourceID).Scan(&existingHost, &existingPort, &existingSNI, &existingScanAt); err != nil {
			return fmt.Errorf("relock resource tls certificate %d: %w", cert.ResourceID, err)
		}
	}

	if scannedAt.Before(existingScanAt.UTC()) {
		// Stale out-of-order observation: preserve newer snapshot untouched.
		return tx.Commit()
	}

	sameEndpoint := existingHost == cert.TargetHost && existingPort == cert.Port && existingSNI == cert.ServerName
	switch {
	case scanStatus == "ok":
		_, err = tx.ExecContext(ctx, `
			update resource_tls_certificates
			set target_host = ?, port = ?, server_name = ?,
			    subject_cn = ?, issuer_cn = ?, serial_hex = ?, fingerprint_sha256 = ?, tls_version = ?,
			    not_before = ?, not_after = ?, chain_verified = ?,
			    scan_status = 'ok', last_error = ?, scanned_at = ?, updated_at = ?
			where resource_id = ?
		`, cert.TargetHost, cert.Port, cert.ServerName,
			cert.SubjectCN, cert.IssuerCN, cert.SerialHex, cert.FingerprintSHA256, cert.TLSVersion,
			notBeforeArg, notAfterArg, boolToTinyInt(cert.ChainVerified),
			lastErrArg, scannedAt, dbNowUTC, cert.ResourceID)
	case sameEndpoint:
		// Transient failure on same endpoint: preserve last-known certificate
		// metadata so expiring/expired certs remain visible in Expiry Radar.
		_, err = tx.ExecContext(ctx, `
			update resource_tls_certificates
			set scan_status = 'error', last_error = ?, scanned_at = ?, updated_at = ?
			where resource_id = ?
		`, lastErrArg, scannedAt, dbNowUTC, cert.ResourceID)
	default:
		// Endpoint changed and scan failed: clear unrelated previous cert metadata.
		_, err = tx.ExecContext(ctx, `
			update resource_tls_certificates
			set target_host = ?, port = ?, server_name = ?,
			    subject_cn = '', issuer_cn = '', serial_hex = '', fingerprint_sha256 = '', tls_version = '',
			    not_before = null, not_after = null, chain_verified = 0,
			    scan_status = 'error', last_error = ?, scanned_at = ?, updated_at = ?
			where resource_id = ?
		`, cert.TargetHost, cert.Port, cert.ServerName,
			lastErrArg, scannedAt, dbNowUTC, cert.ResourceID)
	}
	if err != nil {
		return fmt.Errorf("update resource tls certificate %d: %w", cert.ResourceID, err)
	}
	return tx.Commit()
}

func clampMySQLDateTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	u := t.UTC().Truncate(time.Microsecond)
	if u.Year() < 1000 || u.Year() > 9999 {
		return nil
	}
	return u
}

func deriveTLSEndpoint(
	rt model.ResourceType,
	profile map[string]any,
	pcProto sql.NullString,
	pcPort sql.NullInt64,
	pcTLSName sql.NullString,
	pcTargetHost sql.NullString,
	pcEnabled sql.NullInt64,
) (host string, port int, serverName string, ok bool) {
	if pcTargetHost.Valid && strings.TrimSpace(pcTargetHost.String) != "" && netprobe.AllowsConfigTargetHost(rt) {
		host = strings.TrimSpace(pcTargetHost.String)
	} else if h, _, extracted := netprobe.ExtractSafeProfileHostPort(rt, profile); extracted {
		host = h
	}
	if host == "" {
		return "", 0, "", false
	}
	port = 443
	if pcEnabled.Valid && pcEnabled.Int64 != 0 && pcProto.Valid &&
		(pcProto.String == string(model.ProbeProtocolHTTPS) || pcProto.String == string(model.ProbeProtocolTLS)) &&
		pcPort.Valid && pcPort.Int64 >= 1 && pcPort.Int64 <= 65535 {
		port = int(pcPort.Int64)
	}
	serverName = host
	if pcTLSName.Valid && strings.TrimSpace(pcTLSName.String) != "" {
		serverName = strings.TrimSpace(pcTLSName.String)
	}
	return host, port, serverName, true
}

func loadCurrentEffectiveTLSEndpointTx(
	ctx context.Context,
	tx *sql.Tx,
	resourceID uint64,
) (host string, port int, serverName string, eligible bool, err error) {
	var (
		resTypeRaw   string
		archivedAt   sql.NullTime
		pcResID      sql.Null[uint64]
		pcProto      sql.NullString
		pcPort       sql.NullInt64
		pcTLSName    sql.NullString
		pcTargetHost sql.NullString
		pcEnabled    sql.NullInt64
		dbiHost      sql.NullString
		dbpHost      sql.NullString
		hostName     sql.NullString
		hostIP       sql.NullString
		vipIP        sql.NullString
		domainFQDN   sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		select r.resource_type, r.archived_at,
		       pc.resource_id, pc.protocol, pc.port, pc.tls_server_name, pc.target_host, pc.enabled,
		       dbi.host, dbp.host, h.hostname, h.ip_address, vip.ip_address, dn.fqdn
		from resources r
		left join resource_probe_configs pc on pc.resource_id = r.id
		left join resource_profiles_database_instance dbi on dbi.resource_id = r.id
		left join resource_profiles_database_proxy dbp on dbp.resource_id = r.id
		left join resource_profiles_host h on h.resource_id = r.id
		left join resource_profiles_virtual_ip vip on vip.resource_id = r.id
		left join resource_profiles_domain_name dn on dn.resource_id = r.id
		where r.id = ?
		for share of r
	`, resourceID).Scan(
		&resTypeRaw, &archivedAt,
		&pcResID, &pcProto, &pcPort, &pcTLSName, &pcTargetHost, &pcEnabled,
		&dbiHost, &dbpHost, &hostName, &hostIP, &vipIP, &domainFQDN,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, "", false, nil
	}
	if err != nil {
		return "", 0, "", false, fmt.Errorf("load live tls endpoint for resource %d: %w", resourceID, err)
	}
	if archivedAt.Valid {
		return "", 0, "", false, nil
	}
	rt := model.ResourceType(resTypeRaw)
	hasEnabledTLS := pcResID.Valid && pcEnabled.Valid && pcEnabled.Int64 != 0 && pcProto.Valid &&
		(pcProto.String == string(model.ProbeProtocolHTTPS) || pcProto.String == string(model.ProbeProtocolTLS))
	isEligibleDomain := rt == model.ResourceTypeDomainName && domainFQDN.Valid && strings.TrimSpace(domainFQDN.String) != "" &&
		(!pcResID.Valid || (pcEnabled.Valid && pcEnabled.Int64 != 0))
	if !hasEnabledTLS && !isEligibleDomain {
		return "", 0, "", false, nil
	}
	profile := buildSafeProfileMap(rt, dbiHost, sql.NullInt64{}, dbpHost, sql.NullInt64{}, hostName, hostIP, vipIP, domainFQDN)
	h, p, sni, ok := deriveTLSEndpoint(rt, profile, pcProto, pcPort, pcTLSName, pcTargetHost, pcEnabled)
	return h, p, sni, ok, nil
}

func buildSafeProfileMap(
	rt model.ResourceType,
	dbiHost sql.NullString, dbiPort sql.NullInt64,
	dbpHost sql.NullString, dbpPort sql.NullInt64,
	hostName, hostIP, vipIP, domainFQDN sql.NullString,
) map[string]any {
	m := make(map[string]any, 2)
	switch rt {
	case model.ResourceTypeDatabaseInstance:
		if dbiHost.Valid && dbiHost.String != "" {
			m["host"] = dbiHost.String
		}
		if dbiPort.Valid && dbiPort.Int64 > 0 {
			m["port"] = int(dbiPort.Int64)
		}
	case model.ResourceTypeDatabaseProxy:
		if dbpHost.Valid && dbpHost.String != "" {
			m["host"] = dbpHost.String
		}
		if dbpPort.Valid && dbpPort.Int64 > 0 {
			m["port"] = int(dbpPort.Int64)
		}
	case model.ResourceTypeHost:
		if hostIP.Valid && hostIP.String != "" {
			m["ipAddress"] = hostIP.String
		}
		if hostName.Valid && hostName.String != "" {
			m["hostname"] = hostName.String
		}
	case model.ResourceTypeVirtualIP:
		if vipIP.Valid && vipIP.String != "" {
			m["ipAddress"] = vipIP.String
		}
	case model.ResourceTypeDomainName:
		if domainFQDN.Valid && domainFQDN.String != "" {
			m["fqdn"] = domainFQDN.String
		}
	}
	return m
}

var _ service.SchedulerProbeStore = (*SchedulerProbeRepository)(nil)
