package fsplugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/sidecar"
)

// lib is a temporary library: one root, a Handler confined to it, and a
// sibling directory outside it for the escapes to aim at.
type lib struct {
	t       *testing.T
	root    string
	outside string
	h       *Handler
}

func newLib(t *testing.T) *lib {
	t.Helper()
	base := t.TempDir()
	l := &lib{t: t, root: filepath.Join(base, "lib"), outside: filepath.Join(base, "outside")}
	for _, d := range []string{l.root, l.outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l.h = NewHandler(StaticRoots{l.root})
	return l
}

// in builds a path under the root; out, one under the outside directory.
func (l *lib) in(elem ...string) string {
	return filepath.Join(append([]string{l.root}, elem...)...)
}

func (l *lib) out(elem ...string) string {
	return filepath.Join(append([]string{l.outside}, elem...)...)
}

func (l *lib) put(p, body string) string {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		l.t.Fatal(err)
	}
	return p
}

func (l *lib) body(p string) string {
	l.t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		l.t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func (l *lib) missing(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, os.ErrNotExist)
}

func (l *lib) do(args map[string]any) Response {
	return l.h.Handle(context.Background(), args)
}

// names lists a directory, for asserting that no temporary was left behind.
func (l *lib) names(dir string) []string {
	l.t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		l.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func wantOK(t *testing.T, r Response) {
	t.Helper()
	if !r.OK {
		t.Fatalf("want ok, got %s: %s", r.Code, r.Message)
	}
}

func wantCode(t *testing.T, r Response, code string) {
	t.Helper()
	if r.OK || r.Code != code {
		t.Fatalf("want code %q, got ok=%v code=%q message=%q", code, r.OK, r.Code, r.Message)
	}
	if r.Message == "" {
		t.Errorf("a %q refusal should say why", code)
	}
}

// everyOp builds one request per operation (rename twice, once per end)
// aimed at p, so a confinement rule can be shown to hold for all of them
// rather than for the one that happened to be tested.
func (l *lib) everyOp(p string) map[string]map[string]any {
	good := l.in("good.en.srt")
	return map[string]map[string]any{
		"readdir":    {"op": "readdir", "path": p},
		"exists":     {"op": "exists", "path": p},
		"mkdirall":   {"op": "mkdirall", "path": p},
		"remove":     {"op": "remove", "path": p},
		"read":       {"op": "read", "path": p},
		"write":      {"op": "write", "path": p, "content": b64("x")},
		"rename-src": {"op": "rename", "src": p, "dst": good},
		"rename-dst": {"op": "rename", "src": good, "dst": p},
	}
}

// The allow-list is a copy (see Extensions for why); this is what keeps it one.
func TestExtensionsMatchTheSidecarPackage(t *testing.T) {
	got := append([]string(nil), Extensions...)
	want := append([]string(nil), sidecar.DefaultExtensions...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("fsplugin.Extensions = %v, sidecar.DefaultExtensions = %v: a sidecar custodian moves would be refused by the plugin, or the reverse", got, want)
	}
}

func TestVersion(t *testing.T) {
	// No roots at all: a probe must not depend on reaching Stash.
	h := NewHandler(failingRoots{})
	r := h.Handle(context.Background(), map[string]any{"op": "version"})
	wantOK(t, r)
	if r.Version != Version || r.Protocol != Protocol {
		t.Errorf("version = %q/%d, want %q/%d", r.Version, r.Protocol, Version, Protocol)
	}
}

func TestBadRequests(t *testing.T) {
	l := newLib(t)
	for name, args := range map[string]map[string]any{
		"no op":              {},
		"unknown op":         {"op": "chmod", "path": l.in("clip.en.srt")},
		"op not a string":    {"op": 7},
		"no path":            {"op": "exists"},
		"path not a string":  {"op": "exists", "path": 12},
		"write no content":   {"op": "write", "path": l.in("clip.en.srt")},
		"write bad content":  {"op": "write", "path": l.in("clip.en.srt"), "content": "not base64!"},
		"write content type": {"op": "write", "path": l.in("clip.en.srt"), "content": 5},
	} {
		t.Run(name, func(t *testing.T) { wantCode(t, l.do(args), CodeBadRequest) })
	}
}

func TestCancelledContext(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("clip.en.srt"), "body")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := l.h.Handle(ctx, map[string]any{"op": "remove", "path": src})
	wantCode(t, r, CodeIO)
	if l.missing(src) {
		t.Error("a cancelled operation removed the file")
	}
}

