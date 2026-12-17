// Package fsplugin is the server half of custodian's mount-free sidecar
// access: the logic of a tiny Stash plugin that performs file operations on
// the machine Stash runs on.
//
// Why this exists: subtitles are the one thing custodian cannot move through
// GraphQL (see package sidecar), so something has to touch the files. A mount
// or an SSH account are both things an operator has to set up and keep
// working; the Stash server, on the other hand, is already reachable, already
// authenticated, and already sits next to the library. A plugin run through
// runPluginOperation turns that existing connection into a filesystem.
//
// Confinement is the point, not a feature. runPluginOperation is reachable by
// anyone holding the Stash API key, so this is a file-mutation endpoint on the
// server and is written as one. Every operation is refused unless
//
//   - the path is absolute and already clean, with no ".." element;
//   - it lies under one of the library roots Stash itself is configured with,
//     both as written and after symlinks are resolved;
//   - its final element is not a symlink, except a link to a folder inside
//     the library for readdir, exists and mkdirall;
//   - and, for anything that reads or changes a file, the file is a subtitle
//     sidecar by extension — never a video, never a directory.
//
// Nothing is ever overwritten: a clobbered subtitle cannot be recovered, while
// one left behind can be placed later.
//
// The plugin runs on the server, so the paths it receives are host paths for
// it and path/filepath is correct here — the opposite of package stashfs, the
// client half, where the same strings belong to another machine.
package fsplugin

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// Version is the plugin's release version, reported by the version operation
// and repeated in the manifest.
const Version = "0.1.0"

// Protocol is the wire-format generation. It is bumped when an operation's
// arguments or payload change incompatibly, so a client can tell "plugin too
// old" from "plugin missing" without comparing release versions.
const Protocol = 1

// MaxContentBytes caps the decoded size of a read or write. Content travels
// base64-encoded inside a GraphQL request and then a JSON-RPC frame, all of it
// held in memory on both sides; a text subtitle is a few hundred KiB, so
// 16 MiB is far above any real one and far below what would hurt the server.
// Rename has no such cap — it never carries content over the wire.
const MaxContentBytes = 16 << 20

// PartialSuffix is the temporary-name suffix vfs.Move streams a cross-backend
// transfer onto before renaming it into place. It is the one name outside the
// sidecar extensions the plugin accepts, and only on top of a name that would
// itself be accepted: "clip.en.srt.sj-partial" yes, "clip.mp4.sj-partial" no.
// Without it every cross-backend move would be refused at its first write.
const PartialSuffix = ".sj-partial"

// Extensions are the file types the plugin will read or change: the subtitle
// sidecars of sidecar.DefaultExtensions, and nothing else.
//
// The list is repeated here rather than imported because package sidecar
// brings package vfs with it, and vfs brings an SSH and SFTP client: linking
// all of that into a binary whose whole job is to be a small, auditable
// endpoint on someone's server would be the wrong trade for seven strings. A
// test pins the two lists to each other, so they cannot drift unnoticed.
var Extensions = []string{"srt", "ass", "ssa", "vtt", "sub", "idx", "smi"}

// Response codes. They are the contract with package stashfs, which maps them
// to vfs errors without reading the message.
const (
	CodeExists     = "exists"      // the destination is occupied
	CodeNotExist   = "not_exist"   // the source is missing
	CodeForbidden  = "forbidden"   // a confinement rule refused the path
	CodeTooLarge   = "too_large"   // content exceeds MaxContentBytes
	CodeBadRequest = "bad_request" // unknown op, missing or malformed argument
	CodeIO         = "io"          // the filesystem failed
	CodeRoots      = "roots"       // the library roots could not be had from Stash
)

// Entry is one directory entry in a readdir response.
type Entry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
	Link  bool   `json:"link,omitempty"`
}

