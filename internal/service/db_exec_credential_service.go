package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

type dbExecCredentialProbeFunc func(ctx context.Context, engine, rawDSN, sampleDB string, policy sqlexec.DSNPolicy, pin sqlexec.TargetPin) (sqlexec.CredentialProbeResult, error)

// DBExecCredentialService manages isolated Vault-sealed write-capable SQL
// change execution credentials strictly isolated from Query Workbench and DB
// Diagnostics credential stores.
type DBExecCredentialService struct {
	repo    DBExecCredentialRepository
	keyring *credvault.Keyring
	cfg     config.SQLExecConfig
	clock   Clock
	probeFn dbExecCredentialProbeFunc
}

// NewDBExecCredentialService constructs a DBExecCredentialService.
func NewDBExecCredentialService(
	repo DBExecCredentialRepository,
	keyring *credvault.Keyring,
	cfg config.SQLExecConfig,
	clock Clock,
) *DBExecCredentialService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &DBExecCredentialService{
		repo:    repo,
		keyring: keyring,
		cfg:     cfg,
		clock:   clock,
		probeFn: sqlexec.TestCredential,
	}
}

// WithProbeFunc overrides the live credential probe seam for unit testing.
func (s *DBExecCredentialService) WithProbeFunc(fn dbExecCredentialProbeFunc) *DBExecCredentialService {
	if s != nil && fn != nil {
		s.probeFn = fn
	}
	return s
}

func (s *DBExecCredentialService) dsnPolicy() sqlexec.DSNPolicy {
	return sqlexec.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
}

// ListCredentials returns non-secret execution credential metadata for global admins.
func (s *DBExecCredentialService) ListCredentials(ctx context.Context, actor AuthenticatedUser) (model.DBExecCredentialListResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBExecCredentialListResponse{}, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListCredentials(ctx)
	if err != nil {
		return model.DBExecCredentialListResponse{}, err
	}
	if items == nil {
		items = []model.DBExecCredential{}
	}
	return model.DBExecCredentialListResponse{Items: items}, nil
}

// ListScopedCredentials returns non-secret enabled execution credential
// summaries visible within the caller's live AccessScope. Only active editor
// and admin operators are admitted; viewers receive ErrQueryCredentialForbidden.
func (s *DBExecCredentialService) ListScopedCredentials(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID *uint64,
) (model.DBExecCredentialSummaryListResponse, error) {
	if actor.ID == 0 || (actor.Role != "admin" && actor.Role != "editor") {
		return model.DBExecCredentialSummaryListResponse{}, ErrQueryCredentialForbidden
	}
	if resourceID != nil && *resourceID == 0 {
		return model.DBExecCredentialSummaryListResponse{}, fmt.Errorf("%w: resourceId must be positive", ErrValidationFailed)
	}
	items, err := s.repo.ListScopedEnabledCredentials(ctx, resourceID)
	if err != nil {
		return model.DBExecCredentialSummaryListResponse{}, err
	}
	if items == nil {
		items = []model.DBExecCredentialSummary{}
	}
	return model.DBExecCredentialSummaryListResponse{Items: items}, nil
}

