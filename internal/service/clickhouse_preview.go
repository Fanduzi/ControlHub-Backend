package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/fan/controlhub/internal/model"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
)

// auditCHCatalog attributes a personal token's catalog read; the human path
// keeps its existing behavior and writes no catalog audit.
const auditCHCatalog = "query.schema.clickhouse_catalog.read"

// CHPreview governs one (single-target directory) or up to 32 (multi-target
// root directory) non-production ClickHouse targets sealed by maintenance
// controllers with independent per-target lease locks and CA bundles.
type CHPreview struct {
	dir         string
	execution   *QueryExecutionService
	policies    QueryDisclosureReader
	poolCache   *TargetPoolCache
	limiter     *worksheetRunLimiter
	warnings    workbookWarningLog
	mu          sync.Mutex
	closed      bool
	activeLocks map[*flock.Flock]struct{}
}

func NewCHPreview(dir string, execution *QueryExecutionService, policies QueryDisclosureReader) *CHPreview {
	preview := &CHPreview{
		dir:         dir,
		execution:   execution,
		policies:    policies,
		limiter:     newWorksheetRunLimiter(time.Now),
		activeLocks: make(map[*flock.Flock]struct{}),
	}
	if execution != nil {
		execution.clickHouse = preview
	}
	return preview
}

// Close stops new ClickHouse lease acquisitions and releases any currently held
// shared lease locks across all loaded target directories without leaking FDs.
func (s *CHPreview) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	locks := make([]*flock.Flock, 0, len(s.activeLocks))
	for lock := range s.activeLocks {
		locks = append(locks, lock)
		delete(s.activeLocks, lock)
	}
	s.mu.Unlock()
	var firstErr error
	for _, lock := range locks {
		if err := lock.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *CHPreview) runLimiter() *worksheetRunLimiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limiter == nil {
		s.limiter = newWorksheetRunLimiter(time.Now)
	}
	return s.limiter
}

func (s *CHPreview) trackLock(lock *flock.Flock) (func(), bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = lock.Close()
		return nil, false
	}
	if s.activeLocks == nil {
		s.activeLocks = make(map[*flock.Flock]struct{})
	}
	s.activeLocks[lock] = struct{}{}
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			_, stillTracked := s.activeLocks[lock]
			if stillTracked {
				delete(s.activeLocks, lock)
			}
			s.mu.Unlock()
			if stillTracked {
				_ = lock.Close()
			}
		})
	}, true
}

func (s *CHPreview) acquireRunLimit(targetID, userID uint64, a chApproval) (func(), bool) {
	if a.Limits == nil {
		return func() {}, true
	}
	return s.runLimiter().acquire(targetID, userID, a.limits)
}

// WithTargetPoolCache enables bounded ClickHouse connection pool reuse keyed
// by endpoint, credential, TLS server name, and CA bundle fingerprint.
func (s *CHPreview) WithTargetPoolCache(cache *TargetPoolCache) *CHPreview {
	s.poolCache = cache
	return s
}

type CHPreviewRequest struct {
	Generation       string   `json:"generation"`
	Table            string   `json:"table"`
	Columns          []string `json:"columns"`
	Limit            int      `json:"limit"`
	DailyCountColumn string   `json:"dailyCountColumn,omitempty"`
}
type CHPreviewTable struct {
	Worksheet         bool     `json:"worksheet,omitempty"`
	Name              string   `json:"name"`
	Columns           []string `json:"columns"`
	DailyCountColumns []string `json:"dailyCountColumns,omitempty"`
}
type CHPreviewCatalog struct {
	Generation string           `json:"generation"`
	Tables     []CHPreviewTable `json:"tables"`
}
type chApproval struct {
	generation                                          string
	TargetID                                            uint64
	Environment, Address, Database, CredentialRef, User string
	RemoteTLS                                           bool   `json:"remoteTLS,omitempty"`
	ServerName                                          string `json:"serverName,omitempty"`
	Users                                               []uint64
	Tables                                              map[string]struct {
		UUID              string
		Columns           []string
		DailyCountColumns []string
		Worksheet         bool
	}
	Limits *worksheetRunLimitsWire `json:"limits,omitempty"`

	limits worksheetRunLimits
}

var chHostLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func chValidHostOrIP(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n*[]/\\") {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !chHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (a chApproval) tlsServerName(host string) string {
	if a.RemoteTLS {
		return a.ServerName
	}
	return host
}

type chPreviewResult struct {
	Columns []model.QueryResultColumn `json:"columns"`
	Rows    [][]any                   `json:"rows"`
}

type chCatalog struct {
	tables []CHPreviewTable
	types  map[string]map[string]string
	modes  map[string]map[string]model.ResultDisclosureMode
}

