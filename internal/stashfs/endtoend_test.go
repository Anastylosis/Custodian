package stashfs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/Anastylosis/Custodian/internal/fsplugin"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// pluginRunner is a Runner with the real plugin on the other end and no Stash
// in between: every call is JSON-encoded, handed to a fresh fsplugin.Handler
// confined to root, and the answer JSON-encoded back — the two trips through
// encoding/json being what Stash's GraphQL and RPC layers do to a real call.
//
// In these tests the "server" is this machine, so its paths are built with
// filepath under t.TempDir(). That is the plugin's notation, not this
// package's: stashfs still only ever passes them along.
type pluginRunner struct {
	t    *testing.T
	root string
	ops  []string
}

func (p *pluginRunner) RunPluginOperation(ctx context.Context, _ string, args map[string]any) (json.RawMessage, error) {
	wire, err := json.Marshal(args)
	if err != nil {
		p.t.Fatalf("args do not survive JSON: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil {
		p.t.Fatal(err)
	}
	op, _ := decoded["op"].(string)
	p.ops = append(p.ops, op)
	// One Handler per call, as one process serves one operation.
	resp := fsplugin.NewHandler(fsplugin.StaticRoots{p.root}).Handle(ctx, decoded)
	return json.Marshal(resp)
}

type server struct {
	t    *testing.T
	root string
	fs   *FS
	run  *pluginRunner
}

func newServer(t *testing.T) *server {
	t.Helper()
	root := filepath.Join(t.TempDir(), "lib")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	run := &pluginRunner{t: t, root: root}
	return &server{t: t, root: root, run: run, fs: New(run, "")}
}

func (s *server) path(elem ...string) string {
	return filepath.Join(append([]string{s.root}, elem...)...)
}

func (s *server) put(p, body string) string {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return p
}

func (s *server) body(p string) string {
	s.t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		s.t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func (s *server) gone(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, os.ErrNotExist)
}

func (s *server) names(dir string) []string {
	s.t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func TestProtocolMatchesThePlugin(t *testing.T) {
	if Protocol != fsplugin.Protocol {
		t.Errorf("stashfs.Protocol = %d, fsplugin.Protocol = %d: bump them together", Protocol, fsplugin.Protocol)
	}
	if MaxContentBytes != fsplugin.MaxContentBytes {
		t.Errorf("stashfs.MaxContentBytes = %d, fsplugin's = %d", MaxContentBytes, fsplugin.MaxContentBytes)
	}
	for code, want := range map[string]string{codeExists: fsplugin.CodeExists, codeNotExist: fsplugin.CodeNotExist, codeTooLarge: fsplugin.CodeTooLarge} {
		if code != want {
			t.Errorf("code %q != %q", code, want)
		}
	}
	s := newServer(t)
	info, err := s.fs.Probe(context.Background())
	if err != nil || info.Version != fsplugin.Version {
		t.Errorf("Probe = %+v, %v", info, err)
	}
}

// The vfs.FS contract, method by method, against the real plugin.
func TestContract(t *testing.T) {
	s := newServer(t)
	ctx := context.Background()

	// ReadDir: a missing directory is (nil, nil).
	entries, err := s.fs.ReadDir(ctx, s.path("nowhere"))
	if err != nil || entries != nil {
		t.Errorf("ReadDir(missing) = %v, %v; want nil, nil", entries, err)
	}

	if err := s.fs.MkdirAll(ctx, s.path("Some Performer", "extras")); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	s.put(s.path("Some Performer", "clip.mp4"), "video bytes")

	// Create + Close, then Open.
	sub := s.path("Some Performer", "clip.en.srt")
	w, err := s.fs.Create(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "12345"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rc, err := s.fs.Open(ctx, sub)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "12345" {
		t.Errorf("Open read %q", got)
	}

	entries, err = s.fs.ReadDir(ctx, s.path("Some Performer"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	want := []vfs.Entry{{Name: "clip.en.srt", Size: 5}, {Name: "clip.mp4", Size: 11}, {Name: "extras", IsDir: true}}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v", entries)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, entries[i], want[i])
		}
	}

	// Exists.
	for p, want := range map[string]bool{sub: true, s.path("Some Performer"): true, s.path("Some Performer", "clip.de.srt"): false} {
		if ok, err := s.fs.Exists(ctx, p); err != nil || ok != want {
			t.Errorf("Exists(%s) = %v, %v; want %v", p, ok, err, want)
		}
	}

	// Rename: moves, never overwrites, names a missing source.
	moved := s.path("Filed", "Some Scene.en.srt")
	if err := s.fs.Rename(ctx, sub, moved); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if !s.gone(sub) || s.body(moved) != "12345" {
		t.Error("Rename did not move the file")
	}
	other := s.put(s.path("Filed", "other.en.srt"), "PRECIOUS")
	if err := s.fs.Rename(ctx, moved, other); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("Rename onto an existing file = %v, want ErrExist", err)
	}
	if s.body(other) != "PRECIOUS" || s.body(moved) != "12345" {
		t.Error("a refused Rename changed a file")
	}
	if err := s.fs.Rename(ctx, sub, s.path("Filed", "new.en.srt")); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("Rename of a missing source = %v, want ErrNotExist", err)
	}
	if _, err := s.fs.Open(ctx, sub); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("Open of a missing file = %v, want ErrNotExist", err)
	}

	// Create never truncates a real sidecar; the refusal is Close's.
	w, _ = s.fs.Create(ctx, other)
	_, _ = io.WriteString(w, "new")
	if err := w.Close(); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("Close over an existing sidecar = %v, want ErrExist", err)
	}
	if s.body(other) != "PRECIOUS" {
		t.Error("Create overwrote a sidecar")
	}

	// Remove: deletes, and a missing file is not an error.
	if err := s.fs.Remove(ctx, moved); err != nil || !s.gone(moved) {
		t.Errorf("Remove = %v", err)
	}
	if err := s.fs.Remove(ctx, moved); err != nil {
		t.Errorf("Remove of a missing file = %v, want nil", err)
	}
}

