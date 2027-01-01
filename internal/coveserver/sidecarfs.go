package coveserver

import (
	"bytes"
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
	texts    []folderText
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
	known := map[string]bool{}
	for _, t := range l.texts {
		known[t.Basename] = true
	}
	l.captions = map[string]bool{}
	var unread []int
	clean := path.Clean(dir)
	for _, f := range l.videos {
		names, ok := fs.s.captionsOf(f.videoID, clean)
		if !ok {
			unread = append(unread, f.videoID)
			continue
		}
		addCaptions(l.captions, known, names)
	}
	// Captions are only on a video read by id: each video is read once, and
	// again only after this Server has written it.
	vs, err := fs.s.videos(ctx, unread)
	if err != nil {
		return l, err
	}
	for _, v := range vs {
		if v != nil {
			addCaptions(l.captions, known, fs.s.keepCaptions(v, clean))
		}
	}
	return l, nil
}

func addCaptions(into, known map[string]bool, names []string) {
	for _, name := range names {
		if !known[name] {
			into[name] = true
		}
	}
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
	// Subfolders, for a walk; a folder outside the library has none Cove
	// will name.
	sub, err := fs.s.c.LibraryFolders(ctx, path.Clean(dir))
	var he *cove.HTTPError
	if err != nil && (!errors.As(err, &he) || he.StatusCode < 400 || he.StatusCode >= 500) {
		return nil, err
	}
	for _, f := range sub {
		if path.Dir(path.Clean(f.Path)) == path.Clean(dir) {
			out = append(out, vfs.Entry{Name: path.Base(f.Path), IsDir: true})
		}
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
func (fs *sidecarFS) text(ctx context.Context, p string) (folderText, listing, error) {
	l, err := fs.list(ctx, path.Dir(p), false)
	if err != nil {
		return folderText{}, l, err
	}
	name := path.Base(p)
	for _, t := range l.texts {
		if t.Basename == name {
			return t, l, nil
		}
	}
	if withCaptions, err := fs.list(ctx, path.Dir(p), true); err == nil && withCaptions.captions[name] {
		return folderText{}, l, fmt.Errorf("%w: %s is a caption no library scan has seen — scan its folder in Cove, then run again; it stays where it is", errNotText, p)
	}
	return folderText{}, l, fmt.Errorf("%w: %s", vfs.ErrNotExist, p)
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
			// moved:0 is also Cove's answer for a source it cannot find on
			// disk: only a destination seen to be taken is "exists", which
			// lets a caller drop the source.
			if taken, lerr := fs.taken(ctx, dst); lerr == nil && taken {
				return fmt.Errorf("%w: %s", vfs.ErrExist, dst)
			}
			return fmt.Errorf("cove: %s was not moved into %s, and nothing of that name is there: %w", src, dir, err)
		}
		return fmt.Errorf("cove: moving %s into %s: %w", src, dir, err)
	}
	fs.rescan(ctx, owners(from, t.Basename))
	if to, err := fs.list(ctx, dir, false); err == nil {
		fs.rescan(ctx, owners(to, t.Basename))
	}
	return nil
}

// taken says whether p's name is in its folder, as a file or a caption.
func (fs *sidecarFS) taken(ctx context.Context, p string) (bool, error) {
	l, err := fs.list(ctx, path.Dir(p), true)
	if err != nil {
		return false, err
	}
	name := path.Base(p)
	if l.captions[name] {
		return true, nil
	}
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
		_ = fs.s.rescanVideo(ctx, id)
	}
}

// rescanVideo has Cove re-read one video, its captions with it.
func (s *Server) rescanVideo(ctx context.Context, id int) error {
	job, err := s.c.RescanVideo(ctx, id)
	if err == nil {
		_, err = s.c.WaitJob(ctx, job, s.poll)
	}
	s.wrote(id)
	return err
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

// Open reads a text item's file through Cove.
func (fs *sidecarFS) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	t, _, err := fs.text(ctx, p)
	if err != nil {
		return nil, err
	}
	b, err := fs.s.c.ReadText(ctx, t.textID)
	if err != nil {
		return nil, fmt.Errorf("cove: reading %s: %w", p, err)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (fs *sidecarFS) Create(context.Context, string) (io.WriteCloser, error) {
	return nil, errors.New("cove: custodian does not write files through Cove; Cove moves sidecars itself")
}
