package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
)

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

	limits            worksheetRunLimits
	managed           bool
	managedVersion    uint64
	environmentPolicy model.QueryEnvironmentPolicy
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

var chIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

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
	if t.Engine != "clickhouse" || a.Environment != t.Environment || a.TargetID != target.ResourceID {
		return false
	}
	if a.managed {
		if !workbookEnvironmentPolicyAllows(a.environmentPolicy, t.Environment) {
			return false
		}
	} else if !isApprovedNonProduction(t.Environment) {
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
	return s.acquireTargetContext(context.Background(), targetID)
}

func (s *CHPreview) acquireTargetContext(ctx context.Context, targetID uint64) (*chTargetLease, error) {
	if s == nil || targetID == 0 {
		return nil, ErrQueryNotAllowed
	}
	if s.managedStore != nil {
		qCtx, cancel := workbookManagedContext(ctx)
		rows, err := s.managedStore.ListWorkbookEngineConfigsByEngine(qCtx, model.WorkbookEngineTypeClickHouse)
		cancel()
		if err != nil {
			// Fail closed: never fall back to file approvals when DB revocation state cannot be read.
			return nil, ErrQueryNotAllowed
		}
		for _, rec := range rows {
			if rec.ResourceID != targetID {
				continue
			}
			// Any DB-managed row for targetID overrides file approvals (even when disabled/archived).
			if a, ca, ok := managedCHApprovalFromConfig(rec); ok {
				return &chTargetLease{approval: a, ca: ca, release: func() {}}, nil
			}
			return nil, ErrQueryNotAllowed
		}
	}
	if s.dir == "" {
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
	return s.DiagnosticsContext(context.Background())
}

// DiagnosticsContext returns metadata-only ClickHouse workbook diagnostics
// combining file-based and DB-managed targets.
func (s *CHPreview) DiagnosticsContext(ctx context.Context) model.WorkbookEngineDiagnostic {
	if s == nil {
		return model.WorkbookEngineDiagnostic{
			Engine:            model.WorkbookEngineClickHouse,
			Mode:              model.WorkbookEngineModeDisabled,
			ConfiguredTargets: []model.WorkbookEngineTargetSummary{},
		}
	}
	res := s.scanRoot(0, false)
	merged := make(map[uint64]chApproval, len(res.targets))
	for id, a := range res.targets {
		merged[id] = a
	}
	if s.managedStore != nil {
		qCtx, cancel := workbookManagedContext(ctx)
		rows, err := s.managedStore.ListWorkbookEngineConfigsByEngine(qCtx, model.WorkbookEngineTypeClickHouse)
		cancel()
		if err != nil {
			// Fail closed: do not advertise file approvals when DB revocation state cannot be read.
			merged = nil
		} else {
			for _, rec := range rows {
				// Any DB-managed row for a resource overrides file approval (even when disabled/archived).
				delete(merged, rec.ResourceID)
				if a, _, ok := managedCHApprovalFromConfig(rec); ok {
					merged[a.TargetID] = a
				}
			}
		}
	}
	mode := res.mode
	if mode == model.WorkbookEngineModeDisabled && len(merged) > 0 {
		mode = model.WorkbookEngineModeMulti
	}
	targets := make([]model.WorkbookEngineTargetSummary, 0, len(merged))
	for _, a := range merged {
		targets = append(targets, model.WorkbookEngineTargetSummary{
			TargetID:      a.TargetID,
			Environment:   a.Environment,
			CredentialRef: a.CredentialRef,
			Capabilities:  a.capabilities(),
		})
	}
	return model.WorkbookEngineDiagnostic{
		Engine:            model.WorkbookEngineClickHouse,
		Mode:              mode,
		InvalidFileCount:  res.invalidFileCount,
		ConfiguredTargets: capWorkbookTargetSummaries(targets),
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

func chGeneration(a chApproval, ca []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(a.generation), ca...)))
}