// Rule 1: absolute and already clean, no ".." element — for every operation.
func TestRule1_PathMustBeAbsoluteAndClean(t *testing.T) {
	l := newLib(t)
	sep := string(filepath.Separator)
	bad := map[string]string{
		"relative":        filepath.Join("lib", "clip.en.srt"),
		"dotdot escape":   l.root + sep + ".." + sep + "outside" + sep + "clip.en.srt",
		"dotdot inside":   l.root + sep + "a" + sep + ".." + sep + "clip.en.srt",
		"dot element":     l.root + sep + "." + sep + "clip.en.srt",
		"doubled sep":     l.root + sep + sep + "clip.en.srt",
		"trailing sep":    l.root + sep + "clip.en.srt" + sep,
		"nul byte":        l.root + sep + "clip\x00.en.srt",
		"bare name":       "clip.en.srt",
		"trailing dotdot": l.root + sep + "..",
	}
	for name, p := range bad {
		for op, args := range l.everyOp(p) {
			t.Run(name+"/"+op, func(t *testing.T) { wantCode(t, l.do(args), CodeForbidden) })
		}
	}
	// Dots inside a name are not an element: the rule must not be a substring
	// match.
	ok := l.put(l.in("clip..v2.en.srt"), "body")
	wantOK(t, l.do(map[string]any{"op": "read", "path": ok}))
}

// Rule 2: under a configured root, by a separator-aware comparison.
func TestRule2_PathMustBeUnderALibraryRoot(t *testing.T) {
	l := newLib(t)
	// The trap: "<root>2" shares the root as a string prefix and nothing else.
	neighbour := l.root + "2"
	if err := os.MkdirAll(neighbour, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{
		"outside":          l.put(l.out("clip.en.srt"), "outside"),
		"prefix neighbour": l.put(filepath.Join(neighbour, "clip.en.srt"), "neighbour"),
		"parent of root":   filepath.Dir(l.root),
	} {
		for op, args := range l.everyOp(p) {
			t.Run(name+"/"+op, func(t *testing.T) { wantCode(t, l.do(args), CodeForbidden) })
		}
	}
	if got := l.body(l.out("clip.en.srt")); got != "outside" {
		t.Errorf("a file outside the library was changed: %q", got)
	}
	if got := l.body(filepath.Join(neighbour, "clip.en.srt")); got != "neighbour" {
		t.Errorf("a file in the prefix neighbour was changed: %q", got)
	}
}

func TestRule2_Under(t *testing.T) {
	sep := string(filepath.Separator)
	root := filepath.Join(sep+"data", "lib")
	tests := []struct {
		root, p string
		want    bool
	}{
		{root, root, true},
		{root, root + sep + "a.srt", true},
		{root, root + "2" + sep + "a.srt", false},
		{root, root + "2", false},
		{root, sep + "data", false},
		{root, sep + "dat", false},
		{sep, sep + "anything" + sep + "a.srt", true}, // a root that already ends in a separator
	}
	for _, tc := range tests {
		if got := under(tc.root, tc.p); got != tc.want {
			t.Errorf("under(%q, %q) = %v, want %v", tc.root, tc.p, got, tc.want)
		}
	}
}

func TestRule2_RootsAreNormalisedAndUnusableOnesIgnored(t *testing.T) {
	l := newLib(t)
	p := l.put(l.in("clip.en.srt"), "body")
	// A trailing separator is how Stash may well spell it; relative and empty
	// entries admit nothing rather than something surprising.
	l.h = NewHandler(StaticRoots{"", "relative", l.root + string(filepath.Separator)})
	wantOK(t, l.do(map[string]any{"op": "read", "path": p}))

	// A root that is not there right now (an unmounted share) admits nothing:
	// its real location cannot be established, so nothing can be shown to lie
	// under it.
	gone := filepath.Join(filepath.Dir(l.root), "not-mounted")
	l.h = NewHandler(StaticRoots{gone})
	wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": filepath.Join(gone, "sub")}), CodeForbidden)
	if !l.missing(gone) {
		t.Error("a missing root was created")
	}
}

func TestRule2_NoRootsMeansNothingIsPermitted(t *testing.T) {
	l := newLib(t)
	p := l.put(l.in("clip.en.srt"), "body")
	l.h = NewHandler(StaticRoots{})
	for op, args := range l.everyOp(p) {
		t.Run(op, func(t *testing.T) { wantCode(t, l.do(args), CodeRoots) })
	}
}

func TestRootsOpAnswersWhatTheProbeNeeds(t *testing.T) {
	l := newLib(t)
	if r := l.do(map[string]any{"op": "roots"}); !r.OK || r.Size != 1 {
		t.Errorf("roots = %+v, want ok with one root", r)
	}
	l.h = NewHandler(failingRoots{})
	wantCode(t, l.do(map[string]any{"op": "roots"}), CodeRoots)
	l.h = NewHandler(StaticRoots{})
	wantCode(t, l.do(map[string]any{"op": "roots"}), CodeRoots)
}

func TestRule2_RootLookupFailureIsARootsError(t *testing.T) {
	l := newLib(t)
	p := l.put(l.in("clip.en.srt"), "body")
	l.h = NewHandler(failingRoots{})
	r := l.do(map[string]any{"op": "remove", "path": p})
	wantCode(t, r, CodeRoots)
	if !strings.Contains(r.Message, "stash unreachable") {
		t.Errorf("message should carry the cause, got %q", r.Message)
	}
	if l.missing(p) {
		t.Error("the file was removed although the roots could not be read")
	}
}

type failingRoots struct{}

func (failingRoots) Roots(context.Context) ([]string, error) {
	return nil, errors.New("stash unreachable")
}

// countingRoots shows the lookup happens once per Handler, not once per path.
type countingRoots struct {
	roots []string
	calls int
}

func (c *countingRoots) Roots(context.Context) ([]string, error) {
	c.calls++
	return c.roots, nil
}

func TestRootsAreLookedUpOncePerOperation(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("a.en.srt"), "body")
	cr := &countingRoots{roots: []string{l.root}}
	l.h = NewHandler(cr)
	wantOK(t, l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("b.en.srt")}))
	if cr.calls != 1 {
		t.Errorf("roots looked up %d times for one rename, want 1", cr.calls)
	}
}