var chDateTimeZone = regexp.MustCompile(`^DateTime\('[A-Za-z0-9_+./-]+'\)$`)

func chTimestamp(typ string) bool { return typ == "DateTime" || chDateTimeZone.MatchString(typ) }
func chTemporal(typ string) bool  { return typ == "Date" || chTimestamp(typ) }

var chIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// The driver injects max_execution_time for a visible deadline. Keep Done/Err and the
// server's immutable timeout intact; transport reads and dials have independent bounds.
type chQueryContext struct{ context.Context }

func (chQueryContext) Deadline() (time.Time, bool) { return time.Time{}, false }

type chTargetLease struct {
	dir      string
	approval chApproval
	ca       []byte
	release  func()
}

func (l *chTargetLease) Close() {
	if l != nil && l.release != nil {
		l.release()
	}
}

func parseCHApproval(data []byte) (chApproval, uint64, string, bool) {
	var a chApproval
	if len(data) > 65536 || json.Unmarshal(data, &a) != nil {
		return chApproval{}, 0, "invalid_json", false
	}
	manifestDigest := sha256.Sum256(data)
	a.generation = fmt.Sprintf("%x", manifestDigest)
	if a.TargetID == 0 || !isApprovedNonProduction(a.Environment) {
		return chApproval{}, 0, "invalid_approval", false
	}
	host, _, ok := validWorkbookHostPort(a.Address)
	if !ok {
		return chApproval{}, 0, "invalid_approval", false
	}
	if a.RemoteTLS {
		if !chValidHostOrIP(host) || !chValidHostOrIP(a.ServerName) {
			return chApproval{}, 0, "invalid_approval", false
		}
	} else {
		if a.ServerName != "" || !net.ParseIP(host).IsLoopback() {
			return chApproval{}, 0, "invalid_approval", false
		}
	}
	if len(a.Users) == 0 || !chIdentifier.MatchString(a.Database) || !chIdentifier.MatchString(a.User) ||
		model.ValidateCredentialRef(a.CredentialRef) != nil || len(a.Tables) == 0 || len(a.Tables) > 64 {
		return chApproval{}, 0, "invalid_approval", false
	}
	for name, table := range a.Tables {
		u, e := uuid.Parse(table.UUID)
		if !chIdentifier.MatchString(name) || e != nil || u == uuid.Nil || len(table.Columns) == 0 || len(table.Columns) > 64 {
			return chApproval{}, 0, "invalid_approval", false
		}
		seen := map[string]bool{}
		for _, c := range table.Columns {
			if !chIdentifier.MatchString(c) || seen[c] {
				return chApproval{}, 0, "invalid_approval", false
			}
			seen[c] = true
		}
		for _, c := range table.DailyCountColumns {
			if !seen[c] {
				return chApproval{}, 0, "invalid_approval", false
			}
		}
	}
	if a.Limits != nil {
		limits, ok := a.Limits.resolve()
		if !ok {
			return chApproval{}, 0, "invalid_approval", false
		}
		a.limits = limits
	}
	return a, a.TargetID, "", true
}

func (a chApproval) capabilities() []string {
	caps := make([]string, 0, 4)
	if len(a.Tables) > 0 {
		caps = append(caps, "preview")
	}
	hasWorksheet := false
	hasDailyCounts := false
	for _, tbl := range a.Tables {
		if tbl.Worksheet {
			hasWorksheet = true
		}
		if len(tbl.DailyCountColumns) > 0 {
			hasDailyCounts = true
		}
	}
	if hasDailyCounts {
		caps = append(caps, "daily_counts")
	}
	if a.RemoteTLS {
		caps = append(caps, "remote_tls")
	}
	if hasWorksheet {
		caps = append(caps, "worksheet")
	}
	slices.Sort(caps)
	return caps
}

func chMatchTargetUser(a chApproval, target model.QueryTarget, user uint64) bool {
	t := target.ConnectionContext
	if t.Engine != "clickhouse" || !isApprovedNonProduction(t.Environment) || a.Environment != t.Environment || a.TargetID != target.ResourceID {
		return false
	}
	if user == 0 || !slices.Contains(a.Users, user) || t.Port < 1 || t.Port > 65535 || a.Address != net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) {
		return false
	}
	return true
}

