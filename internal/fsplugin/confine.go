package fsplugin

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// target is a path that has passed confinement.
type target struct {
	// real is the path with every symlink in its existing ancestors resolved.
	real string
	// info is the Lstat of the path, or nil when nothing exists there yet.
	info os.FileInfo
	// rootDir is the resolved library root real lies under, and rel real
	// relative to it. Operations go through os.OpenRoot(rootDir) with rel,
	// so a link swapped in after these checks still cannot lead out.
	rootDir, rel string
}

// open opens the target's library root; the caller closes it.
func (t target) open() (*os.Root, error) {
	r, err := os.OpenRoot(t.rootDir)
	if err != nil {
		return nil, ioFail(err, "open library root %q", t.rootDir)
	}
	return r, nil
}

// checkShape enforces the first rule: an absolute, already-clean path.
//
// "Already clean" rather than "cleaned here" is deliberate. A caller that
// sends /data/../etc/x.srt is not asking for /etc/x.srt by another spelling —
// custodian builds its paths from Stash's own, which are clean — so the honest
// answer is a refusal, not a helpful normalisation of an escape attempt.
func checkShape(p string) error {
	if p == "" {
		return fail(CodeBadRequest, "no path given")
	}
	if strings.ContainsRune(p, 0) {
		return fail(CodeForbidden, "path %q contains a NUL byte", p)
	}
	if !filepath.IsAbs(p) {
		return fail(CodeForbidden, "path %q is not absolute", p)
	}
	// Clean already removes ".." from an absolute path, so the comparison
	// below covers this; it is checked by name anyway because it is the rule
	// people look for, and a refusal should say which rule it was.
	for _, el := range strings.FieldsFunc(p, isSeparator) {
		if el == ".." {
			return fail(CodeForbidden, "path %q contains a \"..\" element", p)
		}
	}
	if filepath.Clean(p) != p {
		return fail(CodeForbidden, "path %q is not clean", p)
	}
	return nil
}

func isSeparator(r rune) bool {
	return r == '/' || r == filepath.Separator
}

// under reports whether p is root or lies beneath it. The comparison is
// separator-aware: root /data admits /data/x and must not admit /data2/x.
func under(root, p string) bool {
	if pathEqual(root, p) {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	if len(p) < len(prefix) {
		return false
	}
	return pathEqual(p[:len(prefix)], prefix)
}

// pathEqual compares two paths the way the server's filesystem would. Windows
// is case-insensitive, and Stash there reports B:\Lib for what a scene path
// spells b:\lib; refusing that would be a bug, not a safeguard.
func pathEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// realPath resolves the symlinks in p's deepest existing ancestor and
// re-attaches whatever does not exist yet, so a path that is about to be
// created can be checked against the roots just like one that already is.
func realPath(p string) (string, error) {
	var tail []string
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", ioFail(err, "resolve %q", p)
		}
		// Missing to EvalSymlinks yet present to Lstat is a dangling link:
		// its target cannot be checked, so neither can anything beneath it.
		if _, lerr := os.Lstat(cur); lerr == nil {
			return "", fail(CodeForbidden, "path %q passes through a dangling symlink", p)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", ioFail(err, "resolve %q", p)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

// confine enforces rules two and three: p must lie under a library root both
// as written and once symlinks are resolved, and must not itself be a symlink.
//
// Both spellings are checked because each closes a different door. The
// resolved check stops a link inside the library from leading out of it; the
// written check stops a path outside the library from being let in merely
// because a link somewhere happens to point inside.
//
// linkedDir admits a final symlink that resolves to a directory, for the
// read-only listing ops: Stash follows a linked folder and reports videos
// through it. A link to a file is still refused; a link is not a caption.
func (h *Handler) confine(ctx context.Context, p string, linkedDir bool) (target, error) {
	if err := checkShape(p); err != nil {
		return target{}, err
	}
	roots, err := h.usableRoots(ctx)
	if err != nil {
		return target{}, err
	}

	isRoot := false
	written := false
	var realRoots []string
	for _, r := range roots {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		r = filepath.Clean(r)
		if under(r, p) {
			written = true
		}
		if pathEqual(r, p) {
			isRoot = true
		}
		// An unresolvable root (not mounted right now) simply admits nothing.
		if rr, err := filepath.EvalSymlinks(r); err == nil {
			realRoots = append(realRoots, rr)
		}
	}
	if !written {
		return target{}, fail(CodeForbidden, "path %q is outside Stash's library roots", p)
	}

	info, err := os.Lstat(p)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			// A root is exempt: the operator pointed Stash at it, link or
			// not. What it leads to is then what is there.
			if !isRoot && !linkedDir {
				return target{}, fail(CodeForbidden, "path %q is a symlink", p)
			}
			if info, err = os.Stat(p); err != nil {
				return target{}, ioFail(err, "stat %q", p)
			}
			if !isRoot && !info.IsDir() {
				return target{}, fail(CodeForbidden, "path %q is a symlink", p)
			}
		}
	case errors.Is(err, fs.ErrNotExist):
		info = nil
	default:
		return target{}, ioFail(err, "stat %q", p)
	}

	resolved, err := realPath(p)
	if err != nil {
		return target{}, err
	}
	for _, rr := range realRoots {
		if under(rr, resolved) {
			rel, err := filepath.Rel(rr, resolved)
			if err != nil {
				return target{}, ioFail(err, "resolve %q", p)
			}
			if h.afterConfine != nil {
				h.afterConfine()
			}
			return target{real: resolved, info: info, rootDir: rr, rel: rel}, nil
		}
	}
	return target{}, fail(CodeForbidden, "path %q resolves to %q, outside Stash's library roots", p, resolved)
}