// What the backend is for must not also be a way around the plugin: a video, a
// path outside the library, and an unclean path are refused end to end, and
// not as "exists" or "not_exist", which callers act on.
func TestConfinementReachesTheCaller(t *testing.T) {
	s := newServer(t)
	ctx := context.Background()
	video := s.put(s.path("clip.mp4"), "video bytes")
	outside := s.put(filepath.Join(filepath.Dir(s.root), "outside", "clip.en.srt"), "outside")
	unclean := s.root + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside" + string(filepath.Separator) + "clip.en.srt"

	for _, p := range []string{video, outside, unclean} {
		err := s.fs.Remove(ctx, p)
		if err == nil || errors.Is(err, vfs.ErrExist) || errors.Is(err, vfs.ErrNotExist) {
			t.Errorf("Remove(%s) = %v, want a plain refusal", p, err)
		}
		if err := s.fs.Rename(ctx, p, s.path("taken.en.srt")); err == nil {
			t.Errorf("Rename(%s) succeeded", p)
		}
		if _, err := s.fs.Open(ctx, p); err == nil {
			t.Errorf("Open(%s) succeeded", p)
		}
	}
	if s.body(video) != "video bytes" || s.body(outside) != "outside" {
		t.Error("a refused operation changed a file")
	}
}

// vfs.Move is the one thing that uses Create, and the reason this backend
// exists: subtitles on the workstation, library behind Stash.
func TestMove_IntoTheLibrary(t *testing.T) {
	s := newServer(t)
	body := "1\n00:00:01,000 --> 00:00:02,000\nhi\n"
	src := vfs.NewMem("/home/me/Subs/clip.en.srt")
	src.Contents["/home/me/Subs/clip.en.srt"] = body
	dst := s.path("Some Performer", "clip.en.srt")

	if err := vfs.Move(context.Background(), src, s.fs, "/home/me/Subs/clip.en.srt", dst); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if s.body(dst) != body {
		t.Error("contents were not carried across")
	}
	if src.Files["/home/me/Subs/clip.en.srt"] {
		t.Error("source still present after a move")
	}
	// Neither vfs.Move's temporary nor the plugin's own may survive: Stash
	// would index the first as a caption.
	if got := s.names(filepath.Dir(dst)); len(got) != 1 || got[0] != "clip.en.srt" {
		t.Errorf("leftovers beside the destination: %v", got)
	}
}

func TestMove_OutOfTheLibrary(t *testing.T) {
	s := newServer(t)
	src := s.put(s.path("Some Performer", "clip.en.srt"), "body")
	dst := vfs.NewMem()

	if err := vfs.Move(context.Background(), s.fs, dst, src, "/home/me/Subs/clip.en.srt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if dst.Contents["/home/me/Subs/clip.en.srt"] != "body" {
		t.Errorf("destination holds %q", dst.Contents["/home/me/Subs/clip.en.srt"])
	}
	if !s.gone(src) {
		t.Error("source still present after a move")
	}
}