func chIsSingleDir(dir string) bool {
	for _, name := range []string{"active.json", "lease", "ca.pem"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func acquireCHSubdir(subdir string) (*flock.Flock, chApproval, []byte, string, error) {
	info, err := os.Lstat(subdir)
	if err != nil {
		return nil, chApproval{}, nil, "dir_unavailable", ErrQueryNotAllowed
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, chApproval{}, nil, "symlink_rejected", ErrQueryNotAllowed
	}
	if !info.IsDir() {
		return nil, chApproval{}, nil, "not_directory", ErrQueryNotAllowed
	}
	if info.Mode().Perm()&0022 != 0 {
		return nil, chApproval{}, nil, "insecure_permissions", ErrQueryNotAllowed
	}
	dirFile, err := os.Open(subdir)
	if err != nil {
		return nil, chApproval{}, nil, "dir_unreadable", ErrQueryNotAllowed
	}
	openedDir, statErr := dirFile.Stat()
	_ = dirFile.Close()
	if statErr != nil || !os.SameFile(info, openedDir) {
		return nil, chApproval{}, nil, "dir_identity_mismatch", ErrQueryNotAllowed
	}

	leasePath := filepath.Join(subdir, "lease")
	leaseInfo, err := os.Lstat(leasePath)
	if err != nil {
		return nil, chApproval{}, nil, "missing_lease", ErrQueryNotAllowed
	}
	if leaseInfo.Mode()&os.ModeSymlink != 0 {
		return nil, chApproval{}, nil, "symlink_rejected", ErrQueryNotAllowed
	}
	if !leaseInfo.Mode().IsRegular() || leaseInfo.Mode().Perm()&0022 != 0 || leaseInfo.Size() > 65536 {
		return nil, chApproval{}, nil, "invalid_lease", ErrQueryNotAllowed
	}

	lock := flock.New(leasePath, flock.SetFlag(os.O_RDONLY))
	ok, err := lock.TryRLock()
	if err != nil || !ok {
		_ = lock.Close()
		return nil, chApproval{}, nil, "lease_locked", ErrQueryNotAllowed
	}

	activeData, reason, err := readRegularBoundedFile(filepath.Join(subdir, "active.json"), 65536)
	if err != nil {
		_ = lock.Close()
		return nil, chApproval{}, nil, reason, ErrQueryNotAllowed
	}
	caData, reason, err := readRegularBoundedFile(filepath.Join(subdir, "ca.pem"), 65536)
	if err != nil {
		_ = lock.Close()
		return nil, chApproval{}, nil, reason, ErrQueryNotAllowed
	}
	a, _, parseReason, valid := parseCHApproval(activeData)
	if !valid {
		_ = lock.Close()
		return nil, chApproval{}, nil, parseReason, ErrQueryNotAllowed
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caData) {
		_ = lock.Close()
		return nil, chApproval{}, nil, "invalid_ca_pem", ErrQueryNotAllowed
	}
	return lock, a, caData, "", nil
}

type chScanResult struct {
	mode             model.WorkbookEngineMode
	targets          map[uint64]chApproval
	invalidFileCount int
	lease            *chTargetLease
}

func (s *CHPreview) scanRoot(targetID uint64, acquireMatch bool) chScanResult {
	if s == nil || s.dir == "" {
		return chScanResult{mode: model.WorkbookEngineModeDisabled}
	}
	if acquireMatch {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return chScanResult{mode: model.WorkbookEngineModeDisabled}
		}
	}

	warnKeys := make(map[string]struct{})
	recordWarn := func(entry, reason string) {
		warnKeys[formatWorkbookWarningKey(model.WorkbookEngineClickHouse, entry, reason)] = struct{}{}
	}
	defer func() {
		s.warnings.sync(warnKeys)
	}()

	info, err := os.Lstat(s.dir)
	if err != nil {
		recordWarn("<root>", "root_unavailable")
		return chScanResult{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		recordWarn("<root>", "root_symlink_rejected")
		return chScanResult{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
	}
	if !info.IsDir() {
		recordWarn("<root>", "root_not_directory")
		return chScanResult{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
	}
	singleMode := chIsSingleDir(s.dir)
	mode := model.WorkbookEngineModeMulti
	if singleMode {
		mode = model.WorkbookEngineModeSingle
	}
	if info.Mode().Perm()&0022 != 0 {
		recordWarn("<root>", "insecure_root_permissions")
		return chScanResult{mode: mode, invalidFileCount: 1}
	}
	dirFile, err := os.Open(s.dir)
	if err != nil {
		recordWarn("<root>", "root_unreadable")
		return chScanResult{mode: mode, invalidFileCount: 1}
	}
	defer dirFile.Close()
	openedDir, err := dirFile.Stat()
	if err != nil || !os.SameFile(info, openedDir) {
		recordWarn("<root>", "root_identity_mismatch")
		return chScanResult{mode: mode, invalidFileCount: 1}
	}

	if singleMode {
		lock, a, caData, reason, err := acquireCHSubdir(s.dir)
		if err != nil {
			if reason == "lease_locked" {
				return chScanResult{mode: model.WorkbookEngineModeSingle}
			}
			recordWarn("<root>", reason)
			return chScanResult{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
		}
		res := chScanResult{
			mode:    model.WorkbookEngineModeSingle,
			targets: map[uint64]chApproval{a.TargetID: a},
		}
		if acquireMatch && a.TargetID == targetID {
			release, ok := s.trackLock(lock)
			if ok {
				res.lease = &chTargetLease{dir: s.dir, approval: a, ca: caData, release: release}
			}
		} else {
			_ = lock.Close()
		}
		return res
	}

	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		recordWarn("<root>", "root_read_error")
		return chScanResult{mode: model.WorkbookEngineModeMulti, invalidFileCount: 1}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})

	type parsedSubdir struct {
		name     string
		subdir   string
		approval chApproval
	}
	var (
		parsed          = make([]parsedSubdir, 0, min(len(entries), model.WorkbookEngineMaxTargets))
		invalidCount    = 0
		scannedDirs     = 0
		matchedLock     *flock.Flock
		matchedDir      string
		matchedApproval chApproval
		matchedCA       []byte
	)
	defer func() {
		if matchedLock != nil {
			_ = matchedLock.Close()
		}
	}()

	for _, entry := range entries {
		name := entry.Name()
		subPath := filepath.Join(s.dir, name)
		fi, err := os.Lstat(subPath)
		if err != nil {
			recordWarn(name, "entry_unavailable")
			invalidCount++
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			recordWarn(name, "symlink_rejected")
			invalidCount++
			continue
		}
		if !fi.IsDir() {
			continue
		}
		scannedDirs++
		if scannedDirs > workbookEngineMaxScanEntries {
			recordWarn(name, "scan_cap_exceeded")
			invalidCount++
			continue
		}
		lock, a, caData, reason, err := acquireCHSubdir(subPath)
		if err != nil {
			if reason != "lease_locked" {
				recordWarn(name, reason)
				invalidCount++
			}
			continue
		}
		parsed = append(parsed, parsedSubdir{name: name, subdir: subPath, approval: a})
		if acquireMatch && matchedLock == nil && a.TargetID == targetID {
			matchedLock = lock
			matchedDir = subPath
			matchedApproval = a
			matchedCA = caData
		} else {
			_ = lock.Close()
		}
	}

	counts := make(map[uint64]int, len(parsed))
	for _, p := range parsed {
		counts[p.approval.TargetID]++
	}
	targets := make(map[uint64]chApproval, min(len(parsed), model.WorkbookEngineMaxTargets))
	for _, p := range parsed {
		if counts[p.approval.TargetID] > 1 {
			recordWarn(p.name, "duplicate_target_id")
			invalidCount++
			continue
		}
		if len(targets) >= model.WorkbookEngineMaxTargets {
			recordWarn(p.name, "target_cap_exceeded")
			invalidCount++
			continue
		}
		targets[p.approval.TargetID] = p.approval
	}

	res := chScanResult{
		mode:             model.WorkbookEngineModeMulti,
		targets:          targets,
		invalidFileCount: invalidCount,
	}
	if acquireMatch && matchedLock != nil {
		if _, admitted := targets[matchedApproval.TargetID]; admitted {
			lock := matchedLock
			matchedLock = nil
			release, ok := s.trackLock(lock)
			if ok {
				res.lease = &chTargetLease{
					dir:      matchedDir,
					approval: matchedApproval,
					ca:       matchedCA,
					release:  release,
				}
			}
		}
	}
	return res
}

func (s *CHPreview) acquireTarget(targetID uint64) (*chTargetLease, error) {
	if s == nil || s.dir == "" || targetID == 0 {
		return nil, ErrQueryNotAllowed
	}
	res := s.scanRoot(targetID, true)
	if res.lease == nil {
		return nil, ErrQueryNotAllowed
	}
	return res.lease, nil
}

// Diagnostics returns a metadata-only runtime configuration summary for the
// ClickHouse workbook engine. It never exposes host paths, filenames, secrets,
// or CA PEM material.
func (s *CHPreview) Diagnostics() model.WorkbookEngineDiagnostic {
	res := s.scanRoot(0, false)
	targets := make([]model.WorkbookEngineTargetSummary, 0, len(res.targets))
	for _, a := range res.targets {
		targets = append(targets, model.WorkbookEngineTargetSummary{
			TargetID:      a.TargetID,
			Environment:   a.Environment,
			CredentialRef: a.CredentialRef,
			Capabilities:  a.capabilities(),
		})
	}
	return model.WorkbookEngineDiagnostic{
		Engine:            model.WorkbookEngineClickHouse,
		Mode:              res.mode,
		InvalidFileCount:  res.invalidFileCount,
		ConfiguredTargets: sortWorkbookTargetSummaries(targets),
	}
}

func (s *CHPreview) approval(target model.QueryTarget, user uint64) (chApproval, error) {
	var a chApproval
	data, err := os.ReadFile(filepath.Join(s.dir, "active.json"))
	if err != nil {
		return a, ErrQueryNotAllowed
	}
	parsed, _, _, ok := parseCHApproval(data)
	if !ok || !chMatchTargetUser(parsed, target, user) {
		return a, ErrQueryNotAllowed
	}
	return parsed, nil
}

func isApprovedNonProduction(env string) bool {
	return slices.Contains([]string{"Staging", "Development", "Test"}, env)
}

// ApplyWorksheetActions advertises Run only for a separately approved worksheet table
// and a bound credential. Execute always repeats these checks under its own lease.
func (s *CHPreview) ApplyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) {
	s.applyWorksheetActions(ctx, target, user)
}

func (s *CHPreview) applyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) chApproval {
	if target.ConnectionContext.Engine != "clickhouse" {
		return chApproval{}
	}
	lease, err := s.acquireTarget(target.ResourceID)
	if err != nil {
		return chApproval{}
	}
	defer lease.Close()
	a := lease.approval
	if !chMatchTargetUser(a, *target, user) {
		return chApproval{}
	}
	target.AvailableActions.ClickHousePreview = true
	for _, table := range a.Tables {
		if !table.Worksheet {
			continue
		}
		if _, err := s.password(ctx, *target, a); err != nil {
			return chApproval{}
		}
		target.ClickHouseGeneration = chGeneration(a, lease.ca)
		target.AvailableActions.Run = true
		target.AvailableActions.SaveSheet = true
		target.AvailableActions.Explain = true
		// The shared grid checks every disclosed cell before serializing the current page.
		target.AvailableActions.Export = true
		target.AvailableActions.ClickHousePaging = true
		target.Readiness = model.ReadinessReady
		target.MissingFields = []string{}
		target.Governance.ExecutionEnabled = true
		target.Governance.SafetyState = model.SafetyStateReadonlySandboxEnabled
		target.Governance.CredentialState = string(model.QueryCredentialRuntimeSecretResolved)
		target.Governance.SafetyNote = "Approved read-only ClickHouse worksheet"
		target.Governance.PolicyNotes = []string{"Non-production, single-table queries only"}
		return a
	}
	return chApproval{}
}
func chGeneration(a chApproval, ca []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(a.generation), ca...)))
}

