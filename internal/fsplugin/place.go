package fsplugin

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
)

// Every name below is relative to an *os.Root opened on a library root, so the
// kernel refuses any path that leaves it at the moment of use, not only when
// confine checked it.

// tempPrefix names the plugin's own scratch files. The extension is one Stash
// does not read as a caption, so a scan running mid-operation indexes nothing.
const tempPrefix, tempSuffix = ".custodian-fs-", ".tmp"

// createTemp claims a fresh temporary name in dir.
func createTemp(r *os.Root, dir string) (*os.File, string, error) {
	for range 16 {
		name := filepath.Join(dir, fmt.Sprintf("%s%016x%s", tempPrefix, rand.Uint64(), tempSuffix))
		f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, name, err
	}
	return nil, "", errors.New("no free temporary name")
}

// writeTemp writes body to a fresh temporary file in dir and syncs it, so the
// bytes are on disk before the name anyone looks for exists.
func writeTemp(r *os.Root, dir string, body []byte) (string, error) {
	f, name, err := createTemp(r, dir)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		_ = r.Remove(name)
		return "", err
	}
	return name, syncClose(r, f, name)
}

// syncClose flushes and closes a temporary, removing it when either fails.
func syncClose(r *os.Root, f *os.File, name string) error {
	// A library is routinely read by more than the account Stash runs as (a
	// media server, an SMB export), so the file gets the mode the local
	// backend would have given it, whatever the umask. Best effort: a
	// filesystem without modes is not a reason to fail a move.
	_ = f.Chmod(0o644)
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = r.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		_ = r.Remove(name)
		return err
	}
	return nil
}

// placeNoReplace gives the file at tmp the name dst, failing with "exists"
// rather than overwrite. On success tmp is gone; on failure it is the
// caller's to remove.
//
// A hard link is the primitive because it is the portable operation that
// refuses an occupied name atomically — a rename silently replaces on POSIX,
// and a stat followed by a rename leaves a window for the very overwrite this
// exists to prevent. Filesystems without hard links (exFAT, some NAS overlay
// and FUSE mounts) are real in this audience, so there the stat-then-rename is
// accepted as the fallback: it is what the local and SSH backends have always
// done, and unlike claiming the name with O_EXCL and copying into it, it can
// never leave a truncated subtitle sitting under the real name.
func (h *Handler) placeNoReplace(r *os.Root, tmp, dst string) error {
	want, err := regularFile(r, tmp)
	if err != nil {
		return err
	}
	err = h.link(r, tmp, dst)
	if err == nil {
		if err := placedIs(r, dst, want); err != nil {
			return err
		}
		// The content is in place under both names. A leftover temporary is
		// litter, not a failure of the operation.
		_ = r.Remove(tmp)
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return fail(CodeExists, "%q already exists", dst)
	}
	if _, serr := r.Lstat(dst); serr == nil {
		return fail(CodeExists, "%q already exists", dst)
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return ioFail(serr, "stat %q", dst)
	}
	if rerr := r.Rename(tmp, dst); rerr != nil {
		return ioFail(rerr, "place %q", dst)
	}
	return placedIs(r, dst, want)
}

// regularFile is the Lstat of name, which must be a regular file.
func regularFile(r *os.Root, name string) (os.FileInfo, error) {
	fi, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fail(CodeForbidden, "%q is not a regular file", name)
	}
	return fi, nil
}

// placedIs checks that what now sits at dst is the file that was placed: a
// link and a rename act on a name, and a symlink swapped in under it would
// otherwise be planted under a caption's name. Only something that is not a
// regular file is taken back: a regular file there may be another tool's
// caption that landed since, and is never deleted on a guess.
func placedIs(r *os.Root, dst string, want os.FileInfo) error {
	got, err := r.Lstat(dst)
	if err == nil && got.Mode().IsRegular() && os.SameFile(got, want) {
		return nil
	}
	if err == nil && !got.Mode().IsRegular() {
		_ = r.Remove(dst)
	}
	return fail(CodeForbidden, "%q changed while it was being placed; nothing was moved", dst)
}

// moveNoReplace moves src (under sr) to dst (under dr) without overwriting.
//
// Same root: link the new name, then drop the old one. Anything else — two
// roots, a library spanning mounts, or a filesystem with no links — goes
// through a verified copy onto a temporary beside dst, which is then placed
// the same no-overwrite way. The source is removed last, and only once the
// destination is whole, so the worst an interruption leaves behind is a
// duplicate.
func (h *Handler) moveNoReplace(sr *os.Root, src string, dr *os.Root, dst string) error {
	if sr == dr {
		want, err := regularFile(sr, src)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fail(CodeNotExist, "rename: %q does not exist", src)
			}
			return err
		}
		err = h.link(sr, src, dst)
		if err == nil {
			if err := placedIs(sr, dst, want); err != nil {
				return err
			}
			if rerr := sr.Remove(src); rerr != nil {
				return ioFail(rerr, "moved to %q but could not remove original %q", dst, src)
			}
			return nil
		}
		if errors.Is(err, fs.ErrExist) {
			return fail(CodeExists, "rename: %q already exists", dst)
		}
		if errors.Is(err, fs.ErrNotExist) {
			if _, serr := sr.Lstat(src); errors.Is(serr, fs.ErrNotExist) {
				return fail(CodeNotExist, "rename: %q does not exist", src)
			}
		}
	}

	tmp, err := copyToTemp(sr, src, dr, filepath.Dir(dst))
	if err != nil {
		var oe *opError
		if errors.As(err, &oe) {
			return err
		}
		if errors.Is(err, fs.ErrNotExist) {
			return fail(CodeNotExist, "rename: %q does not exist", src)
		}
		return ioFail(err, "copy %q", src)
	}
	if err := h.placeNoReplace(dr, tmp, dst); err != nil {
		_ = dr.Remove(tmp)
		return err
	}
	if err := sr.Remove(src); err != nil {
		return ioFail(err, "copied to %q but could not remove original %q", dst, src)
	}
	return nil
}

// copyToTemp copies src onto a synced temporary in dir and verifies the byte
// count against the source, returning the temporary's name.
func copyToTemp(sr *os.Root, src string, dr *os.Root, dir string) (string, error) {
	in, err := sr.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	want, err := in.Stat()
	if err != nil {
		return "", err
	}
	if err := openedIsTheFile(sr, src, in); err != nil {
		return "", fail(CodeForbidden, "rename: %q: %v", src, err)
	}

	out, name, err := createTemp(dr, dir)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(out, in)
	if err != nil {
		_ = out.Close()
		_ = dr.Remove(name)
		return "", err
	}
	if err := syncClose(dr, out, name); err != nil {
		return "", err
	}
	// Verified against what landed on disk, not against what io.Copy says it
	// wrote: a short copy that reported success is the case worth catching
	// before the original is deleted.
	got, err := dr.Stat(name)
	if err != nil {
		_ = dr.Remove(name)
		return "", err
	}
	if n != want.Size() || got.Size() != want.Size() {
		_ = dr.Remove(name)
		return "", errors.New("short copy: the temporary does not match the source's size")
	}
	return name, nil
}