// symlink creates a link or skips the test where the platform will not allow
// it (Windows without developer mode or the privilege).
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks not permitted here: %v", err)
	}
}

// Rule 3: a link inside the library must not lead out of it.
func TestRule3_SymlinkedDirectoryLeadingOutIsRefused(t *testing.T) {
	l := newLib(t)
	secret := l.put(l.out("clip.en.srt"), "outside")
	symlink(t, l.outside, l.in("escape"))

	for op, args := range l.everyOp(l.in("escape", "clip.en.srt")) {
		t.Run(op, func(t *testing.T) { wantCode(t, l.do(args), CodeForbidden) })
	}
	// Not-yet-existing paths are resolved through their deepest existing
	// ancestor, so creating something new through the link is refused too.
	wantCode(t, l.do(map[string]any{"op": "write", "path": l.in("escape", "new", "clip.de.srt"), "content": b64("x")}), CodeForbidden)
	wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("escape", "new", "deeper")}), CodeForbidden)

	if got := l.body(secret); got != "outside" {
		t.Errorf("the file outside the library was changed: %q", got)
	}
	if !l.missing(l.out("new")) {
		t.Error("a directory was created outside the library")
	}
}

// Rule 3: the final element must not be a symlink, even one pointing inside.
func TestRule3_FinalSymlinkIsRefused(t *testing.T) {
	l := newLib(t)
	target := l.put(l.in("real.en.srt"), "real")
	l.put(l.in("good.en.srt"), "good")
	link := l.in("link.en.srt")
	symlink(t, target, link)
	outLink := l.in("out.en.srt")
	symlink(t, l.put(l.out("clip.en.srt"), "outside"), outLink)

	for _, p := range []string{link, outLink} {
		for op, args := range l.everyOp(p) {
			t.Run(filepath.Base(p)+"/"+op, func(t *testing.T) { wantCode(t, l.do(args), CodeForbidden) })
		}
	}
	if l.body(target) != "real" || l.body(l.out("clip.en.srt")) != "outside" {
		t.Error("a link's target was changed")
	}
	if l.missing(link) || l.missing(outLink) {
		t.Error("a refused operation still removed the link")
	}
}

func TestRule3_DanglingSymlinkIsRefused(t *testing.T) {
	l := newLib(t)
	symlink(t, l.out("not-there"), l.in("dangling"))
	r := l.do(map[string]any{"op": "write", "path": l.in("dangling", "clip.en.srt"), "content": b64("x")})
	wantCode(t, r, CodeForbidden)
	wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("dangling", "sub")}), CodeForbidden)
	if !l.missing(l.out("not-there")) {
		t.Error("something was created through a dangling link")
	}
}

// A path outside the library is not let in because a link points inside.
func TestRule3_LinkFromOutsidePointingInIsRefused(t *testing.T) {
	l := newLib(t)
	l.put(l.in("clip.en.srt"), "body")
	symlink(t, l.root, l.out("way-in"))
	wantCode(t, l.do(map[string]any{"op": "remove", "path": l.out("way-in", "clip.en.srt")}), CodeForbidden)
	if l.missing(l.in("clip.en.srt")) {
		t.Error("the file was removed through a path outside the library")
	}
}