func chCredentialURL(secret, address string) (*url.URL, error) {
	u, err := url.Parse(secret)
	if err != nil || u.Scheme != "clickhouses" || u.Host != address || u.User == nil || !chIdentifier.MatchString(u.User.Username()) || !chIdentifier.MatchString(strings.TrimPrefix(u.Path, "/")) || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, ErrQueryNotAllowed
	}
	if pw, ok := u.User.Password(); !ok || pw == "" {
		return nil, ErrQueryNotAllowed
	}
	return u, nil
}

func (s *CHPreview) password(ctx context.Context, target model.QueryTarget, a chApproval) (string, error) {
	meta, err := s.execution.executions.GetCredential(ctx, target.ResourceID, "")
	if err != nil || !meta.Enabled || meta.EnvironmentPolicy != model.QueryEnvPolicyNonProdOnly || meta.Engine != "clickhouse" || meta.CredentialRef != a.CredentialRef {
		return "", ErrQueryNotAllowed
	}
	secret, err := s.execution.credentials.Resolve(ctx, a.CredentialRef)
	if err != nil {
		return "", ErrQueryNotAllowed
	}
	u, err := chCredentialURL(secret, a.Address)
	if err != nil || u.Path != "/"+a.Database || u.User.Username() != a.User {
		return "", ErrQueryNotAllowed
	}
	password, _ := u.User.Password()
	return password, nil
}