// usableRoots is libraryRoots with no roots, or no answer, as a CodeRoots
// failure: no operation can succeed then, which the client treats as down.
func (h *Handler) usableRoots(ctx context.Context) ([]string, error) {
	roots, err := h.libraryRoots(ctx)
	if err != nil {
		return nil, fail(CodeRoots, "reading library roots from Stash: %v", err)
	}
	if len(roots) == 0 {
		return nil, fail(CodeRoots, "Stash has no library roots configured; nothing is permitted")
	}
	return roots, nil
}

// libraryRoots asks the provider once per Handler. A rename confines two
// paths, and in a live plugin each lookup is a GraphQL round trip back to
// Stash; a Handler lives for one operation, so the answer cannot go stale.
func (h *Handler) libraryRoots(ctx context.Context) ([]string, error) {
	h.rootsOnce.Do(func() { h.rootList, h.rootsErr = h.roots.Roots(ctx) })
	return h.rootList, h.rootsErr
}

// confineSidecar adds the fourth rule for operations that read or change a
// file: the name must be a sidecar's, and whatever is there must be a regular
// file. A video is refused by its extension, a directory by its mode.
func (h *Handler) confineSidecar(ctx context.Context, p string) (target, error) {
	if err := checkShape(p); err != nil {
		return target{}, err
	}
	// Checked before the roots are fetched: it needs no I/O, and a request for
	// a video should be refused without a round trip to Stash.
	if !h.sidecarName(p) {
		return target{}, fail(CodeForbidden, "path %q is not a subtitle sidecar", p)
	}
	t, err := h.confine(ctx, p, false)
	if err != nil {
		return target{}, err
	}
	if t.info != nil && !t.info.Mode().IsRegular() {
		return target{}, fail(CodeForbidden, "path %q is not a regular file", p)
	}
	return t, nil
}

// sidecarName reports whether p's final element carries an allowed extension,
// compared case-insensitively, optionally beneath PartialSuffix.
func (h *Handler) sidecarName(p string) bool {
	name := strings.TrimSuffix(filepath.Base(p), PartialSuffix)
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	return ext != "" && h.exts[ext]
}