// Links that stay inside the library, and a root that is itself a link, are
// ordinary NAS layouts and must keep working.
func TestRule3_LinksThatStayInsideAreAllowed(t *testing.T) {
	l := newLib(t)
	l.put(l.in("pool", "clip.en.srt"), "body")
	symlink(t, l.in("pool"), l.in("alias"))
	r := l.do(map[string]any{"op": "read", "path": l.in("alias", "clip.en.srt")})
	wantOK(t, r)
	if r.Content != b64("body") {
		t.Errorf("content = %q", r.Content)
	}
	// A linked folder is where Stash reports videos; listing it must work.
	if r := l.do(map[string]any{"op": "readdir", "path": l.in("alias")}); !r.OK || len(r.Entries) != 1 {
		t.Errorf("readdir of a linked folder = %+v, want its one entry", r)
	}
	wantOK(t, l.do(map[string]any{"op": "exists", "path": l.in("alias")}))
	// A linked folder is a folder to create into; a link to a file is not a caption.
	wantOK(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("alias")}))
	symlink(t, l.in("pool", "clip.en.srt"), l.in("link.en.srt"))
	wantCode(t, l.do(map[string]any{"op": "exists", "path": l.in("link.en.srt")}), CodeForbidden)
	wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("link.en.srt")}), CodeForbidden)
	outside := t.TempDir()
	symlink(t, outside, l.in("out"))
	wantCode(t, l.do(map[string]any{"op": "readdir", "path": l.in("out")}), CodeForbidden)

	linkedRoot := filepath.Join(filepath.Dir(l.root), "linked-root")
	symlink(t, l.root, linkedRoot)
	l.h = NewHandler(StaticRoots{linkedRoot})
	wantOK(t, l.do(map[string]any{"op": "readdir", "path": linkedRoot}))
	wantOK(t, l.do(map[string]any{"op": "read", "path": filepath.Join(linkedRoot, "pool", "clip.en.srt")}))
}

// Rule 4: only sidecars, by extension, compared case-insensitively.
func TestRule4_OnlySidecarExtensions(t *testing.T) {
	l := newLib(t)
	l.put(l.in("good.en.srt"), "good")
	for _, name := range []string{"clip.mp4", "clip.mkv", "clip.nfo", "clip", "clip.srt.bak", "clip.mp4.sj-partial", ".sj-partial"} {
		p := l.put(l.in(name), "precious")
		for _, op := range []string{"remove", "read", "write", "rename-src", "rename-dst"} {
			t.Run(name+"/"+op, func(t *testing.T) { wantCode(t, l.do(l.everyOp(p)[op]), CodeForbidden) })
		}
		if l.body(p) != "precious" {
			t.Errorf("%s was changed", name)
		}
	}
	// Extension case is the filesystem's business, not a reason to refuse.
	for _, name := range []string{"CLIP.EN.SRT", "clip.Ass", "clip.vtt", "clip.idx", "clip.sub", "clip.ssa", "clip.smi"} {
		p := l.put(l.in(name), "body")
		wantOK(t, l.do(map[string]any{"op": "read", "path": p}))
	}
}

// Rule 4: never a directory, whatever it is called.
func TestRule4_DirectoriesAreNeverReadRemovedOrRenamed(t *testing.T) {
	l := newLib(t)
	dir := l.in("folder.srt")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l.put(l.in("good.en.srt"), "good")
	for _, op := range []string{"remove", "read", "write", "rename-src", "rename-dst"} {
		t.Run(op, func(t *testing.T) { wantCode(t, l.do(l.everyOp(dir)[op]), CodeForbidden) })
	}
	// An empty directory is exactly what os.Remove would happily delete.
	if l.missing(dir) {
		t.Error("remove deleted a directory")
	}
}

func TestRule4_MkdirAllOnlyUnderARoot(t *testing.T) {
	l := newLib(t)
	wantOK(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("Some Performer", "2026")}))
	if fi, err := os.Stat(l.in("Some Performer", "2026")); err != nil || !fi.IsDir() {
		t.Fatalf("directory not created: %v", err)
	}
	// Idempotent, and the root itself is a legal argument.
	wantOK(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("Some Performer", "2026")}))
	wantOK(t, l.do(map[string]any{"op": "mkdirall", "path": l.root}))

	wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": l.out("made")}), CodeForbidden)
	if !l.missing(l.out("made")) {
		t.Error("a directory was created outside the library")
	}
	// A file in the way is the filesystem's refusal, not a confinement one.
	l.put(l.in("clip.en.srt"), "body")
	wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("clip.en.srt", "sub")}), CodeIO)
}

// Rule 5: rename never overwrites, and says "exists" and "not_exist" by code.
func TestRule5_RenameNeverOverwrites(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("a.en.srt"), "new")
	dst := l.put(l.in("b.en.srt"), "PRECIOUS")
	wantCode(t, l.do(map[string]any{"op": "rename", "src": src, "dst": dst}), CodeExists)
	if l.body(dst) != "PRECIOUS" || l.body(src) != "new" {
		t.Error("a refused rename changed a file")
	}
}

