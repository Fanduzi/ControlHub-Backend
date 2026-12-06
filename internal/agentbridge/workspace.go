package agentbridge

import (
	"fmt"
	"os"
	"path/filepath"
	"unicode"
	"unicode/utf8"
)

type workspaceEntry struct {
	info WorkspaceInfo
	dir  string
}

// WorkspaceRegistry holds the canonicalized, deduplicated allowlist of
// local directories authorized via --workspace flags.
type WorkspaceRegistry struct {
	ordered []workspaceEntry
	byID    map[string]workspaceEntry
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// NewWorkspaceRegistry validates, resolves symlinks for, and deduplicates
// authorized workspace directories, assigning opaque ws-N IDs and basename labels.
func NewWorkspaceRegistry(rawPaths []string) (*WorkspaceRegistry, error) {
	reg := &WorkspaceRegistry{
		ordered: make([]workspaceEntry, 0, len(rawPaths)),
		byID:    make(map[string]workspaceEntry, len(rawPaths)),
	}
	seen := make(map[string]struct{}, len(rawPaths))

	for _, raw := range rawPaths {
		if raw == "" || !utf8.ValidString(raw) || hasControlRune(raw) {
			return nil, fmt.Errorf("invalid workspace path %q", raw)
		}
		abs, err := filepath.Abs(raw)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace %q: %w", raw, err)
		}
		resolved, err := filepath.EvalSymlinks(filepath.Clean(abs))
		if err != nil {
			return nil, fmt.Errorf("resolve symlinks for workspace %q: %w", raw, err)
		}
		resolved = filepath.Clean(resolved)
		if resolved == "" || !utf8.ValidString(resolved) || hasControlRune(resolved) {
			return nil, fmt.Errorf("workspace %q resolved to an invalid path", raw)
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("workspace %q is not an accessible directory", raw)
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}

		label := filepath.Base(resolved)
		if label == "" || label == "." || label == string(filepath.Separator) {
			label = "workspace"
		}
		id := fmt.Sprintf("ws-%d", len(reg.ordered)+1)
		entry := workspaceEntry{info: WorkspaceInfo{ID: id, Label: label}, dir: resolved}
		reg.ordered = append(reg.ordered, entry)
		reg.byID[id] = entry
	}
	return reg, nil
}

func (r *WorkspaceRegistry) List() []WorkspaceInfo {
	if r == nil || len(r.ordered) == 0 {
		return []WorkspaceInfo{}
	}
	out := make([]WorkspaceInfo, len(r.ordered))
	for i, e := range r.ordered {
		out[i] = e.info
	}
	return out
}

// Resolve looks up an opaque workspaceId or creates a clean empty per-session temp directory.
func (r *WorkspaceRegistry) Resolve(workspaceID string) (dir string, ephemeral bool, err error) {
	if workspaceID == "" {
		tmpDir, err := os.MkdirTemp("", "controlhub-agent-ws-*")
		if err != nil {
			return "", false, fmt.Errorf("create ephemeral session workspace: %w", err)
		}
		if resolved, symErr := filepath.EvalSymlinks(tmpDir); symErr == nil {
			tmpDir = filepath.Clean(resolved)
		}
		return tmpDir, true, nil
	}
	if r == nil {
		return "", false, fmt.Errorf("%w: unknown workspaceId %q", ErrBadRequest, workspaceID)
	}
	entry, ok := r.byID[workspaceID]
	if !ok {
		return "", false, fmt.Errorf("%w: unknown workspaceId %q", ErrBadRequest, workspaceID)
	}
	if info, err := os.Stat(entry.dir); err != nil || !info.IsDir() {
		return "", false, fmt.Errorf("%w: workspace %q is no longer accessible", ErrBadRequest, workspaceID)
	}
	return entry.dir, false, nil
}
