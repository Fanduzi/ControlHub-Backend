package service

import (
	"cmp"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/fan/controlhub/internal/model"
)

const workbookEngineMaxScanEntries = 256

// workbookWarningLog emits sanitized workbook configuration warnings once per
// active (engine, entryBasename, reason) key so hot-reloading per-request scans
// never flood logs or leak host paths, credentials, or CA material.
type workbookWarningLog struct {
	mu     sync.Mutex
	active map[string]struct{}
}

func (l *workbookWarningLog) sync(current map[string]struct{}) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(current) == 0 {
		l.active = nil
		return
	}
	if l.active == nil {
		l.active = make(map[string]struct{}, len(current))
	}
	for key := range l.active {
		if _, ok := current[key]; !ok {
			delete(l.active, key)
		}
	}
	for key := range current {
		if _, already := l.active[key]; !already {
			l.active[key] = struct{}{}
			log.Printf("workbook-engine warning: %s", key)
		}
	}
}

func formatWorkbookWarningKey(engine model.WorkbookEngineName, entry, reason string) string {
	cleanEntry := filepath.Base(entry)
	if entry == "<root>" || cleanEntry == "." || cleanEntry == string(filepath.Separator) {
		cleanEntry = "<root>"
	}
	return "engine=" + string(engine) + " entry=" + cleanEntry + " reason=" + reason
}

func validWorkbookHostPort(addr string) (string, int, bool) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return "", 0, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, false
	}
	if net.JoinHostPort(host, strconv.Itoa(port)) != addr {
		return "", 0, false
	}
	return host, port, true
}

func readRegularBoundedFile(path string, maxBytes int64) ([]byte, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "file_unavailable", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "symlink_rejected", ErrQueryNotAllowed
	}
	if !info.Mode().IsRegular() {
		return nil, "not_regular_file", ErrQueryNotAllowed
	}
	if info.Mode().Perm()&0022 != 0 {
		return nil, "insecure_permissions", ErrQueryNotAllowed
	}
	if info.Size() > maxBytes {
		return nil, "file_too_large", ErrQueryNotAllowed
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "file_unreadable", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, "file_identity_mismatch", ErrQueryNotAllowed
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, "file_read_error", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "file_too_large", ErrQueryNotAllowed
	}
	return data, "", nil
}

type jsonApprovalSnapshot[T any] struct {
	mode             model.WorkbookEngineMode
	targets          map[uint64]T
	invalidFileCount int
}

func loadJSONApprovalSet[T any](
	engine model.WorkbookEngineName,
	rootPath string,
	maxBytes int64,
	parse func([]byte) (T, uint64, string, bool),
	warnings *workbookWarningLog,
) jsonApprovalSnapshot[T] {
	if rootPath == "" {
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeDisabled}
	}
	warnKeys := make(map[string]struct{})
	recordWarn := func(entry, reason string) {
		warnKeys[formatWorkbookWarningKey(engine, entry, reason)] = struct{}{}
	}
	defer func() {
		warnings.sync(warnKeys)
	}()

	info, err := os.Lstat(rootPath)
	if err != nil {
		recordWarn("<root>", "root_unavailable")
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		recordWarn("<root>", "root_symlink_rejected")
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
	}
	if !info.IsDir() {
		parent, err := os.Lstat(filepath.Dir(rootPath))
		if err != nil || !parent.IsDir() || parent.Mode().Perm()&0022 != 0 {
			recordWarn("<root>", "insecure_parent_directory")
			return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
		}
		data, reason, err := readRegularBoundedFile(rootPath, maxBytes)
		if err != nil {
			recordWarn(filepath.Base(rootPath), reason)
			return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
		}
		val, targetID, parseReason, ok := parse(data)
		if !ok {
			recordWarn(filepath.Base(rootPath), parseReason)
			return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeSingle, invalidFileCount: 1}
		}
		return jsonApprovalSnapshot[T]{
			mode:    model.WorkbookEngineModeSingle,
			targets: map[uint64]T{targetID: val},
		}
	}

	if info.Mode().Perm()&0022 != 0 {
		recordWarn("<root>", "insecure_root_permissions")
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeMulti, invalidFileCount: 1}
	}
	dirFile, err := os.Open(rootPath)
	if err != nil {
		recordWarn("<root>", "root_unreadable")
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeMulti, invalidFileCount: 1}
	}
	defer dirFile.Close()
	openedDir, err := dirFile.Stat()
	if err != nil || !os.SameFile(info, openedDir) {
		recordWarn("<root>", "root_identity_mismatch")
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeMulti, invalidFileCount: 1}
	}
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		recordWarn("<root>", "root_read_error")
		return jsonApprovalSnapshot[T]{mode: model.WorkbookEngineModeMulti, invalidFileCount: 1}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})

	type parsedEntry struct {
		name     string
		targetID uint64
		val      T
	}
	parsed := make([]parsedEntry, 0, min(len(entries), model.WorkbookEngineMaxTargets))
	invalidCount := 0
	scannedJSON := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		scannedJSON++
		if scannedJSON > workbookEngineMaxScanEntries {
			recordWarn(name, "scan_cap_exceeded")
			invalidCount++
			continue
		}
		data, reason, err := readRegularBoundedFile(filepath.Join(rootPath, name), maxBytes)
		if err != nil {
			recordWarn(name, reason)
			invalidCount++
			continue
		}
		val, targetID, parseReason, ok := parse(data)
		if !ok {
			recordWarn(name, parseReason)
			invalidCount++
			continue
		}
		parsed = append(parsed, parsedEntry{name: name, targetID: targetID, val: val})
	}

	counts := make(map[uint64]int, len(parsed))
	for _, p := range parsed {
		counts[p.targetID]++
	}
	targets := make(map[uint64]T, min(len(parsed), model.WorkbookEngineMaxTargets))
	for _, p := range parsed {
		if counts[p.targetID] > 1 {
			recordWarn(p.name, "duplicate_target_id")
			invalidCount++
			continue
		}
		if len(targets) >= model.WorkbookEngineMaxTargets {
			recordWarn(p.name, "target_cap_exceeded")
			invalidCount++
			continue
		}
		targets[p.targetID] = p.val
	}
	return jsonApprovalSnapshot[T]{
		mode:             model.WorkbookEngineModeMulti,
		targets:          targets,
		invalidFileCount: invalidCount,
	}
}

func sortWorkbookTargetSummaries(items []model.WorkbookEngineTargetSummary) []model.WorkbookEngineTargetSummary {
	if items == nil {
		return []model.WorkbookEngineTargetSummary{}
	}
	slices.SortFunc(items, func(a, b model.WorkbookEngineTargetSummary) int {
		return cmp.Compare(a.TargetID, b.TargetID)
	})
	return items
}