func TestRule5_RenameMissingSource(t *testing.T) {
	l := newLib(t)
	wantCode(t, l.do(map[string]any{"op": "rename", "src": l.in("gone.en.srt"), "dst": l.in("b.en.srt")}), CodeNotExist)
	if !l.missing(l.in("b.en.srt")) {
		t.Error("a destination appeared from a missing source")
	}
}

func TestRule5_RenameMovesAndCreatesTheDirectory(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("inbox", "clip.en.srt"), "body")
	dst := l.in("Some Performer", "2026", "Some Scene.en.srt")
	wantOK(t, l.do(map[string]any{"op": "rename", "src": src, "dst": dst}))
	if !l.missing(src) || l.body(dst) != "body" {
		t.Error("rename did not move the file")
	}
	if got := l.names(filepath.Dir(dst)); len(got) != 1 {
		t.Errorf("leftovers beside the destination: %v", got)
	}
}

// errCrossDevice stands in for EXDEV, and for a filesystem with no hard links
// at all: either way os.Link fails with something that is not "exists".
var errCrossDevice = &os.LinkError{Op: "link", Err: errors.New("invalid cross-device link")}

func TestRule5_RenameAcrossFilesystemsCopiesVerifiesAndDeletes(t *testing.T) {
	l := newLib(t)
	l.h.link = func(_ *os.Root, _, _ string) error { return errCrossDevice }
	src := l.put(l.in("inbox", "clip.en.srt"), strings.Repeat("subtitle line\n", 1000))
	want := l.body(src)
	dst := l.in("filed", "clip.en.srt")
	wantOK(t, l.do(map[string]any{"op": "rename", "src": src, "dst": dst}))
	if !l.missing(src) {
		t.Error("the source survived a cross-filesystem move")
	}
	if l.body(dst) != want {
		t.Error("the copy does not match the source")
	}
	if got := l.names(filepath.Dir(dst)); len(got) != 1 || got[0] != "clip.en.srt" {
		t.Errorf("a temporary was left beside the destination: %v", got)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o644 {
			t.Errorf("mode = %v, want 0644 so the rest of the household can read it", fi.Mode().Perm())
		}
	}
}

// The destination appearing between the check and the placement is the race
// the no-overwrite primitive exists for; the fallback path must refuse it too,
// and must not leave its temporary or lose the source.
func TestRule5_RenameFallbackStillRefusesAnOccupiedDestination(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("a.en.srt"), "new")
	dst := l.in("filed", "b.en.srt")
	l.h.link = func(_ *os.Root, _, _ string) error {
		l.put(dst, "PRECIOUS") // it appears mid-operation
		return errCrossDevice
	}
	wantCode(t, l.do(map[string]any{"op": "rename", "src": src, "dst": dst}), CodeExists)
	if l.body(dst) != "PRECIOUS" || l.body(src) != "new" {
		t.Error("the race was lost: a file changed")
	}
	if got := l.names(filepath.Dir(dst)); len(got) != 1 {
		t.Errorf("a temporary was left behind: %v", got)
	}
}

func TestRule5_LinkReportingExistsIsExists(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("a.en.srt"), "new")
	l.h.link = func(_ *os.Root, _, _ string) error { return &os.LinkError{Op: "link", Err: os.ErrExist} }
	wantCode(t, l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("b.en.srt")}), CodeExists)
	if l.body(src) != "new" {
		t.Error("the source was lost")
	}
}

func TestRule5_SourceVanishingMidRenameIsNotExist(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("a.en.srt"), "new")
	l.h.link = func(r *os.Root, old, _ string) error {
		_ = r.Remove(old)
		return &os.LinkError{Op: "link", Err: os.ErrNotExist}
	}
	wantCode(t, l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("b.en.srt")}), CodeNotExist)

	// And when only the copy notices it is gone.
	src = l.put(l.in("c.en.srt"), "new")
	l.h.link = func(r *os.Root, old, _ string) error {
		_ = r.Remove(old)
		return errCrossDevice
	}
	wantCode(t, l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("d.en.srt")}), CodeNotExist)
}

// Rule 6: read and write carry base64 content under a hard cap.
func TestRule6_WriteThenRead(t *testing.T) {
	l := newLib(t)
	p := l.in("Some Performer", "clip.en.srt")
	body := "1\n00:00:01,000 --> 00:00:02,000\nhello\n"
	w := l.do(map[string]any{"op": "write", "path": p, "content": b64(body)})
	wantOK(t, w)
	if w.Size != int64(len(body)) {
		t.Errorf("write size = %d, want %d", w.Size, len(body))
	}
	if got := l.names(filepath.Dir(p)); len(got) != 1 || got[0] != "clip.en.srt" {
		t.Errorf("a temporary was left behind: %v", got)
	}
	r := l.do(map[string]any{"op": "read", "path": p})
	wantOK(t, r)
	got, err := base64.StdEncoding.DecodeString(r.Content)
	if err != nil || string(got) != body || r.Size != int64(len(body)) {
		t.Errorf("read back %q (size %d, err %v)", got, r.Size, err)
	}

	// An empty file is a legal subtitle-shaped thing and must round-trip.
	empty := l.in("empty.en.srt")
	wantOK(t, l.do(map[string]any{"op": "write", "path": empty, "content": ""}))
	wantOK(t, l.do(map[string]any{"op": "read", "path": empty}))
}