func (s *CHPreview) sessionWithLease(ctx context.Context, lease *chTargetLease, target model.QueryTarget, user uint64, fn func(ch.Conn, chApproval, chCatalog) error) error {
	if lease == nil {
		return ErrQueryNotAllowed
	}
	a := lease.approval
	if !chMatchTargetUser(a, target, user) {
		return ErrQueryNotAllowed
	}
	password, err := s.password(ctx, target, a)
	if err != nil {
		return err
	}
	t := target.ConnectionContext
	ca := lease.ca
	roots := x509.NewCertPool()
	if len(ca) == 0 || !roots.AppendCertsFromPEM(ca) {
		return ErrQueryNotAllowed
	}
	a.generation = chGeneration(a, ca)
	serverName := a.tlsServerName(t.Host)
	var (
		conn    ch.Conn
		release func()
	)
	if s.poolCache != nil {
		conn, release, err = s.poolCache.AcquireClickHouse(a.Address, a.Database, a.User, password, serverName, ca)
		if err != nil {
			if errors.Is(err, ErrQueryNotAllowed) {
				return ErrQueryNotAllowed
			}
			return ErrQueryBackendFailure
		}
	} else {
		conn, err = ch.Open(&ch.Options{Addr: []string{a.Address}, Auth: ch.Auth{Database: a.Database, Username: a.User, Password: password}, TLS: &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12}, MaxOpenConns: 1, MaxIdleConns: 1, DialTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, BlockBufferSize: 1, MaxCompressionBuffer: 1 << 20})
		if err != nil {
			return ErrQueryBackendFailure
		}
		release = func() { _ = conn.Close() }
	}
	defer release()
	wire := chQueryContext{ctx}
	var ready uint8
	// Refuse accounts without server-side query budgets before reading any table data.
	err = conn.QueryRow(wire, `SELECT toUInt8(currentUser()=? AND currentDatabase()=? AND getSetting('readonly') = 1
        AND getSetting('allow_ddl') = 0 AND getSetting('max_execution_time') BETWEEN 0.001 AND 5
        AND getSetting('max_result_rows') BETWEEN 1 AND 4096 AND getSetting('max_result_bytes') BETWEEN 1 AND 1048576
        AND getSetting('max_rows_to_read') BETWEEN 1 AND 100000 AND getSetting('max_memory_usage') BETWEEN 1 AND 134217728
        AND getSetting('result_overflow_mode') = 'throw' AND getSetting('read_overflow_mode') = 'throw'
        AND getSetting('timeout_overflow_mode') = 'throw')`, a.User, a.Database).Scan(&ready)
	if err != nil {
		if s.poolCache != nil {
			s.poolCache.EvictClickHouse(a.Address, a.Database, a.User, password, serverName, ca)
		}
		return ErrQueryBackendFailure
	}
	if ready != 1 {
		return ErrQueryNotAllowed
	}
	catalog, err := s.catalog(wire, conn, a)
	if err != nil {
		return err
	}
	return fn(conn, a, catalog)
}