func TestMove_NeverOverwrites(t *testing.T) {
	s := newServer(t)
	ctx := context.Background()

	// Into the library.
	mem := vfs.NewMem("/a/x.en.srt")
	mem.Contents["/a/x.en.srt"] = "new"
	taken := s.put(s.path("taken.en.srt"), "PRECIOUS")
	if err := vfs.Move(ctx, mem, s.fs, "/a/x.en.srt", taken); !errors.Is(err, vfs.ErrExist) {
		t.Fatalf("Move over an existing file = %v, want ErrExist", err)
	}
	if s.body(taken) != "PRECIOUS" || !mem.Files["/a/x.en.srt"] {
		t.Error("a refused move changed something")
	}
	for _, op := range s.run.ops {
		if op == "write" || op == "rename" {
			t.Errorf("a refused move still sent %q", op)
		}
	}

	// Out of it.
	mem = vfs.NewMem("/b/y.en.srt")
	mem.Contents["/b/y.en.srt"] = "PRECIOUS"
	if err := vfs.Move(ctx, s.fs, mem, taken, "/b/y.en.srt"); !errors.Is(err, vfs.ErrExist) {
		t.Fatalf("Move over an existing file = %v, want ErrExist", err)
	}
	if mem.Contents["/b/y.en.srt"] != "PRECIOUS" || s.gone(taken) {
		t.Error("a refused move changed something")
	}
}

func TestMove_MissingSource(t *testing.T) {
	s := newServer(t)
	ctx := context.Background()
	if err := vfs.Move(ctx, s.fs, vfs.NewMem(), s.path("nope.en.srt"), "/b/x.en.srt"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("Move of a missing source = %v, want ErrNotExist", err)
	}
	if err := vfs.Move(ctx, vfs.NewMem(), s.fs, "/a/nope.en.srt", s.path("x.en.srt")); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("Move of a missing source = %v, want ErrNotExist", err)
	}
}

// Both ends behind the same Stash: one rename on the server, no content over
// the wire.
func TestMove_SameBackendIsOneRename(t *testing.T) {
	s := newServer(t)
	src := s.put(s.path("inbox", "clip.en.srt"), "body")
	dst := s.path("Some Performer", "clip.en.srt")
	if err := vfs.Move(context.Background(), s.fs, s.fs, src, dst); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if len(s.run.ops) != 1 || s.run.ops[0] != "rename" {
		t.Errorf("ops = %v, want a single rename", s.run.ops)
	}
	if s.body(dst) != "body" || !s.gone(src) {
		t.Error("the file did not move")
	}
}

// An interrupted earlier move leaves "<dst>.sj-partial" behind. The retry must
// succeed — and above all must not report ErrExist, which prune reads as "the
// survivor already has this caption" before deleting the source.
func TestMove_RecoversFromAStalePartial(t *testing.T) {
	s := newServer(t)
	dst := s.path("Some Performer", "clip.en.srt")
	s.put(dst+".sj-partial", "half a subti")
	src := vfs.NewMem("/a/clip.en.srt")
	src.Contents["/a/clip.en.srt"] = "the whole subtitle"

	if err := vfs.Move(context.Background(), src, s.fs, "/a/clip.en.srt", dst); err != nil {
		t.Fatalf("Move over a stale partial = %v", err)
	}
	if s.body(dst) != "the whole subtitle" {
		t.Errorf("destination holds %q", s.body(dst))
	}
	if got := s.names(filepath.Dir(dst)); len(got) != 1 {
		t.Errorf("leftovers: %v", got)
	}
}

// A subtitle too large for the wire fails the move whole: nothing in the
// library, the source untouched.
func TestMove_TooLargeLeavesNothingBehind(t *testing.T) {
	s := newServer(t)
	big := vfs.NewMem("/a/big.en.srt")
	big.Contents["/a/big.en.srt"] = string(make([]byte, MaxContentBytes+1))
	dst := s.path("big.en.srt")

	err := vfs.Move(context.Background(), big, s.fs, "/a/big.en.srt", dst)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Move = %v, want ErrTooLarge", err)
	}
	if !big.Files["/a/big.en.srt"] {
		t.Error("the source was removed")
	}
	if got := s.names(s.root); len(got) != 0 {
		t.Errorf("leftovers in the library: %v", got)
	}
}