// CreateCredential validates a write-capable credential against live CMDB
// database_instance metadata, SSRF/TLS/driver rules, seals the DSN with AAD
// db-exec-cred:<secret_ref>, and persists with atomic audit evidence.
func (s *DBExecCredentialService) CreateCredential(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.DBExecCredentialCreateRequest,
) (model.DBExecCredential, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBExecCredential{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.DBExecCredential{}, errors.New("credential vault keyring is not configured")
	}
	name, err := model.ValidatePlainTextInput("name", req.Name, 1, model.MaxDBExecCredentialNameLen, false)
	if err != nil {
		return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if req.ResourceID == 0 {
		return model.DBExecCredential{}, fmt.Errorf("%w: resourceId must be positive", ErrValidationFailed)
	}
	engine, err := model.ValidateDBExecEngine(req.Engine)
	if err != nil {
		return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	allowedDBs, err := model.ValidateDBExecAllowedDatabases(req.AllowedDatabases)
	if err != nil {
		return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	allowedModes, err := model.ValidateDBExecAllowedModes(engine, req.AllowedModes)
	if err != nil {
		return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	maxRows := uint32(model.DefaultDBExecMaxDMLRows)
	if req.MaxDMLRowsPerChange != nil {
		maxRows = *req.MaxDMLRowsPerChange
	}
	if maxRows < 1 || maxRows > model.MaxDBExecDMLRowsCeiling {
		return model.DBExecCredential{}, fmt.Errorf("%w: maxDmlRowsPerChange must be between 1 and %d", ErrValidationFailed, model.MaxDBExecDMLRowsCeiling)
	}
	rawDSN := strings.TrimSpace(req.DSN)
	if rawDSN == "" || len(rawDSN) > model.MaxDBExecDSNLen {
		return model.DBExecCredential{}, fmt.Errorf("%w: dsn must be between 1 and %d bytes", ErrValidationFailed, model.MaxDBExecDSNLen)
	}

	live, err := s.repo.GetLiveResourceInfo(ctx, req.ResourceID)
	if err != nil {
		return model.DBExecCredential{}, err
	}
	if live == nil || live.Archived {
		return model.DBExecCredential{}, fmt.Errorf("%w: active database_instance resource not found", ErrValidationFailed)
	}
	if live.ResourceType != "database_instance" {
		return model.DBExecCredential{}, fmt.Errorf("%w: resourceId must reference a database_instance resource", ErrValidationFailed)
	}
	if strings.TrimSpace(live.ProfileHost) == "" || live.ProfilePort < 1 || live.ProfilePort > 65535 {
		return model.DBExecCredential{}, fmt.Errorf("%w: database_instance profile must define a valid host and port", ErrValidationFailed)
	}
	if !cmdbProfileEngineMatchesExecEngine(live.ProfileEngine, engine) {
		return model.DBExecCredential{}, fmt.Errorf("%w: credential engine %q does not match CMDB profile engine %q", ErrValidationFailed, engine, live.ProfileEngine)
	}

	pin := sqlexec.TargetPin{Host: strings.TrimSpace(live.ProfileHost), Port: live.ProfilePort}
	if err := sqlexec.ValidateExecutionDSN(engine, rawDSN, s.dsnPolicy(), &pin); err != nil {
		return model.DBExecCredential{}, mapSQLExecDSNError(err)
	}

	secretRef, err := generateSecretRef32Hex()
	if err != nil {
		return model.DBExecCredential{}, errors.New("failed to generate credential secret ref")
	}
	ciphertext, keyID, err := s.keyring.EncryptContext(ctx, DBExecCredentialAAD(secretRef), rawDSN)
	if err != nil {
		return model.DBExecCredential{}, errors.New("failed to seal execution credential")
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	rec := model.DBExecCredentialRecord{
		DBExecCredential: model.DBExecCredential{
			Name:                name,
			ResourceID:          req.ResourceID,
			Engine:              engine,
			BoundHost:           pin.Host,
			BoundPort:           pin.Port,
			AllowedDatabases:    allowedDBs,
			AllowedModes:        allowedModes,
			MaxDMLRowsPerChange: maxRows,
			KeyID:               keyID,
			Enabled:             enabled,
			CreatedByUserID:     actor.ID,
		},
		SecretRef:     secretRef,
		DSNCiphertext: ciphertext,
	}
	return s.repo.CreateCredentialWithAudit(ctx, actor.ID, rec, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// UpdateCredential updates credential metadata, policy bounds, endpoint binding,
// or rotates the Vault-sealed DSN. Policy-sensitive edits increment both version
// and policy_version so previously compiled/approved plans cannot execute under
// silently altered write credentials.
func (s *DBExecCredentialService) UpdateCredential(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
	req model.DBExecCredentialUpdateRequest,
) (model.DBExecCredential, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBExecCredential{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DBExecCredential{}, fmt.Errorf("%w: credential id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.AllowedDatabases == nil && req.AllowedModes == nil &&
		req.MaxDMLRowsPerChange == nil && req.DSN == nil && req.Enabled == nil && !req.RebindEndpoint {
		return model.DBExecCredential{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	cur, err := s.repo.GetCredentialByID(ctx, id)
	if err != nil {
		return model.DBExecCredential{}, err
	}

	name := cur.Name
	if req.Name != nil {
		v, vErr := model.ValidatePlainTextInput("name", *req.Name, 1, model.MaxDBExecCredentialNameLen, false)
		if vErr != nil {
			return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		name = v
	}

	policyChanged := false
	allowedDBs := cur.AllowedDatabases
	if req.AllowedDatabases != nil {
		v, vErr := model.ValidateDBExecAllowedDatabases(*req.AllowedDatabases)
		if vErr != nil {
			return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		if !slices.Equal(v, cur.AllowedDatabases) {
			policyChanged = true
		}
		allowedDBs = v
	}

	allowedModes := cur.AllowedModes
	if req.AllowedModes != nil {
		v, vErr := model.ValidateDBExecAllowedModes(cur.Engine, *req.AllowedModes)
		if vErr != nil {
			return model.DBExecCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		if !slices.Equal(v, cur.AllowedModes) {
			policyChanged = true
		}
		allowedModes = v
	}

	maxRows := cur.MaxDMLRowsPerChange
	if req.MaxDMLRowsPerChange != nil {
		v := *req.MaxDMLRowsPerChange
		if v < 1 || v > model.MaxDBExecDMLRowsCeiling {
			return model.DBExecCredential{}, fmt.Errorf("%w: maxDmlRowsPerChange must be between 1 and %d", ErrValidationFailed, model.MaxDBExecDMLRowsCeiling)
		}
		if v != cur.MaxDMLRowsPerChange {
			policyChanged = true
		}
		maxRows = v
	}

	enabled := cur.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	boundHost := cur.BoundHost
	boundPort := cur.BoundPort
	if req.RebindEndpoint {
		live, lErr := s.repo.GetLiveResourceInfo(ctx, cur.ResourceID)
		if lErr != nil {
			return model.DBExecCredential{}, lErr
		}
		if live == nil || live.Archived || live.ResourceType != "database_instance" ||
			strings.TrimSpace(live.ProfileHost) == "" || live.ProfilePort < 1 || live.ProfilePort > 65535 {
			return model.DBExecCredential{}, fmt.Errorf("%w: bound CMDB database_instance has no valid active endpoint", ErrValidationFailed)
		}
		newHost := strings.TrimSpace(live.ProfileHost)
		newPort := live.ProfilePort
		if !strings.EqualFold(newHost, cur.BoundHost) || newPort != cur.BoundPort {
			policyChanged = true
		}
		boundHost = newHost
		boundPort = newPort
	}

	pin := sqlexec.TargetPin{Host: boundHost, Port: boundPort}
	var newCiphertext, newKeyID *string
	if req.DSN != nil {
		if s.keyring == nil {
			return model.DBExecCredential{}, errors.New("credential vault keyring is not configured")
		}
		rawDSN := strings.TrimSpace(*req.DSN)
		if rawDSN == "" || len(rawDSN) > model.MaxDBExecDSNLen {
			return model.DBExecCredential{}, fmt.Errorf("%w: dsn must be between 1 and %d bytes", ErrValidationFailed, model.MaxDBExecDSNLen)
		}
		if err := sqlexec.ValidateExecutionDSN(cur.Engine, rawDSN, s.dsnPolicy(), &pin); err != nil {
			return model.DBExecCredential{}, mapSQLExecDSNError(err)
		}
		ct, kid, encErr := s.keyring.EncryptContext(ctx, DBExecCredentialAAD(cur.SecretRef), rawDSN)
		if encErr != nil {
			return model.DBExecCredential{}, errors.New("failed to seal execution credential")
		}
		newCiphertext = &ct
		newKeyID = &kid
		policyChanged = true
	} else if req.RebindEndpoint && (!strings.EqualFold(boundHost, cur.BoundHost) || boundPort != cur.BoundPort) {
		if s.keyring == nil {
			return model.DBExecCredential{}, errors.New("credential vault keyring is not configured")
		}
		rawDSN, decErr := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(cur.SecretRef), cur.DSNCiphertext)
		if decErr != nil {
			return model.DBExecCredential{}, errors.New("failed to decrypt execution credential for endpoint rebind validation")
		}
		if err := sqlexec.ValidateExecutionDSN(cur.Engine, rawDSN, s.dsnPolicy(), &pin); err != nil {
			return model.DBExecCredential{}, mapSQLExecDSNError(err)
		}
	}

	return s.repo.UpdateCredentialWithAudit(ctx, actor.ID, id, DBExecCredentialUpdateInput{
		Name:                name,
		BoundHost:           boundHost,
		BoundPort:           boundPort,
		AllowedDatabases:    allowedDBs,
		AllowedModes:        allowedModes,
		MaxDMLRowsPerChange: maxRows,
		Enabled:             enabled,
		NewCiphertext:       newCiphertext,
		NewKeyID:            newKeyID,
		PolicyChanged:       policyChanged,
		LoadedVersion:       cur.Version,
		ExpectedVersion:     req.ExpectedVersion,
		Now:                 s.clock.Now().UTC().Truncate(time.Microsecond),
	})
}

// DeleteCredential removes an unreferenced execution credential.
func (s *DBExecCredentialService) DeleteCredential(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if !isGlobalAdminUser(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: credential id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteCredentialWithAudit(ctx, actor.ID, id)
}

// TestCredential verifies live connectivity to the CMDB-pinned endpoint using
// an isolated single-use connection and emits an audit event.
func (s *DBExecCredentialService) TestCredential(
	ctx context.Context,
	actor AuthenticatedUser,
	id uint64,
) (model.DBExecCredentialTestResult, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBExecCredentialTestResult{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DBExecCredentialTestResult{}, fmt.Errorf("%w: credential id must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.DBExecCredentialTestResult{}, errors.New("credential vault keyring is not configured")
	}

	cur, err := s.repo.GetCredentialByID(ctx, id)
	if err != nil {
		return model.DBExecCredentialTestResult{}, err
	}
	live, err := s.repo.GetLiveResourceInfo(ctx, cur.ResourceID)
	if err != nil {
		return model.DBExecCredentialTestResult{}, err
	}
	if live == nil || live.Archived || live.ResourceType != "database_instance" ||
		!strings.EqualFold(strings.TrimSpace(live.ProfileHost), strings.TrimSpace(cur.BoundHost)) ||
		live.ProfilePort != cur.BoundPort {
		return model.DBExecCredentialTestResult{}, ErrSQLExecPlanMismatch
	}
	if len(cur.AllowedDatabases) == 0 {
		return model.DBExecCredentialTestResult{}, fmt.Errorf("%w: credential has no allowed databases", ErrValidationFailed)
	}

	rawDSN, err := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(cur.SecretRef), cur.DSNCiphertext)
	if err != nil {
		return model.DBExecCredentialTestResult{}, errors.New("failed to decrypt execution credential")
	}
	pin := sqlexec.TargetPin{Host: cur.BoundHost, Port: cur.BoundPort}
	probe, pErr := s.probeFn(ctx, cur.Engine, rawDSN, cur.AllowedDatabases[0], s.dsnPolicy(), pin)
	if pErr != nil {
		_ = s.repo.RecordCredentialTestAudit(ctx, actor.ID, cur.ID, cur.ResourceID, "", "", false)
		if errors.Is(pErr, sqlexec.ErrDSNHostPortMismatch) {
			return model.DBExecCredentialTestResult{}, ErrSQLExecPlanMismatch
		}
		if errors.Is(pErr, sqlexec.ErrDSNInvalid) || errors.Is(pErr, sqlexec.ErrDSNTLSRequired) || errors.Is(pErr, sqlexec.ErrDSNTargetBlocked) {
			return model.DBExecCredentialTestResult{}, mapSQLExecDSNError(pErr)
		}
		return model.DBExecCredentialTestResult{}, fmt.Errorf("%w: %v", ErrDBExecCredentialUnreachable, pErr)
	}

	_ = s.repo.RecordCredentialTestAudit(ctx, actor.ID, cur.ID, cur.ResourceID, probe.ServerFlavor, probe.EngineVersion, true)
	return model.DBExecCredentialTestResult{
		CredentialID:  cur.ID,
		Reachable:     true,
		Engine:        cur.Engine,
		ServerFlavor:  probe.ServerFlavor,
		EngineVersion: probe.EngineVersion,
		BoundHost:     cur.BoundHost,
		BoundPort:     cur.BoundPort,
		TestedAt:      s.clock.Now().UTC().Truncate(time.Microsecond),
	}, nil
}

func cmdbProfileEngineMatchesExecEngine(profileEngine, execEngine string) bool {
	pe := strings.ToLower(strings.TrimSpace(profileEngine))
	if pe == "" {
		return true
	}
	switch execEngine {
	case model.DBExecEngineMySQL:
		return strings.Contains(pe, "mysql") || strings.Contains(pe, "mariadb") || strings.Contains(pe, "percona")
	case model.DBExecEngineTiDB:
		return strings.Contains(pe, "tidb")
	case model.DBExecEnginePostgreSQL:
		return strings.Contains(pe, "postgres") || pe == "pg"
	default:
		return false
	}
}

func mapSQLExecDSNError(err error) error {
	switch {
	case errors.Is(err, sqlexec.ErrDSNInvalid),
		errors.Is(err, sqlexec.ErrDSNTLSRequired),
		errors.Is(err, sqlexec.ErrDSNTargetBlocked),
		errors.Is(err, sqlexec.ErrDSNHostPortMismatch),
		errors.Is(err, sqlexec.ErrUnsupportedEngine):
		return fmt.Errorf("%w: %v", ErrValidationFailed, err)
	default:
		return err
	}
}