func (s *CHPreview) catalog(ctx context.Context, conn ch.Conn, a chApproval) (chCatalog, error) {
	cat := chCatalog{tables: []CHPreviewTable{}, types: map[string]map[string]string{}, modes: map[string]map[string]model.ResultDisclosureMode{}}
	policies, err := s.policies.ListByTarget(ctx, a.TargetID)
	if err != nil {
		return cat, ErrQueryBackendFailure
	}
	names := make([]string, 0, len(a.Tables))
	for name := range a.Tables {
		names = append(names, name)
		cat.modes[name] = map[string]model.ResultDisclosureMode{}
		cat.types[name] = map[string]string{}
	}
	for _, p := range policies {
		if p.TargetResourceID == a.TargetID && p.DatabaseName == a.Database && p.SchemaName == "" && cat.modes[p.ObjectName] != nil && p.Mode.Validate() == nil {
			cat.modes[p.ObjectName][p.ColumnName] = p.Mode
		}
	}
	rows, err := conn.Query(ctx, `SELECT t.name,toString(t.uuid),t.engine,c.name,c.type,c.default_kind FROM system.tables AS t INNER JOIN system.columns AS c ON (t.database,t.name)=(c.database,c.table) WHERE t.database=? AND t.name IN (?) ORDER BY t.name,c.position`, a.Database, names)
	if err != nil {
		return cat, ErrQueryBackendFailure
	}
	defer rows.Close()
	for rows.Next() {
		var table, id, engine, col, typ, kind string
		if err := rows.Scan(&table, &id, &engine, &col, &typ, &kind); err != nil {
			return cat, ErrQueryBackendFailure
		}
		approved, ok := a.Tables[table]
		if !ok || approved.UUID != id || engine != "MergeTree" {
			return cat, ErrQueryDisclosureBlocked
		}
		if kind == "" && slices.Contains(approved.Columns, col) && cat.modes[table][col] != "" && (chTemporal(typ) || slices.Contains([]string{"UInt32", "UInt64", "String", "Nullable(String)"}, typ)) {
			cat.types[table][col] = typ
		}
	}
	if rows.Err() != nil {
		return cat, ErrQueryBackendFailure
	}
	sort.Strings(names)
	for _, name := range names {
		table := CHPreviewTable{Name: name, Worksheet: a.Tables[name].Worksheet}
		for _, col := range a.Tables[name].Columns {
			if cat.types[name][col] != "" {
				table.Columns = append(table.Columns, col)
				if chTemporal(cat.types[name][col]) && cat.modes[name][col] == model.ResultDisclosureRawCopyAllowed && slices.Contains(a.Tables[name].DailyCountColumns, col) {
					table.DailyCountColumns = append(table.DailyCountColumns, col)
				}
			}
		}
		if len(table.Columns) > 0 {
			cat.tables = append(cat.tables, table)
		}
	}
	return cat, nil
}

