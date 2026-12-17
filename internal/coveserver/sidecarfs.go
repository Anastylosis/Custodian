package coveserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/vfs"
	cove "github.com/Anastylosis/cove-go"
)

// captionLookupLimit caps the videos per folder whose captions a listing
// reads one by one; beyond it, a subtitle Cove knows only as a caption is not
// listed.
const captionLookupLimit = 200

// rescanWait bounds the wait for the rescan that attaches a moved caption.
const rescanWait = 2 * time.Minute

// SidecarFS reaches the library's sidecars through Cove itself: a subtitle a
// library scan found is a Cove text with a file id, which Cove moves and
// deletes; the videos beside it are rescanned afterwards so that Cove drops
// or attaches the caption. Nothing is read or written on disk by custodian.
// A subtitle Cove knows only as a caption (no library scan has seen it) is
// listed, so that plans name it, but refused when moved or deleted.
func (s *Server) SidecarFS() vfs.FS { return &sidecarFS{s: s} }

type sidecarFS struct{ s *Server }

var errNotText = errors.New("cove: not a Cove text item")

func (fs *sidecarFS) Describe() string { return "Cove at " + fs.s.url }

func (fs *sidecarFS) Close() error { return nil }

// KeepsNames: Cove cannot rename a file.
func (fs *sidecarFS) KeepsNames() bool { return true }

// listing is one folder as Cove knows it.
type listing struct {
	videos   []folderFile
	texts    []cove.TextFile
	captions map[string]bool // caption file names with no text item
}

// list lists dir; captions, which cost a read per video, only when asked.
func (fs *sidecarFS) list(ctx context.Context, dir string, captions bool) (listing, error) {
	var l listing
	var err error
	l.videos, l.texts, err = fs.s.folder(ctx, dir)
	if err != nil || !captions {
		return l, err
	}
	if len(l.videos) > captionLookupLimit {
		return l, nil
	}
	ids := make([]int, 0, len(l.videos))
	for _, f := range l.videos {
		ids = append(ids, f.videoID)
	}
	vs, err := fs.s.videos(ctx, ids)
	if err != nil {
		return l, err
	}
	known := map[string]bool{}
	for _, t := range l.texts {
		known[t.Basename] = true
	}
	l.captions = map[string]bool{}
	for _, v := range vs {
		if v == nil {
			continue
		}
		for _, f := range v.Files {
			if path.Dir(f.Path) != path.Clean(dir) {
				continue
			}
			for _, c := range f.Captions {
				name := path.Base(c.Filename)
				if name != "" && name != "." && !known[name] {
					l.captions[name] = true
				}
			}
		}
	}
	return l, nil
}