func TestRule6_WriteNeverOverwritesASidecar(t *testing.T) {
	l := newLib(t)
	p := l.put(l.in("clip.en.srt"), "PRECIOUS")
	wantCode(t, l.do(map[string]any{"op": "write", "path": p, "content": b64("new")}), CodeExists)
	if l.body(p) != "PRECIOUS" {
		t.Error("write overwrote an existing sidecar")
	}
	if got := l.names(l.root); len(got) != 1 {
		t.Errorf("a temporary was left behind: %v", got)
	}
}

// The file appearing after the check: the link refuses it, the fallback
// refuses it, and neither leaves a temporary.
func TestRule6_WriteLosesTheRaceSafely(t *testing.T) {
	for name, linkErr := range map[string]error{
		"link says exists":  &os.LinkError{Op: "link", Err: os.ErrExist},
		"link unsupported":  errCrossDevice,
		"real link, racing": nil,
	} {
		t.Run(name, func(t *testing.T) {
			l := newLib(t)
			p := l.in("clip.en.srt")
			l.h.link = func(r *os.Root, oldname, newname string) error {
				l.put(p, "PRECIOUS")
				if linkErr == nil {
					return r.Link(oldname, newname)
				}
				return linkErr
			}
			wantCode(t, l.do(map[string]any{"op": "write", "path": p, "content": b64("new")}), CodeExists)
			if l.body(p) != "PRECIOUS" {
				t.Error("the race was lost: the file changed")
			}
			if got := l.names(l.root); len(got) != 1 {
				t.Errorf("a temporary was left behind: %v", got)
			}
		})
	}
}

func TestRule6_WriteWithoutHardLinksStillPlacesTheFile(t *testing.T) {
	l := newLib(t)
	l.h.link = func(_ *os.Root, _, _ string) error { return errCrossDevice }
	p := l.in("clip.en.srt")
	wantOK(t, l.do(map[string]any{"op": "write", "path": p, "content": b64("body")}))
	if l.body(p) != "body" {
		t.Error("content not placed")
	}
	if got := l.names(l.root); len(got) != 1 {
		t.Errorf("a temporary was left behind: %v", got)
	}
}

// A stale ".sj-partial" is the debris of an interrupted vfs.Move. Answering
// "exists" for it would be read by prune as "the survivor already has this
// caption", and the source would be deleted as redundant — so it is replaced.
func TestRule6_WriteReplacesAStalePartial(t *testing.T) {
	l := newLib(t)
	p := l.put(l.in("clip.en.srt"+PartialSuffix), "half a subti")
	wantOK(t, l.do(map[string]any{"op": "write", "path": p, "content": b64("the whole subtitle")}))
	if l.body(p) != "the whole subtitle" {
		t.Errorf("partial = %q", l.body(p))
	}
	if got := l.names(l.root); len(got) != 1 {
		t.Errorf("a temporary was left behind: %v", got)
	}
	// And the move's last step: the partial renamed onto the real name.
	wantOK(t, l.do(map[string]any{"op": "rename", "src": p, "dst": l.in("clip.en.srt")}))
	if l.body(l.in("clip.en.srt")) != "the whole subtitle" {
		t.Error("the partial was not renamed into place")
	}
}

func TestRule6_SizeCap(t *testing.T) {
	l := newLib(t)

	// Read: a sparse file one byte over, so the test costs no disk.
	big := l.in("big.en.srt")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxContentBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	wantCode(t, l.do(map[string]any{"op": "read", "path": big}), CodeTooLarge)

	// Write: one byte over, and well over (refused before it is decoded).
	for _, n := range []int{MaxContentBytes + 1, MaxContentBytes * 2} {
		content := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'a'}, n))
		p := l.in("huge.en.srt")
		wantCode(t, l.do(map[string]any{"op": "write", "path": p, "content": content}), CodeTooLarge)
		if !l.missing(p) {
			t.Error("an oversized write left a file")
		}
	}

	// Exactly the cap is allowed, both ways.
	atCap := l.in("cap.en.srt")
	content := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'a'}, MaxContentBytes))
	wantOK(t, l.do(map[string]any{"op": "write", "path": atCap, "content": content}))
	r := l.do(map[string]any{"op": "read", "path": atCap})
	wantOK(t, r)
	if r.Size != MaxContentBytes {
		t.Errorf("size = %d", r.Size)
	}
}