func (s *CHPreview) Catalog(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64) (*CHPreviewCatalog, error) {
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.execution.access.findTarget(ctx, targetID)
	if err != nil {
		return nil, ErrQueryTargetNotFound
	}
	if identity.PersonalOwnerID != 0 {
		if !eligiblePersonalTarget(target, false) {
			return nil, ErrQueryNotAllowed
		}
		return readPersonalMetadata(ctx, s.execution, identity, target, auditCHCatalog, func(ctx context.Context) (*CHPreviewCatalog, error) {
			return s.readCatalog(ctx, target, user)
		})
	}
	return s.readCatalog(ctx, target, user)
}

func (s *CHPreview) readCatalog(ctx context.Context, target model.QueryTarget, user uint64) (*CHPreviewCatalog, error) {
	var catalog *CHPreviewCatalog
	lease, err := s.acquireTarget(target.ResourceID)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	err = s.sessionWithLease(ctx, lease, target, user, func(_ ch.Conn, a chApproval, c chCatalog) error {
		catalog = &CHPreviewCatalog{Generation: a.generation, Tables: c.tables}
		return nil
	})
	return catalog, err
}

func (s *CHPreview) Preview(ctx context.Context, user, id uint64, req CHPreviewRequest) (json.RawMessage, error) {
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.execution.access.findTarget(attempt, id)
	if err != nil {
		return nil, ErrQueryTargetNotFound
	}
	if target.ConnectionContext.Engine != "clickhouse" {
		return nil, ErrQueryNotAllowed
	}
	started := time.Now()
	rec := model.QueryExecutionRecord{TargetResourceID: id, ActorUserID: user, Engine: "clickhouse"}
	var payload json.RawMessage
	var count int
	lease, err := s.acquireTarget(target.ResourceID)
	if err == nil {
		defer lease.Close()
		err = s.sessionWithLease(attempt, lease, target, user, func(conn ch.Conn, a chApproval, c chCatalog) error {
			rec.DatabaseName = a.Database
			if req.Generation != a.generation {
				return ErrQueryNotAllowed
			}
			if req.DailyCountColumn != "" {
				if req.Columns != nil || req.Limit != 0 {
					return ErrQueryValidationFailed
				}
				releaseLimit, ok := s.acquireRunLimit(target.ResourceID, user, a)
				if !ok {
					return ErrQueryRateLimited
				}
				defer releaseLimit()
				var err error
				unregister := s.execution.registerActiveQuery(ctx, target, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: user}, a.Database, "", cancel)
				defer unregister()
				payload, count, err = chDailyCounts(attempt, conn, a, c, req, s.execution.clock.Now().UTC(), &rec)
				unregister()
				return err
			}
			if req.Limit < 1 || req.Limit > 20 || len(req.Columns) == 0 || len(req.Columns) > 8 {
				return ErrQueryValidationFailed
			}
			seen := map[string]bool{}
			var plan DisclosurePlan
			var columns []model.QueryResultColumn
			var projection []string
			for _, name := range req.Columns {
				typ := c.types[req.Table][name]
				if typ == "" {
					return ErrQueryDisclosureBlocked
				}
				if seen[name] {
					return ErrQueryValidationFailed
				}
				seen[name] = true
				mode := c.modes[req.Table][name]
				plan.Columns = append(plan.Columns, ColumnDisclosure{Mode: mode, CopyAllowed: mode == model.ResultDisclosureRawCopyAllowed})
				columns = append(columns, model.QueryResultColumn{Name: name, DatabaseType: typ, Nullable: typ == "Nullable(String)"})
				projection = append(projection, "`"+name+"`")
			}
			releaseLimit, ok := s.acquireRunLimit(target.ResourceID, user, a)
			if !ok {
				return ErrQueryRateLimited
			}
			defer releaseLimit()
			query := fmt.Sprintf("SELECT %s FROM `%s`.`%s` LIMIT %d", strings.Join(projection, ","), a.Database, req.Table, req.Limit)
			unregister := s.execution.registerActiveQuery(ctx, target, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: user}, a.Database, "", cancel)
			defer unregister()
			values, readErr := readCHProjection(attempt, conn, query, req.Limit, columns, &rec)
			unregister()
			if readErr != nil {
				return readErr
			}
			cols, values, err := s.execution.disclosure.Apply(plan, columns, values)
			if err != nil {
				return ErrQueryDisclosureBlocked
			}
			encoded, err := json.Marshal(chPreviewResult{Columns: cols, Rows: values})
			if err != nil {
				return ErrQueryBackendFailure
			}
			if len(encoded) > 64<<10 {
				return ErrQueryResultTooLarge
			}
			payload = encoded
			count = len(values)
			return nil
		})
	}
	if err != nil && attempt.Err() != nil {
		err = attempt.Err()
	}
	_, err = s.finishAttempt(ctx, rec, started, count, err)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

