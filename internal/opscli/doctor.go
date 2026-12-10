package opscli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/consolebff"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

// DoctorStatus classifies one preflight check or overall doctor summary.
type DoctorStatus string

const (
	DoctorOK   DoctorStatus = "ok"
	DoctorWarn DoctorStatus = "warn"
	DoctorFail DoctorStatus = "fail"

	doctorDBTimeout = 5 * time.Second
)

// DoctorCheck records one strictly read-only preflight check result.
// Messages and Details must never include raw DSNs, passwords, JWTs, encryption
// keys, CA PEMs, or host filesystem paths.
type DoctorCheck struct {
	Name    string         `json:"name"`
	Status  DoctorStatus   `json:"status"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// DoctorReport is the deterministic output of `controlhub doctor`.
type DoctorReport struct {
	Status DoctorStatus  `json:"status"`
	Checks []DoctorCheck `json:"checks"`
}

// DoctorOptions configures `controlhub doctor`.
type DoctorOptions struct {
	JSON            bool
	EmbeddedConsole bool
	// DB optionally injects a pre-opened read-only database handle (for tests).
	// When nil, RunDoctor opens DATABASE_DSN and closes it before returning.
	DB *sql.DB
}

// HasFailure reports whether any check failed (exit code 1).
func (r DoctorReport) HasFailure() bool {
	return r.Status == DoctorFail
}

// ParseDoctorArgs parses flags for `controlhub doctor [--json]`.
func ParseDoctorArgs(args []string) (DoctorOptions, error) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output machine-readable JSON summary")
	if err := fs.Parse(args); err != nil {
		return DoctorOptions{}, err
	}
	if fs.NArg() > 0 {
		return DoctorOptions{}, fmt.Errorf("unexpected positional arguments for doctor: %s", strings.Join(fs.Args(), " "))
	}
	return DoctorOptions{JSON: *asJSON}, nil
}

// RunDoctor executes all read-only preflight self-checks without ever mutating
// the database, running migrations, or echoing secret material.
func RunDoctor(ctx context.Context, getenv func(string) string, opts DoctorOptions) DoctorReport {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if ctx == nil {
		ctx = context.Background()
	}

	checks := make([]DoctorCheck, 0, 9)

	// 1. jwt_secret
	checks = append(checks, checkDoctorJWTSecret(getenv))

	// 2. database
	dbCheck, db, cleanupDB := checkDoctorDatabase(ctx, getenv, opts.DB)
	if cleanupDB != nil {
		defer cleanupDB()
	}
	checks = append(checks, dbCheck)

	// 3. schema
	checks = append(checks, checkDoctorSchema(ctx, db))

	// 4. credential_vault
	checks = append(checks, checkDoctorCredentialVault(ctx, getenv, db))

	// 5. console_bff
	checks = append(checks, checkDoctorConsoleBFF(getenv, opts.EmbeddedConsole))

	// 6. ha_readiness
	checks = append(checks, checkDoctorHAReadiness(ctx, getenv, db))

	// 7. workbook_engines
	checks = append(checks, checkDoctorWorkbookEngines(ctx, getenv, db))

	// 8. runtime_capabilities
	checks = append(checks, checkDoctorRuntimeCapabilities(ctx, getenv, db))

	// 9. security_policy (M1 lockout safeguard)
	checks = append(checks, checkDoctorSecurityPolicy(ctx, db))

	overall := DoctorOK
	for _, c := range checks {
		if c.Status == DoctorFail {
			overall = DoctorFail
			break
		}
		if c.Status == DoctorWarn {
			overall = DoctorWarn
		}
	}
	return DoctorReport{
		Status: overall,
		Checks: checks,
	}
}

func checkDoctorJWTSecret(getenv func(string) string) DoctorCheck {
	if err := config.ValidateJWTSecret(getenv("JWT_SECRET")); err != nil {
		return DoctorCheck{
			Name:    "jwt_secret",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}
	return DoctorCheck{
		Name:    "jwt_secret",
		Status:  DoctorOK,
		Message: "JWT_SECRET is configured and meets minimum 32-byte requirement",
	}
}

func checkDoctorDatabase(ctx context.Context, getenv func(string) string, injected *sql.DB) (DoctorCheck, *sql.DB, func()) {
	if injected != nil {
		pingCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
		err := injected.PingContext(pingCtx)
		cancel()
		if err != nil {
			return DoctorCheck{
				Name:    "database",
				Status:  DoctorFail,
				Message: "database ping failed",
			}, nil, nil
		}
		return DoctorCheck{
			Name:    "database",
			Status:  DoctorOK,
			Message: "database connection verified",
		}, injected, nil
	}

	dsn, err := NormalizeMySQLDSNForMigrations(getenv("DATABASE_DSN"))
	if err != nil {
		return DoctorCheck{
			Name:    "database",
			Status:  DoctorFail,
			Message: err.Error(),
		}, nil, nil
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return DoctorCheck{
			Name:    "database",
			Status:  DoctorFail,
			Message: "failed to initialize MySQL connection pool",
		}, nil, nil
	}
	pingCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
	err = db.PingContext(pingCtx)
	cancel()
	if err != nil {
		_ = db.Close()
		return DoctorCheck{
			Name:    "database",
			Status:  DoctorFail,
			Message: "database ping failed (verify DATABASE_DSN host, credentials, and network reachability)",
		}, nil, nil
	}
	return DoctorCheck{
		Name:    "database",
		Status:  DoctorOK,
		Message: "database connection verified",
	}, db, func() { _ = db.Close() }
}

func checkDoctorSchema(ctx context.Context, db *sql.DB) DoctorCheck {
	expectedVersion, err := migrations.LatestVersion()
	if err != nil {
		return DoctorCheck{
			Name:    "schema",
			Status:  DoctorFail,
			Message: "unable to determine embedded migration version",
		}
	}
	if db == nil {
		return DoctorCheck{
			Name:    "schema",
			Status:  DoctorFail,
			Message: "skipped: database connection unavailable",
			Details: map[string]any{
				"expectedVersion": expectedVersion,
			},
		}
	}

	qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
	defer cancel()

	var appliedVersion int64
	if err := db.QueryRowContext(qCtx, `select coalesce(max(version_id), 0) from goose_db_version where is_applied = 1`).Scan(&appliedVersion); err != nil {
		return DoctorCheck{
			Name:    "schema",
			Status:  DoctorFail,
			Message: "goose_db_version table unavailable (run controlhub migrate up)",
			Details: map[string]any{
				"expectedVersion": expectedVersion,
			},
		}
	}

	details := map[string]any{
		"appliedVersion":  appliedVersion,
		"expectedVersion": expectedVersion,
	}
	switch {
	case appliedVersion < expectedVersion:
		return DoctorCheck{
			Name:    "schema",
			Status:  DoctorFail,
			Message: fmt.Sprintf("schema behind: applied=%d expected=%d (run controlhub migrate up)", appliedVersion, expectedVersion),
			Details: details,
		}
	case appliedVersion > expectedVersion:
		return DoctorCheck{
			Name:    "schema",
			Status:  DoctorWarn,
			Message: fmt.Sprintf("schema ahead of binary: applied=%d expected=%d", appliedVersion, expectedVersion),
			Details: details,
		}
	default:
		return DoctorCheck{
			Name:    "schema",
			Status:  DoctorOK,
			Message: fmt.Sprintf("schema matches latest embedded migration version %d", appliedVersion),
			Details: details,
		}
	}
}

func checkDoctorCredentialVault(ctx context.Context, getenv func(string) string, db *sql.DB) DoctorCheck {
	_, _, legacyKeys, err := config.ParseCredentialEncryptionConfig(
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS"),
	)
	if err != nil {
		return DoctorCheck{
			Name:    "credential_vault",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}
	kr, err := ResolveVaultKeyring(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "credential_vault",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}

	primaryKeyID := kr.PrimaryKeyID()
	legacyKeyCount := len(legacyKeys)
	usingDerived := primaryKeyID == credvault.DerivedKeyID
	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"

	details := map[string]any{
		"primaryKeyId":    primaryKeyID,
		"legacyKeyCount":  legacyKeyCount,
		"derivedFallback": usingDerived,
	}

	var legacySealedCount int64
	dbChecked := false
	if db != nil {
		qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
		defer cancel()
		if err := db.QueryRowContext(qCtx, `select count(*) from query_credential_secrets where key_id <> ?`, primaryKeyID).Scan(&legacySealedCount); err == nil {
			dbChecked = true
			details["legacySealedSecretCount"] = legacySealedCount
		}
	}

	var warnings []string
	if dbChecked && legacySealedCount > 0 {
		warnings = append(warnings, fmt.Sprintf("%d managed credential secret(s) sealed under legacy key(s); run controlhub vault rewrap", legacySealedCount))
	}
	if usingDerived && isProduction {
		warnings = append(warnings, "using JWT_SECRET-derived vault key in production; configure CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY")
	}
	if len(warnings) > 0 {
		return DoctorCheck{
			Name:    "credential_vault",
			Status:  DoctorWarn,
			Message: strings.Join(warnings, "; "),
			Details: details,
		}
	}
	return DoctorCheck{
		Name:    "credential_vault",
		Status:  DoctorOK,
		Message: fmt.Sprintf("vault keyring ready (primaryKeyId=%s, legacyKeyCount=%d)", primaryKeyID, legacyKeyCount),
		Details: details,
	}
}

func checkDoctorConsoleBFF(getenv func(string) string, embeddedConsole bool) DoctorCheck {
	consoleDir := strings.TrimSpace(getenv("CONTROLHUB_CONSOLE_DIR"))
	hasConsoleAssets := consoleDir != "" || embeddedConsole
	hasBFFEnv := strings.TrimSpace(getenv("CONTROLHUB_BFF_SESSION_KEY")) != "" ||
		strings.TrimSpace(getenv("CONTROLHUB_BFF_PREVIOUS_SESSION_KEY")) != "" ||
		strings.TrimSpace(getenv("CONTROLHUB_BFF_CONSOLE_ORIGIN")) != "" ||
		strings.TrimSpace(getenv("CONTROLHUB_BFF_SECURE_COOKIES")) != ""

	if !hasConsoleAssets && !hasBFFEnv {
		return DoctorCheck{
			Name:    "console_bff",
			Status:  DoctorOK,
			Message: "disabled (API-only mode)",
			Details: map[string]any{
				"enabled": false,
			},
		}
	}

	if consoleDir != "" {
		if !filepath.IsAbs(consoleDir) {
			return DoctorCheck{
				Name:    "console_bff",
				Status:  DoctorFail,
				Message: "CONTROLHUB_CONSOLE_DIR must be an absolute path",
			}
		}
		info, err := os.Stat(filepath.Join(consoleDir, "index.html"))
		if err != nil || info.IsDir() {
			return DoctorCheck{
				Name:    "console_bff",
				Status:  DoctorFail,
				Message: "CONTROLHUB_CONSOLE_DIR is missing index.html",
			}
		}
	}

	bffCfg, err := consolebff.LoadConfig(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "console_bff",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}

	details := map[string]any{
		"enabled":               hasConsoleAssets,
		"embeddedConsole":       embeddedConsole,
		"secureCookies":         bffCfg.SecureCookies,
		"previousKeyConfigured": len(bffCfg.PreviousKey) > 0,
	}
	if !hasConsoleAssets {
		return DoctorCheck{
			Name:    "console_bff",
			Status:  DoctorWarn,
			Message: "BFF env vars are valid, but no console assets are configured (server will run API-only)",
			Details: details,
		}
	}
	if len(bffCfg.PreviousKey) > 0 {
		return DoctorCheck{
			Name:    "console_bff",
			Status:  DoctorWarn,
			Message: "Console BFF configuration valid (previous session key rotation window active)",
			Details: details,
		}
	}
	return DoctorCheck{
		Name:    "console_bff",
		Status:  DoctorOK,
		Message: "Console BFF configuration valid",
		Details: details,
	}
}

func checkDoctorHAReadiness(ctx context.Context, getenv func(string) string, db *sql.DB) DoctorCheck {
	replicaIDSet := strings.TrimSpace(getenv("CONTROLHUB_REPLICA_ID")) != ""
	if db == nil {
		return DoctorCheck{
			Name:    "ha_readiness",
			Status:  DoctorFail,
			Message: "skipped: database connection unavailable",
			Details: map[string]any{
				"replicaIdConfigured": replicaIDSet,
			},
		}
	}

	qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
	defer cancel()

	hasLeases, err1 := doctorTableExists(qCtx, db, "active_query_leases")
	hasRateLimits, err2 := doctorTableExists(qCtx, db, "auth_login_rate_limits")
	if err1 != nil || err2 != nil {
		return DoctorCheck{
			Name:    "ha_readiness",
			Status:  DoctorFail,
			Message: "failed to inspect HA coordination tables",
			Details: map[string]any{
				"replicaIdConfigured": replicaIDSet,
			},
		}
	}

	details := map[string]any{
		"activeQueryLeasesTable": hasLeases,
		"loginRateLimitsTable":   hasRateLimits,
		"replicaIdConfigured":    replicaIDSet,
	}
	if !hasLeases || !hasRateLimits {
		return DoctorCheck{
			Name:    "ha_readiness",
			Status:  DoctorFail,
			Message: "required HA tables missing (run controlhub migrate up)",
			Details: details,
		}
	}
	if !replicaIDSet {
		return DoctorCheck{
			Name:    "ha_readiness",
			Status:  DoctorWarn,
			Message: "HA coordination tables present; CONTROLHUB_REPLICA_ID is unset (ephemeral replica ID will be generated)",
			Details: details,
		}
	}
	return DoctorCheck{
		Name:    "ha_readiness",
		Status:  DoctorOK,
		Message: "HA coordination tables present and CONTROLHUB_REPLICA_ID configured",
		Details: details,
	}
}

func doctorTableExists(ctx context.Context, db *sql.DB, tableName string) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx, `
		select count(*)
		from information_schema.tables
		where table_schema = DATABASE()
		  and table_name = ?
	`, tableName).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func checkDoctorWorkbookEngines(ctx context.Context, getenv func(string) string, db *sql.DB) DoctorCheck {
	redisPath := strings.TrimSpace(getenv("CONTROLHUB_REDIS_WORKSHEET_CONFIG"))
	mongoPath := strings.TrimSpace(getenv("CONTROLHUB_MONGO_WORKSHEET_CONFIG"))
	chDir := strings.TrimSpace(getenv("CONTROLHUB_CH_PREVIEW_DIR"))

	if (redisPath != "" && !filepath.IsAbs(redisPath)) ||
		(mongoPath != "" && !filepath.IsAbs(mongoPath)) ||
		(chDir != "" && !filepath.IsAbs(chDir)) {
		return DoctorCheck{
			Name:    "workbook_engines",
			Status:  DoctorFail,
			Message: "configured workbook engine paths must be absolute",
		}
	}

	managedByEngine := make(map[string]int, 3)
	totalManaged := 0
	managedChecked := false
	if db != nil {
		qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
		rows, err := db.QueryContext(qCtx, `select engine, count(*) from workbook_engine_configs where enabled = 1 group by engine`)
		if err == nil {
			managedChecked = true
			for rows.Next() {
				var engine string
				var count int
				if scanErr := rows.Scan(&engine, &count); scanErr == nil {
					managedByEngine[engine] = count
					totalManaged += count
				}
			}
			_ = rows.Close()
		}
		cancel()
	}

	diags := service.InspectWorkbookEngineDiagnostics(redisPath, mongoPath, chDir)
	totalInvalid := 0
	engineSummary := make(map[string]any, len(diags))
	parts := make([]string, 0, len(diags))
	for _, d := range diags {
		totalInvalid += d.InvalidFileCount
		managedCount := managedByEngine[string(d.Engine)]
		mode := d.Mode
		if mode == model.WorkbookEngineModeDisabled && managedCount > 0 {
			mode = model.WorkbookEngineModeMulti
		}
		entry := map[string]any{
			"mode":                  string(mode),
			"invalidFileCount":      d.InvalidFileCount,
			"configuredTargetCount": len(d.ConfiguredTargets),
		}
		if managedChecked {
			entry["managedTargetCount"] = managedCount
		}
		engineSummary[string(d.Engine)] = entry
		if managedChecked {
			parts = append(parts, fmt.Sprintf("%s=%s(targets=%d,managed=%d,invalid=%d)", d.Engine, mode, len(d.ConfiguredTargets), managedCount, d.InvalidFileCount))
		} else {
			parts = append(parts, fmt.Sprintf("%s=%s(targets=%d,invalid=%d)", d.Engine, mode, len(d.ConfiguredTargets), d.InvalidFileCount))
		}
	}

	details := map[string]any{
		"engines":          engineSummary,
		"invalidFileCount": totalInvalid,
	}
	if managedChecked {
		details["managedTargetCount"] = totalManaged
	}
	if totalInvalid > 0 {
		return DoctorCheck{
			Name:    "workbook_engines",
			Status:  DoctorWarn,
			Message: fmt.Sprintf("workbook engines have %d invalid file(s): %s", totalInvalid, strings.Join(parts, ", ")),
			Details: details,
		}
	}
	return DoctorCheck{
		Name:    "workbook_engines",
		Status:  DoctorOK,
		Message: strings.Join(parts, ", "),
		Details: details,
	}
}

func checkDoctorRuntimeCapabilities(ctx context.Context, getenv func(string) string, db *sql.DB) DoctorCheck {
	cfg, err := config.LoadFromEnv(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "runtime_capabilities",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}

	envMode := "production"
	if getenv("CONTROLHUB_ENVIRONMENT") == "nonproduction" {
		envMode = "nonproduction"
	}
	details := map[string]any{
		"environmentMode":                envMode,
		"deploymentInvestigation":        cfg.DeploymentInvestigation,
		"investigationMetricsConfigured": cfg.InvestigationMetricsURL != nil,
		"personalQueryTokens":            cfg.PersonalQueryTokens,
		"pgHttpEntries":                  cfg.PGHTTPEntries,
		"pgLockEvidence":                 cfg.PGLockEvidence,
		"catalogCollectorConfigured":     cfg.CatalogCollectorID > 0,
		"webhookAllowPrivateUrls":        cfg.WebhookAllowPrivateURLs,
	}
	if cfg.CatalogCollectorID > 0 {
		details["catalogCollectorId"] = cfg.CatalogCollectorID
		if db != nil {
			qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
			var ownerUserID sql.Null[uint64]
			qErr := db.QueryRowContext(qCtx, `select owner_user_id from machine_principals where id = ?`, cfg.CatalogCollectorID).Scan(&ownerUserID)
			cancel()
			switch {
			case qErr == nil && ownerUserID.Valid:
				details["catalogCollectorVerified"] = false
				return DoctorCheck{
					Name:    "runtime_capabilities",
					Status:  DoctorFail,
					Message: "CONTROLHUB_CATALOG_COLLECTOR_ID must reference a dedicated machine principal, not a personal token principal",
					Details: details,
				}
			case errors.Is(qErr, sql.ErrNoRows):
				details["catalogCollectorVerified"] = false
				return DoctorCheck{
					Name:    "runtime_capabilities",
					Status:  DoctorWarn,
					Message: fmt.Sprintf("runtime capabilities valid (%s), but CONTROLHUB_CATALOG_COLLECTOR_ID principal %d was not found in machine_principals", envMode, cfg.CatalogCollectorID),
					Details: details,
				}
			case qErr == nil:
				details["catalogCollectorVerified"] = true
			}
		}
	}

	enabled := make([]string, 0, 5)
	if cfg.DeploymentInvestigation {
		enabled = append(enabled, "deployment_investigation")
	}
	if cfg.PersonalQueryTokens {
		enabled = append(enabled, "personal_query_tokens")
	}
	if cfg.PGHTTPEntries {
		enabled = append(enabled, "pg_http_entries")
	}
	if cfg.PGLockEvidence {
		enabled = append(enabled, "pg_lock_evidence")
	}
	if cfg.CatalogCollectorID > 0 {
		enabled = append(enabled, "catalog_collector")
	}
	if len(enabled) == 0 {
		return DoctorCheck{
			Name:    "runtime_capabilities",
			Status:  DoctorOK,
			Message: fmt.Sprintf("runtime capability flags valid (%s, defaults only)", envMode),
			Details: details,
		}
	}
	return DoctorCheck{
		Name:    "runtime_capabilities",
		Status:  DoctorOK,
		Message: fmt.Sprintf("runtime capability flags valid (%s, enabled: %s)", envMode, strings.Join(enabled, ", ")),
		Details: details,
	}
}

func checkDoctorSecurityPolicy(ctx context.Context, db *sql.DB) DoctorCheck {
	if db == nil {
		return DoctorCheck{
			Name:    "security_policy",
			Status:  DoctorOK,
			Message: "skipped: database connection unavailable",
		}
	}
	qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
	defer cancel()

	var reqAdmins, reqProd, reqAll int
	err := db.QueryRowContext(qCtx, `
		select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users
		from security_policies
		where id = 1
	`).Scan(&reqAdmins, &reqProd, &reqAll)
	if err != nil {
		return DoctorCheck{
			Name:    "security_policy",
			Status:  DoctorWarn,
			Message: "security_policies singleton unavailable (run controlhub migrate up)",
		}
	}
	details := map[string]any{
		"requireMfaForAdmins":           reqAdmins != 0,
		"requireMfaForProductionAccess": reqProd != 0,
		"requireMfaForAllUsers":         reqAll != 0,
	}
	if reqAdmins != 0 || reqAll != 0 {
		var enrolledAdmins int
		qErr := db.QueryRowContext(qCtx, `
			select count(*)
			from users u
			join roles r on r.id = u.role_id
			join user_mfa_totp m on m.user_id = u.id
			where u.is_active = 1 and r.name = 'admin' and m.enabled = 1
		`).Scan(&enrolledAdmins)
		if qErr == nil {
			details["enrolledActiveAdmins"] = enrolledAdmins
			if enrolledAdmins == 0 {
				return DoctorCheck{
					Name:    "security_policy",
					Status:  DoctorWarn,
					Message: "admin MFA enforcement is active with 0 enrolled active admins (use `controlhub security-policy reset` to recover)",
					Details: details,
				}
			}
		}
	}
	return DoctorCheck{
		Name:    "security_policy",
		Status:  DoctorOK,
		Message: "workspace MFA security policy verified",
		Details: details,
	}
}

// PrintDoctorReport writes either machine-readable JSON or a human-readable
// summary of report to w.
func PrintDoctorReport(w io.Writer, report DoctorReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	fmt.Fprintln(w, "controlhub doctor")
	var okCount, warnCount, failCount int
	for _, c := range report.Checks {
		var tag string
		switch c.Status {
		case DoctorOK:
			tag = "OK"
			okCount++
		case DoctorWarn:
			tag = "WARN"
			warnCount++
		default:
			tag = "FAIL"
			failCount++
		}
		fmt.Fprintf(w, "  [%-4s] %-18s %s\n", tag, c.Name, c.Message)
	}
	fmt.Fprintf(w, "summary: status=%s ok=%d warn=%d fail=%d\n", report.Status, okCount, warnCount, failCount)
	return nil
}