func TestRule6_ReadMissing(t *testing.T) {
	l := newLib(t)
	wantCode(t, l.do(map[string]any{"op": "read", "path": l.in("gone.en.srt")}), CodeNotExist)
}

// Rule 7: readdir of a missing directory is empty, not an error.
func TestRule7_ReadDir(t *testing.T) {
	l := newLib(t)
	r := l.do(map[string]any{"op": "readdir", "path": l.in("nowhere")})
	wantOK(t, r)
	if len(r.Entries) != 0 {
		t.Errorf("entries = %v, want none", r.Entries)
	}

	l.put(l.in("Some Performer", "clip.mp4"), "video bytes")
	l.put(l.in("Some Performer", "clip.en.srt"), "12345")
	if err := os.MkdirAll(l.in("Some Performer", "extras"), 0o755); err != nil {
		t.Fatal(err)
	}
	r = l.do(map[string]any{"op": "readdir", "path": l.in("Some Performer")})
	wantOK(t, r)
	got := map[string]Entry{}
	for _, e := range r.Entries {
		got[e.Name] = e
	}
	want := map[string]Entry{
		// Videos are listed — sidecar planning needs the siblings — they just
		// cannot be touched.
		"clip.mp4":    {Name: "clip.mp4", Size: 11},
		"clip.en.srt": {Name: "clip.en.srt", Size: 5},
		"extras":      {Name: "extras", IsDir: true},
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %v", r.Entries)
	}
	for name, e := range want {
		if got[name] != e {
			t.Errorf("entry %q = %+v, want %+v", name, got[name], e)
		}
	}

	wantCode(t, l.do(map[string]any{"op": "readdir", "path": l.in("Some Performer", "clip.en.srt")}), CodeBadRequest)
}

func TestExists(t *testing.T) {
	l := newLib(t)
	l.put(l.in("Some Performer", "clip.mp4"), "video")
	for p, want := range map[string]bool{
		l.in("Some Performer", "clip.mp4"):    true, // any kind of file
		l.in("Some Performer"):                true, // and directories
		l.root:                                true,
		l.in("Some Performer", "clip.en.srt"): false,
		l.in("nowhere", "deeper", "x.srt"):    false,
	} {
		r := l.do(map[string]any{"op": "exists", "path": p})
		wantOK(t, r)
		if r.Exists != want {
			t.Errorf("exists(%s) = %v, want %v", p, r.Exists, want)
		}
	}
}

func TestRemove(t *testing.T) {
	l := newLib(t)
	p := l.put(l.in("clip.en.srt"), "body")
	wantOK(t, l.do(map[string]any{"op": "remove", "path": p}))
	if !l.missing(p) {
		t.Error("file still there")
	}
	// Missing is fine, as with the local and SSH backends.
	wantOK(t, l.do(map[string]any{"op": "remove", "path": p}))
}

// Rule 3 at the moment of use: a link swapped in after the checks still
// cannot lead out of the library, for a read, a write or a remove.
func TestRule3_ASwapAfterTheChecksStaysInside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink swaps need privileges on Windows")
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.en.srt")
	if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"read", "remove", "write"} {
		t.Run(op, func(t *testing.T) {
			l := newLib(t)
			dir := l.in("d")
			p := filepath.Join(dir, "secret.en.srt")
			if op != "write" {
				l.put(p, "inside")
			} else if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			l.h.afterConfine = func() {
				_ = os.RemoveAll(dir)
				symlink(t, outside, dir)
			}
			args := map[string]any{"op": op, "path": p}
			if op == "write" {
				args["path"] = filepath.Join(dir, "new.en.srt")
				args["content"] = b64("evil")
			}
			r := l.do(args)
			if r.OK && op == "read" && r.Content == b64("SECRET") {
				t.Fatal("read returned a file outside the library")
			}
			if b, err := os.ReadFile(secret); err != nil || string(b) != "SECRET" {
				t.Errorf("the file outside the library was touched: %q, %v", b, err)
			}
			if _, err := os.Stat(filepath.Join(outside, "new.en.srt")); err == nil {
				t.Error("write created a file outside the library")
			}
		})
	}
}