func (s *CHPreview) finishAttempt(ctx context.Context, rec model.QueryExecutionRecord, started time.Time, count int, err error) (uint64, error) {
	rec.DurationMs = time.Since(started).Milliseconds()
	rec.RowCount = count
	rec.Status = model.QueryExecutionSuccess
	if err != nil {
		var valueErr *TemplateValueValidationError
		switch {
		case errors.As(err, &valueErr):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "validation_failed"
		case errors.Is(err, ErrQuerySavedStatementNotFound):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "saved_statement_not_found"
		case errors.Is(err, ErrQueryNotAllowed):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "query_not_allowed"
		case errors.Is(err, ErrQueryPageOutOfRange):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "page_out_of_range"
		case errors.Is(err, ErrQueryValidationFailed):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "validation_failed"
		case errors.Is(err, context.Canceled):
			rec.Status = model.QueryExecutionCancelled
			rec.ErrorCode = "query_canceled"
		default:
			rec.Status, err, rec.ErrorCode, rec.ErrorMessage = classifyExecutorError(err)
		}
	}
	id, saveErr := s.execution.persistEvidencePair(ctx, rec, executionEvidenceQuery)
	if saveErr != nil {
		return 0, ErrQueryBackendFailure
	}
	return id, err
}

func readCHProjection(ctx context.Context, conn ch.Conn, query string, limit int, columns []model.QueryResultColumn, rec *model.QueryExecutionRecord) ([][]any, error) {
	wire := ch.Context(chQueryContext{ctx}, ch.WithQueryID(uuid.NewString()))
	rec.RemoteState = model.QueryExecutionRemoteUnknown
	rows, err := conn.Query(wire, query)
	if err != nil {
		return nil, chTargetError(err, rec)
	}
	defer rows.Close()
	types := rows.ColumnTypes()
	names := rows.Columns()
	if len(names) != len(columns) || len(types) != len(columns) {
		return nil, ErrQueryDisclosureBlocked
	}
	ptr := make([]any, len(columns))
	for i, col := range columns {
		if names[i] != col.Name || types[i].DatabaseTypeName() != col.DatabaseType {
			return nil, ErrQueryDisclosureBlocked
		}
		switch col.DatabaseType {
		case "UInt32":
			ptr[i] = new(uint32)
		case "UInt64":
			ptr[i] = new(uint64)
		case "Float64":
			ptr[i] = new(float64)
		case "Date":
			ptr[i] = new(time.Time)
		case "String":
			ptr[i] = new(string)
		case "Nullable(String)":
			ptr[i] = new(*string)
		default:
			if !chTimestamp(col.DatabaseType) {
				return nil, ErrQueryDisclosureBlocked
			}
			ptr[i] = new(time.Time)
		}
	}
	values := [][]any{}
	for rows.Next() {
		if len(values) >= limit {
			return nil, ErrQueryResultTooLarge
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, ErrQueryBackendFailure
		}
		row := make([]any, len(columns))
		for i, v := range ptr {
			var text *string
			switch p := v.(type) {
			case *uint32:
				row[i] = *p
			case *uint64:
				row[i] = strconv.FormatUint(*p, 10)
			case *float64:
				if math.IsNaN(*p) || math.IsInf(*p, 0) {
					row[i] = nil
				} else {
					row[i] = *p
				}
			case *time.Time:
				if columns[i].DatabaseType == "Date" {
					row[i] = p.Format(time.DateOnly)
				} else {
					row[i] = p.UTC().Format(time.RFC3339)
				}
			case *string:
				text = p
			case **string:
				text = *p
			}
			if text != nil {
				if len(*text) > 1024 || !utf8.ValidString(*text) {
					return nil, ErrQueryResultTooLarge
				}
				row[i] = strings.Clone(*text)
			}
		}
		values = append(values, row)
	}
	if err := rows.Err(); err != nil {
		return nil, chTargetError(err, rec)
	}
	if err := rows.Close(); err != nil {
		return nil, chTargetError(err, rec)
	}
	rec.RemoteState = model.QueryExecutionRemoteCompleted
	return values, nil
}

func chTargetError(err error, rec *model.QueryExecutionRecord) error {
	var ex *ch.Exception
	if errors.As(err, &ex) {
		rec.RemoteState = model.QueryExecutionRemoteStopped
		switch ex.Code {
		case 159:
			return context.DeadlineExceeded
		case 158, 396, 241:
			return ErrQueryResultTooLarge
		case 497:
			return ErrQueryNotAllowed
		}
	}
	return ErrQueryBackendFailure
}
