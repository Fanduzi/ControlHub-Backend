package agentbridge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// NewWorkspaceRegistry validates, resolves symlinks for, and deduplicates
// authorized workspace directories, assigning opaque ws-N IDs and basename labels.
func NewWorkspaceRegistry(rawPaths []string) (*WorkspaceRegistry, error) {
	reg := &WorkspaceRegistry{
		ordered: make([]workspaceEntry, 0, len(rawPaths)),
		byID:    make(map[string]workspaceEntry, len(rawPaths)),
	}
	seenDirs := make(map[string]struct{}, len(rawPaths))

	for _, raw := range rawPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, errors.New("workspace path must not be empty")
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace %q: %w", trimmed, err)
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("resolve symlinks for workspace %q: %w", trimmed, err)
		}
		resolved = filepath.Clean(resolved)
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("stat workspace %q: %w", trimmed, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("workspace %q is not a directory", trimmed)
		}
		if _, dup := seenDirs[resolved]; dup {
			continue
		}
		seenDirs[resolved] = struct{}{}

		label := filepath.Base(resolved)
		if label == "" || label == "." || label == string(filepath.Separator) {
			label = "workspace"
		}
		id := fmt.Sprintf("ws-%d", len(reg.ordered)+1)
		entry := workspaceEntry{
			info: WorkspaceInfo{
				ID:    id,
				Label: label,
			},
			dir: resolved,
		}
		reg.ordered = append(reg.ordered, entry)
		reg.byID[id] = entry
	}
	return reg, nil
}

// List returns the public {id, label} list exposed to the browser (never nil).
func (r *WorkspaceRegistry) List() []WorkspaceInfo {
	if r == nil || len(r.ordered) == 0 {
		return []WorkspaceInfo{}
	}
	out := make([]WorkspaceInfo, len(r.ordered))
	for i, entry := range r.ordered {
		out[i] = entry.info
	}
	return out
}

// Resolve looks up an opaque workspaceId and returns its canonical directory.
// If workspaceId is empty, it allocates a clean empty per-session temp directory
// and returns ephemeral=true so the caller cleans it up when the session closes.
func (r *WorkspaceRegistry) Resolve(workspaceID string) (dir string, ephemeral bool, err error) {
	if workspaceID == "" {
		tmpDir, mkErr := os.MkdirTemp("", "controlhub-agent-ws-*")
		if mkErr != nil {
			return "", false, fmt.Errorf("create ephemeral session workspace: %w", mkErr)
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
	return entry.dir, false, nil
}
