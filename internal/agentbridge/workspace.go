package agentbridge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unicode"
	"unicode/utf8"
)

type workspaceEntry struct {
	info   WorkspaceInfo
	rawAbs string
	dir    string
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
		if raw == "" || !utf8.ValidString(raw) {
			return nil, errors.New("workspace path must not be empty")
		}
		for _, r := range raw {
			if unicode.IsControl(r) {
				return nil, fmt.Errorf("workspace path %q must not contain control characters", raw)
			}
		}
		abs, err := filepath.Abs(raw)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace %q: %w", raw, err)
		}
		abs = filepath.Clean(abs)
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("resolve symlinks for workspace %q: %w", raw, err)
		}
		resolved = filepath.Clean(resolved)
		if resolved == "" || !utf8.ValidString(resolved) {
			return nil, fmt.Errorf("workspace %q resolved to an invalid path", raw)
		}
		for _, r := range resolved {
			if unicode.IsControl(r) {
				return nil, fmt.Errorf("workspace %q resolves to a path containing control characters", raw)
			}
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("stat workspace %q: %w", raw, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("workspace %q is not a directory", raw)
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
			rawAbs: abs,
			dir:    resolved,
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

type pinnedEphemeralWorkspace struct {
	dir        string
	baseName   string
	parentRoot *os.Root
	ownsParent bool
	root       *os.Root
	dirFD      *os.File
}

// Resolve looks up an opaque workspaceId, re-verifies via EvalSymlinks that it
// still resolves to the exact canonical startup directory (blocking symlink-swap
// TOCTOU), and returns its canonical path. If workspaceId is empty, it allocates
// a clean empty read-only (0o500) per-session temp directory and returns
// ephemeral=true so the caller cleans it up when the session closes.
func (r *WorkspaceRegistry) Resolve(workspaceID string) (dir string, ephemeral bool, err error) {
	dir, ephemeral, pinned, err := r.resolveSessionWorkspace(workspaceID, "", nil)
	if pinned.dirFD != nil {
		_ = pinned.dirFD.Close()
	}
	if pinned.root != nil {
		_ = pinned.root.Close()
	}
	if pinned.ownsParent && pinned.parentRoot != nil {
		_ = pinned.parentRoot.Close()
	}
	return dir, ephemeral, err
}

// resolveSessionWorkspace resolves workspaceID and, for ephemeral scratch
// workspaces (workspaceID == ""), creates the directory directly inside the
// already-pinned bridge poolRoot (when provided) via poolRoot.Mkdir/Open/
// OpenRoot without reopening the pool by pathname, hardening permissions to
// 0500 strictly via the pinned directory FD (zero path-based os.Chmod).
func (r *WorkspaceRegistry) resolveSessionWorkspace(workspaceID, poolDir string, poolRoot *os.Root) (dir string, ephemeral bool, pinned pinnedEphemeralWorkspace, err error) {
	if workspaceID == "" {
		if poolRoot != nil && poolDir != "" {
			var baseName string
			var mkErr error
			for attempt := 0; attempt < 8; attempt++ {
				baseName, mkErr = GenerateSessionID("controlhub-agent-ws-", 8)
				if mkErr != nil {
					return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("mint ephemeral workspace name: %w", mkErr)
				}
				mkErr = poolRoot.Mkdir(baseName, 0o700)
				if mkErr == nil {
					break
				}
				if !errors.Is(mkErr, os.ErrExist) {
					return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("create ephemeral session workspace: %w", mkErr)
				}
			}
			if mkErr != nil {
				return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("create ephemeral session workspace: %w", mkErr)
			}
			dirFD, openFDErr := poolRoot.Open(baseName)
			if openFDErr != nil {
				_ = removeConfinedDirEntry(poolRoot, baseName)
				return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("pin ephemeral session workspace fd: %w", openFDErr)
			}
			root, openRootErr := poolRoot.OpenRoot(baseName)
			if openRootErr != nil {
				_ = dirFD.Close()
				_ = removeConfinedDirEntry(poolRoot, baseName)
				return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("pin ephemeral session workspace root: %w", openRootErr)
			}
			if runtime.GOOS != "windows" {
				if chmodErr := dirFD.Chmod(0o500); chmodErr != nil {
					if rootChmodErr := root.Chmod(".", 0o500); rootChmodErr != nil {
						_ = dirFD.Close()
						_ = root.Close()
						_ = removeConfinedDirEntry(poolRoot, baseName)
						return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("harden ephemeral session workspace: %w", chmodErr)
					}
				}
			}
			wsDir := filepath.Join(poolDir, baseName)
			return wsDir, true, pinnedEphemeralWorkspace{
				dir:        wsDir,
				baseName:   baseName,
				parentRoot: poolRoot,
				ownsParent: false,
				root:       root,
				dirFD:      dirFD,
			}, nil
		}

		tmpDir, mkErr := os.MkdirTemp("", "controlhub-agent-ws-*")
		if mkErr != nil {
			return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("create ephemeral session workspace: %w", mkErr)
		}
		resolved, symErr := filepath.EvalSymlinks(tmpDir)
		if symErr != nil {
			_ = removeEmptyDirConfinedOnWindows(tmpDir)
			return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("canonicalize ephemeral session workspace: %w", symErr)
		}
		tmpDir = filepath.Clean(resolved)
		parentDir := filepath.Dir(tmpDir)
		baseName := filepath.Base(tmpDir)

		parentRoot, openParentErr := os.OpenRoot(parentDir)
		if openParentErr != nil {
			_ = removeEmptyDirConfinedOnWindows(tmpDir)
			return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("pin ephemeral workspace parent root: %w", openParentErr)
		}
		dirFD, openFDErr := parentRoot.Open(baseName)
		if openFDErr != nil {
			_ = removeConfinedDirEntry(parentRoot, baseName)
			_ = parentRoot.Close()
			return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("pin ephemeral session workspace fd: %w", openFDErr)
		}
		root, openRootErr := parentRoot.OpenRoot(baseName)
		if openRootErr != nil {
			_ = dirFD.Close()
			_ = removeConfinedDirEntry(parentRoot, baseName)
			_ = parentRoot.Close()
			return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("pin ephemeral session workspace root: %w", openRootErr)
		}
		if runtime.GOOS != "windows" {
			if chmodErr := dirFD.Chmod(0o500); chmodErr != nil {
				if rootChmodErr := root.Chmod(".", 0o500); rootChmodErr != nil {
					_ = dirFD.Close()
					_ = root.Close()
					_ = removeConfinedDirEntry(parentRoot, baseName)
					_ = parentRoot.Close()
					return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("harden ephemeral session workspace: %w", chmodErr)
				}
			}
		}
		return tmpDir, true, pinnedEphemeralWorkspace{
			dir:        tmpDir,
			baseName:   baseName,
			parentRoot: parentRoot,
			ownsParent: true,
			root:       root,
			dirFD:      dirFD,
		}, nil
	}
	if r == nil {
		return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("%w: unknown workspaceId %q", ErrBadRequest, workspaceID)
	}
	entry, ok := r.byID[workspaceID]
	if !ok {
		return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("%w: unknown workspaceId %q", ErrBadRequest, workspaceID)
	}
	// Re-resolve the configured path and canonical startup path against the
	// immutable startup canonical directory to defeat symlink-swap TOCTOU.
	reResolvedRaw, err := filepath.EvalSymlinks(entry.rawAbs)
	if err != nil {
		return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("%w: workspace %q is no longer accessible", ErrBadRequest, workspaceID)
	}
	reResolvedDir, err := filepath.EvalSymlinks(entry.dir)
	if err != nil {
		return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("%w: workspace %q is no longer accessible", ErrBadRequest, workspaceID)
	}
	if filepath.Clean(reResolvedRaw) != entry.dir || filepath.Clean(reResolvedDir) != entry.dir {
		return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("%w: workspace %q symlink target changed after bridge startup", ErrBadRequest, workspaceID)
	}
	linfo, err := os.Lstat(entry.dir)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return "", false, pinnedEphemeralWorkspace{}, fmt.Errorf("%w: workspace %q is no longer a directory", ErrBadRequest, workspaceID)
	}
	return entry.dir, false, pinnedEphemeralWorkspace{}, nil
}

// verifyCanonicalWorkspaceDir verifies right before subprocess exec that dir is
// already an absolute, cleaned, non-symlink existing directory whose
// filepath.EvalSymlinks equals dir itself (blocking symlink-swap TOCTOU without
// re-resolving and accepting a swapped target).
func verifyCanonicalWorkspaceDir(dir string) error {
	if dir == "" || !utf8.ValidString(dir) {
		return errors.New("workspace directory must not be empty")
	}
	for _, r := range dir {
		if unicode.IsControl(r) {
			return errors.New("workspace directory must not contain control characters")
		}
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return errors.New("workspace directory must be an absolute canonical path")
	}
	linfo, err := os.Lstat(dir)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return errors.New("workspace directory must be an existing non-symlink directory")
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || filepath.Clean(resolved) != dir {
		return errors.New("workspace directory is not canonical")
	}
	return nil
}
