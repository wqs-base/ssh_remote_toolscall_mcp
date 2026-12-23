package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"ssh-remote-mcp/pkg/protocol"
)

// PathGuard validates that paths are absolute and, after resolving symlinks,
// stay inside the configured allowed roots. String prefix checks are not used:
// containment is checked with filepath.Rel on the symlink-resolved paths.
type PathGuard struct {
	roots []string
}

// NewPathGuard resolves the allowed roots. An empty roots slice allows every
// absolute path.
func NewPathGuard(roots []string) (*PathGuard, error) {
	g := &PathGuard{}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("allowed root must be absolute: %q", root)
		}
		clean := filepath.Clean(root)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			clean = resolved
		}
		g.roots = append(g.roots, clean)
	}
	return g, nil
}

// Roots returns the resolved allowed roots.
func (g *PathGuard) Roots() []string {
	out := make([]string, len(g.roots))
	copy(out, g.roots)
	return out
}

// Resolve validates p and returns its canonical absolute path. When mustExist
// is true the path must exist. Symlinks are resolved, including symlinks in
// the nearest existing ancestor of a path that does not exist yet.
func (g *PathGuard) Resolve(p string, mustExist bool) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", protocol.NewAPIError(protocol.CodeInvalidArgument, "path must not be empty")
	}
	if strings.ContainsRune(p, 0) {
		return "", protocol.NewAPIError(protocol.CodeInvalidArgument, "path contains NUL byte")
	}
	if !filepath.IsAbs(p) {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "path must be absolute: %q", p)
	}
	clean := filepath.Clean(p)

	resolved, err := filepath.EvalSymlinks(clean)
	if err == nil {
		if err := g.check(resolved); err != nil {
			return "", err
		}
		return resolved, nil
	}
	if !isNotExist(err) {
		return "", mapPathError(err, clean)
	}
	if mustExist {
		return "", protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "path does not exist: %s", clean)
	}

	// Path does not exist yet: resolve the nearest existing ancestor so that a
	// symlinked parent directory cannot escape the allowed roots.
	cur := clean
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := append([]string{r}, suffix...)
			resolved = filepath.Join(parts...)
			if err := g.check(resolved); err != nil {
				return "", err
			}
			return resolved, nil
		}
		if !isNotExist(err) {
			return "", mapPathError(err, cur)
		}
	}
	if err := g.check(clean); err != nil {
		return "", err
	}
	return clean, nil
}

func (g *PathGuard) check(resolved string) error {
	if len(g.roots) == 0 {
		return nil
	}
	for _, root := range g.roots {
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)) {
			return nil
		}
	}
	return protocol.NewAPIErrorf(protocol.CodePermissionDenied,
		"path %s is outside the allowed roots %v", resolved, g.roots)
}

func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err)
}

func mapPathError(err error, path string) error {
	switch {
	case errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err):
		return protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "path does not exist: %s", path)
	case errors.Is(err, fs.ErrPermission) || os.IsPermission(err):
		return protocol.NewAPIErrorf(protocol.CodePermissionDenied, "permission denied: %s", path)
	default:
		return protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "%s: %v", path, err)
	}
}
