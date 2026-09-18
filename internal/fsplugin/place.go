package fsplugin

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// tempPattern names the plugin's own scratch files. The extension is one Stash
// does not read as a caption, so a scan running mid-operation indexes nothing.
const tempPattern = ".custodian-fs-*.tmp"

// writeTemp writes body to a fresh temporary file in dir and syncs it, so the
// bytes are on disk before the name anyone looks for exists.
func writeTemp(dir string, body []byte) (string, error) {
	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	return name, syncClose(f, name)
}

// syncClose flushes and closes a temporary, removing it when either fails.
func syncClose(f *os.File, name string) error {
	// CreateTemp makes files 0600. A library is routinely read by more than
	// the account Stash runs as (a media server, an SMB export), so the file
	// gets the mode the local backend would have given it. Best effort: a
	// filesystem without modes is not a reason to fail a move.
	_ = f.Chmod(0o644)
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// placeNoReplace gives the file at tmp the name dst, failing with "exists"
// rather than overwrite. On success tmp is gone; on failure it is the
// caller's to remove.
//
// A hard link is the primitive because it is the portable operation that
// refuses an occupied name atomically — os.Rename silently replaces on POSIX,
// and a stat followed by a rename leaves a window for the very overwrite this
// exists to prevent. Filesystems without hard links (exFAT, some NAS overlay
// and FUSE mounts) are real in this audience, so there the stat-then-rename is
// accepted as the fallback: it is what the local and SSH backends have always
// done, and unlike claiming the name with O_EXCL and copying into it, it can
// never leave a truncated subtitle sitting under the real name.
func (h *Handler) placeNoReplace(tmp, dst string) error {
	err := h.link(tmp, dst)
	if err == nil {
		// The content is in place under both names. A leftover temporary is
		// litter, not a failure of the operation.
		_ = os.Remove(tmp)
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return fail(CodeExists, "%q already exists", dst)
	}
	if _, serr := os.Lstat(dst); serr == nil {
		return fail(CodeExists, "%q already exists", dst)
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return ioFail(serr, "stat %q", dst)
	}
	if rerr := os.Rename(tmp, dst); rerr != nil {
		return ioFail(rerr, "place %q", dst)
	}
	return nil
}

// moveNoReplace moves src to dst without overwriting.
//
// Same filesystem: link the new name, then drop the old one. Anything else —
// a library spanning mounts, or a filesystem with no links — goes through a
// verified copy onto a temporary beside dst, which is then placed the same
// no-overwrite way. The source is removed last, and only once the destination
// is whole, so the worst an interruption leaves behind is a duplicate.
func (h *Handler) moveNoReplace(src, dst string) error {
	err := h.link(src, dst)
	if err == nil {
		if rerr := os.Remove(src); rerr != nil {
			return ioFail(rerr, "moved to %q but could not remove original %q", dst, src)
		}
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return fail(CodeExists, "rename: %q already exists", dst)
	}
	if errors.Is(err, fs.ErrNotExist) {
		if _, serr := os.Lstat(src); errors.Is(serr, fs.ErrNotExist) {
			return fail(CodeNotExist, "rename: %q does not exist", src)
		}
	}

	tmp, err := copyToTemp(src, filepath.Dir(dst))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(CodeNotExist, "rename: %q does not exist", src)
		}
		return ioFail(err, "copy %q", src)
	}
	if err := h.placeNoReplace(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Remove(src); err != nil {
		return ioFail(err, "copied to %q but could not remove original %q", dst, src)
	}
	return nil
}

// copyToTemp copies src onto a synced temporary in dir and verifies the byte
// count against the source, returning the temporary's name.
func copyToTemp(src, dir string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	want, err := in.Stat()
	if err != nil {
		return "", err
	}

	out, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", err
	}
	name := out.Name()
	n, err := io.Copy(out, in)
	if err != nil {
		_ = out.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := syncClose(out, name); err != nil {
		return "", err
	}
	// Verified against what landed on disk, not against what io.Copy says it
	// wrote: a short copy that reported success is the case worth catching
	// before the original is deleted.
	got, err := os.Stat(name)
	if err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if n != want.Size() || got.Size() != want.Size() {
		_ = os.Remove(name)
		return "", errors.New("short copy: the temporary does not match the source's size")
	}
	return name, nil
}