// Response is what every operation answers. A failure is a Response too, not
// a plugin error: Stash flattens a plugin error into a GraphQL error string,
// and the client would be back to matching on prose.
type Response struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`

	// Entries answers readdir. Absent means empty.
	Entries []Entry `json:"entries,omitempty"`
	// Exists answers exists.
	Exists bool `json:"exists,omitempty"`
	// Content answers read: the file, base64 (standard, padded).
	Content string `json:"content,omitempty"`
	// Size answers read and write: the decoded byte count.
	Size int64 `json:"size,omitempty"`
	// Version and Protocol answer version.
	Version  string `json:"version,omitempty"`
	Protocol int    `json:"protocol,omitempty"`
}

// opError carries a response code out of an operation.
type opError struct {
	code string
	msg  string
}

func (e *opError) Error() string { return e.msg }

func fail(code, format string, args ...any) error {
	return &opError{code: code, msg: fmt.Sprintf(format, args...)}
}

// ioFail reports an underlying error — the filesystem's, or the root
// lookup's — under the "io" code, prefixed with what was being attempted.
func ioFail(err error, format string, args ...any) error {
	return &opError{code: CodeIO, msg: fmt.Sprintf(format, args...) + ": " + err.Error()}
}

// Handler performs operations, confined to the roots its provider reports.
type Handler struct {
	roots RootProvider
	exts  map[string]bool
	// link is (*os.Root).Link, replaceable so tests can stand in for a filesystem
	// without hard links or a rename across devices.
	link func(r *os.Root, oldname, newname string) error
	// afterConfine runs once a path has passed its checks: tests swap a link
	// in there, where a real attacker would race.
	afterConfine func()

	rootsOnce sync.Once
	rootList  []string
	rootsErr  error
}

// NewHandler returns a Handler confined to roots, accepting the default
// sidecar extensions. The list is deliberately not an argument of the
// operation: an allow-list the caller supplies confines nothing.
func NewHandler(roots RootProvider) *Handler {
	exts := make(map[string]bool, len(Extensions))
	for _, e := range Extensions {
		exts[strings.ToLower(e)] = true
	}
	return &Handler{roots: roots, exts: exts, link: (*os.Root).Link}
}

// Handle runs one operation and always answers with a Response.
func (h *Handler) Handle(ctx context.Context, args map[string]any) Response {
	resp, err := h.dispatch(ctx, args)
	if err == nil {
		resp.OK = true
		return resp
	}
	var oe *opError
	if errors.As(err, &oe) {
		return Response{Code: oe.code, Message: oe.msg}
	}
	return Response{Code: CodeIO, Message: err.Error()}
}

func (h *Handler) dispatch(ctx context.Context, args map[string]any) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, fail(CodeIO, "cancelled: %v", err)
	}
	op, _ := args["op"].(string)
	switch op {
	case "version":
		// Answered before any root lookup, so a probe still works when the
		// plugin cannot reach Stash — that failure is then reported by the
		// first real operation, with its own message.
		return Response{Version: Version, Protocol: Protocol}, nil
	case "roots":
		roots, err := h.usableRoots(ctx)
		if err != nil {
			return Response{}, err
		}
		return Response{Size: int64(len(roots))}, nil
	case "readdir":
		return h.readDir(ctx, argPath(args, "path"))
	case "exists":
		return h.exists(ctx, argPath(args, "path"))
	case "mkdirall":
		return h.mkdirAll(ctx, argPath(args, "path"))
	case "remove":
		return h.remove(ctx, argPath(args, "path"))
	case "rename":
		return h.rename(ctx, argPath(args, "src"), argPath(args, "dst"))
	case "read":
		return h.read(ctx, argPath(args, "path"))
	case "write":
		content, ok := args["content"].(string)
		if !ok {
			return Response{}, fail(CodeBadRequest, "write: content must be a base64 string")
		}
		return h.write(ctx, argPath(args, "path"), content)
	case "":
		return Response{}, fail(CodeBadRequest, "no op given")
	default:
		return Response{}, fail(CodeBadRequest, "unknown op %q", op)
	}
}

// argPath reads a path argument. Anything that is not a string reads as
// empty, which the shape check then refuses.
func argPath(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// readDir lists a directory under a root. A missing directory is an empty
// listing, as the vfs contract asks: callers treat "no directory" and "nothing
// here" identically.
func (h *Handler) readDir(ctx context.Context, p string) (Response, error) {
	t, err := h.confine(ctx, p, true)
	if err != nil {
		return Response{}, err
	}
	if t.info == nil {
		return Response{}, nil
	}
	if !t.info.IsDir() {
		return Response{}, fail(CodeBadRequest, "readdir %q: not a directory", p)
	}
	r, err := t.open()
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = r.Close() }()
	d, err := r.Open(t.rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Response{}, nil
		}
		return Response{}, ioFail(err, "readdir %q", p)
	}
	defer func() { _ = d.Close() }()
	entries, err := d.ReadDir(-1)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Response{}, nil
		}
		return Response{}, ioFail(err, "readdir %q", p)
	}
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		var size int64
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			size = fi.Size()
		}
		out = append(out, Entry{Name: e.Name(), IsDir: e.IsDir(), Size: size, Link: e.Type()&os.ModeSymlink != 0})
	}
	return Response{Entries: out}, nil
}

// exists reports whether a path under a root exists. It answers for files of
// any kind — the question leaks only a name inside the library, and sidecar
// planning asks it of directories too — but a symlink under a caption's name
// is refused rather than reported: "the survivor already has this caption" is
// a claim prune deletes files on, and a link is not a caption. So is anything
// but a regular file under such a name.
func (h *Handler) exists(ctx context.Context, p string) (Response, error) {
	caption := h.sidecarName(p)
	t, err := h.confine(ctx, p, !caption)
	if err != nil {
		return Response{}, err
	}
	if caption && t.info != nil && !t.info.Mode().IsRegular() {
		return Response{}, fail(CodeForbidden, "path %q is not a regular file", p)
	}
	return Response{Exists: t.info != nil}, nil
}

// mkdirAll creates a directory, and any missing parents, under a root.
func (h *Handler) mkdirAll(ctx context.Context, p string) (Response, error) {
	t, err := h.confine(ctx, p, true)
	if err != nil {
		return Response{}, err
	}
	r, err := t.open()
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = r.Close() }()
	if err := r.MkdirAll(t.rel, 0o755); err != nil {
		return Response{}, ioFail(err, "mkdirall %q", p)
	}
	return Response{}, nil
}

// remove deletes one sidecar file. A missing file is not an error, matching
// the local and SSH backends; a directory is never removed, empty or not.
func (h *Handler) remove(ctx context.Context, p string) (Response, error) {
	t, err := h.confineSidecar(ctx, p)
	if err != nil {
		return Response{}, err
	}
	if t.info == nil {
		return Response{}, nil
	}
	r, err := t.open()
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = r.Close() }()
	if err := r.Remove(t.rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Response{}, ioFail(err, "remove %q", p)
	}
	return Response{}, nil
}

// rename moves one sidecar to a free name. Both ends are confined, the source
// must be a regular file, and the destination is never overwritten.
func (h *Handler) rename(ctx context.Context, src, dst string) (Response, error) {
	s, err := h.confineSidecar(ctx, src)
	if err != nil {
		return Response{}, err
	}
	d, err := h.confineSidecar(ctx, dst)
	if err != nil {
		return Response{}, err
	}
	if s.info == nil {
		return Response{}, fail(CodeNotExist, "rename: %q does not exist", src)
	}
	if d.info != nil {
		return Response{}, fail(CodeExists, "rename: %q already exists", dst)
	}
	sr, err := s.open()
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = sr.Close() }()
	dr := sr
	if d.rootDir != s.rootDir {
		if dr, err = d.open(); err != nil {
			return Response{}, err
		}
		defer func() { _ = dr.Close() }()
	}
	if err := dr.MkdirAll(filepath.Dir(d.rel), 0o755); err != nil {
		return Response{}, ioFail(err, "mkdir for %q", dst)
	}
	if err := h.moveNoReplace(sr, s.rel, dr, d.rel); err != nil {
		return Response{}, err
	}
	return Response{}, nil
}

// read returns one sidecar file, base64-encoded.
func (h *Handler) read(ctx context.Context, p string) (Response, error) {
	t, err := h.confineSidecar(ctx, p)
	if err != nil {
		return Response{}, err
	}
	if t.info == nil {
		return Response{}, fail(CodeNotExist, "read: %q does not exist", p)
	}
	if t.info.Size() > MaxContentBytes {
		return Response{}, fail(CodeTooLarge, "read: %q is %d bytes, over the %d byte limit", p, t.info.Size(), MaxContentBytes)
	}
	r, err := t.open()
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = r.Close() }()
	// Non-blocking, so a FIFO swapped in cannot hang the plugin on open.
	f, err := r.OpenFile(t.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Response{}, fail(CodeNotExist, "read: %q does not exist", p)
		}
		return Response{}, ioFail(err, "read %q", p)
	}
	defer func() { _ = f.Close() }()
	if err := openedIsTheFile(r, t.rel, f); err != nil {
		return Response{}, fail(CodeForbidden, "path %q: %v", p, err)
	}
	// The size above is a stat; the file may have grown since. Read one byte
	// past the cap so that is caught rather than silently truncated.
	body, err := io.ReadAll(io.LimitReader(f, MaxContentBytes+1))
	if err != nil {
		return Response{}, ioFail(err, "read %q", p)
	}
	if len(body) > MaxContentBytes {
		return Response{}, fail(CodeTooLarge, "read: %q is over the %d byte limit", p, MaxContentBytes)
	}
	return Response{Content: base64.StdEncoding.EncodeToString(body), Size: int64(len(body))}, nil
}

// write places content at a sidecar path.
//
// The content lands on a temporary name in the same directory, is synced, and
// only then linked into place, so neither a crash nor a full disk can leave a
// half-written subtitle where Stash would index it as a caption.
//
// vfs.Create promises to truncate an existing file. This does not: a real
// sidecar name that is already occupied is refused with "exists". Nothing
// relies on the truncation — the one caller, vfs.Move, only ever creates its
// own temporary name, and only after checking the real destination is free —
// and an overwrite is the single thing this endpoint must never be talked
// into. The exception is that temporary name itself (PartialSuffix): a stale
// one is the debris of an interrupted move, holds nothing worth keeping, and
// is replaced. Refusing it would be worse than useless, because "exists" from
// a move is read by prune as "the survivor already has this caption" and the
// source is then deleted as redundant.
func (h *Handler) write(ctx context.Context, p, content string) (Response, error) {
	// Spares the decoded copy only; the frame itself is bounded in Serve.
	if base64.StdEncoding.DecodedLen(len(content)) > MaxContentBytes+2 {
		return Response{}, fail(CodeTooLarge, "write: content is over the %d byte limit", MaxContentBytes)
	}
	body, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		return Response{}, fail(CodeBadRequest, "write: content is not valid base64: %v", err)
	}
	if len(body) > MaxContentBytes {
		return Response{}, fail(CodeTooLarge, "write: content is %d bytes, over the %d byte limit", len(body), MaxContentBytes)
	}

	t, err := h.confineSidecar(ctx, p)
	if err != nil {
		return Response{}, err
	}
	partial := strings.HasSuffix(t.rel, PartialSuffix)
	if t.info != nil && !partial {
		return Response{}, fail(CodeExists, "write: %q already exists", p)
	}

	r, err := t.open()
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = r.Close() }()
	dir := filepath.Dir(t.rel)
	if err := r.MkdirAll(dir, 0o755); err != nil {
		return Response{}, ioFail(err, "mkdir for %q", p)
	}
	tmp, err := writeTemp(r, dir, body)
	if err != nil {
		return Response{}, ioFail(err, "write %q", p)
	}
	if partial {
		// confineSidecar has already established that whatever sits at the
		// name is a regular file, not a link or a directory.
		want, err := regularFile(r, tmp)
		if err != nil {
			_ = r.Remove(tmp)
			return Response{}, err
		}
		if err := r.Rename(tmp, t.rel); err != nil {
			_ = r.Remove(tmp)
			return Response{}, ioFail(err, "write %q", p)
		}
		if err := placedIs(r, t.rel, want); err != nil {
			return Response{}, err
		}
		return Response{Size: int64(len(body))}, nil
	}
	if err := h.placeNoReplace(r, tmp, t.rel); err != nil {
		_ = r.Remove(tmp)
		return Response{}, err
	}
	return Response{Size: int64(len(body))}, nil
}

// openedIsTheFile checks what was opened, not what was checked: os.Root
// follows a link that stays inside the root, so the name must still be a
// regular file, not a link, and the very file the descriptor holds.
func openedIsTheFile(r *os.Root, rel string, f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	li, err := r.Lstat(rel)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || !li.Mode().IsRegular() || !os.SameFile(fi, li) {
		return errors.New("not a regular file, or changed while it was opened")
	}
	return nil
}