// A link that stays inside the library, swapped in after the checks, cannot
// make a read or a copy hand back a video under a caption's name.
func TestRule4_ASwapToAVideoInsideIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink swaps need privileges on Windows")
	}
	for _, op := range []string{"read", "rename"} {
		t.Run(op, func(t *testing.T) {
			l := newLib(t)
			l.put(l.in("other", "clip.mp4"), "VIDEO-BYTES")
			p := l.put(l.in("d", "clip.en.srt"), "caption")
			l.h.link = func(_ *os.Root, _, _ string) error { return errCrossDevice }
			swapped := false
			l.h.afterConfine = func() {
				if swapped {
					return
				}
				swapped = true
				_ = os.Remove(p)
				if err := os.Symlink(filepath.Join("..", "other", "clip.mp4"), p); err != nil {
					t.Fatal(err)
				}
			}
			args := map[string]any{"op": op, "path": p}
			if op == "rename" {
				args = map[string]any{"op": "rename", "src": p, "dst": l.in("e", "clip.en.srt")}
			}
			r := l.do(args)
			if r.OK {
				t.Fatalf("%s through a swapped-in link succeeded: %+v", op, r)
			}
			if b, err := os.ReadFile(l.in("e", "clip.en.srt")); err == nil {
				t.Errorf("the video was copied under a caption's name: %q", b)
			}
		})
	}
}

// Under a caption's name only a regular file exists: a folder, or a link to
// one, would let prune delete a subtitle on the strength of "already there".
func TestExistsAnswersForCaptionNamesOnlyWithAFile(t *testing.T) {
	l := newLib(t)
	if err := os.MkdirAll(l.in("pool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.in("dir.en.srt"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantCode(t, l.do(map[string]any{"op": "exists", "path": l.in("dir.en.srt")}), CodeForbidden)
	if runtime.GOOS != "windows" {
		symlink(t, l.in("pool"), l.in("link.en.srt"))
		wantCode(t, l.do(map[string]any{"op": "exists", "path": l.in("link.en.srt")}), CodeForbidden)
	}
}

// A VobSub .sub runs to tens of megabytes; a move that has to copy it must
// still carry it, as rename carries no content over the wire.
func TestRule5_RenameCopiesALargeSubtitle(t *testing.T) {
	l := newLib(t)
	l.h.link = func(_ *os.Root, _, _ string) error { return errCrossDevice }
	src := l.put(l.in("a", "clip.sub"), strings.Repeat("x", 20<<20))
	dst := l.in("b", "clip.sub")
	wantOK(t, l.do(map[string]any{"op": "rename", "src": src, "dst": dst}))
	if fi, err := os.Stat(dst); err != nil || fi.Size() != 20<<20 {
		t.Errorf("destination = %v, %v; want the whole 20 MiB", fi, err)
	}
}

// The name a link or rename places is checked afterwards: a symlink swapped
// in at the source, or at write's temporary, is taken back, not planted under
// a caption's name.
func TestRule3_ASymlinkSwappedInAtTheLinkIsTakenBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink swaps need privileges on Windows")
	}
	for _, op := range []string{"rename", "write"} {
		t.Run(op, func(t *testing.T) {
			l := newLib(t)
			l.put(l.in("other", "clip.mp4"), "VIDEO")
			src := l.put(l.in("d", "clip.en.srt"), "caption")
			dst := l.in("e", "clip.en.srt")
			l.h.link = func(r *os.Root, oldname, newname string) error {
				_ = r.Remove(oldname)
				if err := r.Symlink(filepath.Join("..", "other", "clip.mp4"), oldname); err != nil {
					t.Fatal(err)
				}
				return r.Link(oldname, newname)
			}
			args := map[string]any{"op": "rename", "src": src, "dst": dst}
			if op == "write" {
				args = map[string]any{"op": "write", "path": dst, "content": b64("new")}
			}
			if r := l.do(args); r.OK {
				t.Fatalf("%s placed a swapped-in link: %+v", op, r)
			}
			if fi, err := os.Lstat(dst); err == nil {
				t.Errorf("%s left %s (%v) under the caption's name", op, dst, fi.Mode())
			}
		})
	}
}

// A caption another tool renames onto the destination after the link is left
// alone: placement refuses, it does not delete someone else's file.
func TestRule5_APlacementNeverDeletesAnotherRegularFile(t *testing.T) {
	l := newLib(t)
	src := l.put(l.in("d", "clip.en.srt"), "ours")
	dst := l.in("e", "clip.en.srt")
	theirs := l.put(l.in("x", "theirs.en.srt"), "THEIRS")
	l.h.link = func(r *os.Root, oldname, newname string) error {
		if err := r.Link(oldname, newname); err != nil {
			return err
		}
		return os.Rename(theirs, dst)
	}
	if r := l.do(map[string]any{"op": "rename", "src": src, "dst": dst}); r.OK {
		t.Fatalf("rename succeeded over a replaced destination: %+v", r)
	}
	if l.body(dst) != "THEIRS" || l.body(src) != "ours" {
		t.Errorf("dst %q, src %q; want theirs kept and ours untouched", l.body(dst), l.body(src))
	}
}