func (fs *sidecarFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	l, err := fs.list(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	var out []vfs.Entry
	for _, f := range l.videos {
		out = append(out, vfs.Entry{Name: f.Basename, Size: f.Size})
	}
	for _, t := range l.texts {
		out = append(out, vfs.Entry{Name: t.Basename, Size: t.Size})
	}
	for name := range l.captions {
		out = append(out, vfs.Entry{Name: name})
	}
	return out, nil
}

func (fs *sidecarFS) Exists(ctx context.Context, p string) (bool, error) {
	l, err := fs.list(ctx, path.Dir(p), false)
	if err != nil {
		return false, err
	}
	// Not the captions: a video's caption rows stay as they were after the
	// video moves, until a rescan, so they cannot say what a folder holds.
	name := path.Base(p)
	for _, f := range l.videos {
		if f.Basename == name {
			return true, nil
		}
	}
	for _, t := range l.texts {
		if t.Basename == name {
			return true, nil
		}
	}
	return false, nil
}

// text finds the text file at p; a subtitle Cove holds only as a caption is
// errNotText, nothing at all vfs.ErrNotExist.
func (fs *sidecarFS) text(ctx context.Context, p string) (cove.TextFile, listing, error) {
	l, err := fs.list(ctx, path.Dir(p), false)
	if err != nil {
		return cove.TextFile{}, l, err
	}
	name := path.Base(p)
	for _, t := range l.texts {
		if t.Basename == name {
			return t, l, nil
		}
	}
	if withCaptions, err := fs.list(ctx, path.Dir(p), true); err == nil && withCaptions.captions[name] {
		return cove.TextFile{}, l, fmt.Errorf("%w: %s is a caption no library scan has seen — scan its folder in Cove, then run again; it stays where it is", errNotText, p)
	}
	return cove.TextFile{}, l, fmt.Errorf("%w: %s", vfs.ErrNotExist, p)
}

func (fs *sidecarFS) Rename(ctx context.Context, src, dst string) error {
	if path.Base(src) != path.Base(dst) {
		return fmt.Errorf("cove: %s stays where it is: it would have to be renamed %s, and Cove cannot rename a file", src, path.Base(dst))
	}
	dir := path.Dir(dst)
	reason, err := fs.s.UsableFolder(ctx, dir)
	if err != nil {
		return err
	}
	if reason != "" {
		return fmt.Errorf("cove: %s stays where it is: %s", src, reason)
	}
	if ok, err := fs.Exists(ctx, dst); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%w: %s", vfs.ErrExist, dst)
	}
	t, from, err := fs.text(ctx, src)
	if err != nil {
		return err
	}
	if _, err := fs.s.c.MoveFiles(ctx, []int{t.ID}, dir); err != nil {
		if errors.Is(err, cove.ErrIncomplete) {
			return fmt.Errorf("%w: %s", vfs.ErrExist, dst)
		}
		return fmt.Errorf("cove: moving %s into %s: %w", src, dir, err)
	}
	fs.rescan(ctx, owners(from, t.Basename))
	if to, err := fs.list(ctx, dir, false); err == nil {
		fs.rescan(ctx, owners(to, t.Basename))
	}
	return nil
}

func (fs *sidecarFS) Remove(ctx context.Context, p string) error {
	t, from, err := fs.text(ctx, p)
	if err != nil {
		return err
	}
	if _, err := fs.s.c.DeleteFiles(ctx, []int{t.ID}); err != nil {
		return fmt.Errorf("cove: deleting %s: %w", p, err)
	}
	fs.rescan(ctx, owners(from, t.Basename))
	return nil
}

// owners are the videos in l a sidecar named name belongs to: those whose
// file's stem starts it.
func owners(l listing, name string) []int {
	var out []int
	lower := strings.ToLower(name)
	for _, f := range l.videos {
		stem := strings.ToLower(strings.TrimSuffix(f.Basename, path.Ext(f.Basename)))
		if strings.HasPrefix(lower, stem+".") {
			out = append(out, f.videoID)
		}
	}
	return out
}

// rescan has Cove re-read videos so their captions follow the subtitle.
// Best effort: the move is done either way, and the next scan catches up.
func (fs *sidecarFS) rescan(ctx context.Context, ids []int) {
	ctx, cancel := context.WithTimeout(ctx, rescanWait)
	defer cancel()
	for _, id := range ids {
		job, err := fs.s.c.RescanVideo(ctx, id)
		if err != nil {
			continue
		}
		_, _ = fs.s.c.WaitJob(ctx, job, fs.s.poll)
		fs.s.wrote(id)
	}
}

func (fs *sidecarFS) MkdirAll(ctx context.Context, dir string) error {
	reason, err := fs.s.UsableFolder(ctx, dir)
	if err != nil {
		return err
	}
	if reason != "" {
		return errors.New("cove: " + reason)
	}
	return nil
}

func (fs *sidecarFS) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("cove: custodian does not read files through Cove; Cove moves sidecars itself")
}

func (fs *sidecarFS) Create(context.Context, string) (io.WriteCloser, error) {
	return nil, errors.New("cove: custodian does not write files through Cove; Cove moves sidecars itself")
}
