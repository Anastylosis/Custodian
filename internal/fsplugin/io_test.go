package fsplugin

import (
	"os"
	"runtime"
	"testing"
)

// denied makes p unusable for the length of the test. Permission bits mean
// nothing on Windows or to root, so the filesystem-failure tests skip there
// rather than pass for the wrong reason.
func denied(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits do not bind here")
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
}

// A failing filesystem is "io": not a confinement refusal, and above all not
// "exists" or "not_exist", which callers act on.
func TestFilesystemFailuresAreIO(t *testing.T) {
	t.Run("write into a read-only directory", func(t *testing.T) {
		l := newLib(t)
		l.put(l.in("ro", "other.en.srt"), "body")
		denied(t, l.in("ro"), 0o555)
		wantCode(t, l.do(map[string]any{"op": "write", "path": l.in("ro", "clip.en.srt"), "content": b64("x")}), CodeIO)
		if got := l.names(l.in("ro")); len(got) != 1 {
			t.Errorf("leftovers: %v", got)
		}
	})

	t.Run("rename into a read-only directory", func(t *testing.T) {
		l := newLib(t)
		src := l.put(l.in("a.en.srt"), "body")
		l.put(l.in("ro", "other.en.srt"), "body")
		denied(t, l.in("ro"), 0o555)
		wantCode(t, l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("ro", "a.en.srt")}), CodeIO)
		if l.body(src) != "body" {
			t.Error("the source was lost to a failed rename")
		}
	})

	t.Run("rename out of a read-only directory keeps both and says so", func(t *testing.T) {
		l := newLib(t)
		src := l.put(l.in("ro", "a.en.srt"), "body")
		denied(t, l.in("ro"), 0o555)
		r := l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("b.en.srt")})
		wantCode(t, r, CodeIO)
		if l.body(src) != "body" {
			t.Error("the source was lost")
		}
	})

	t.Run("remove from a read-only directory", func(t *testing.T) {
		l := newLib(t)
		p := l.put(l.in("ro", "clip.en.srt"), "body")
		denied(t, l.in("ro"), 0o555)
		wantCode(t, l.do(map[string]any{"op": "remove", "path": p}), CodeIO)
	})

	t.Run("mkdirall under a read-only directory", func(t *testing.T) {
		l := newLib(t)
		l.put(l.in("ro", "other.en.srt"), "body")
		denied(t, l.in("ro"), 0o555)
		wantCode(t, l.do(map[string]any{"op": "mkdirall", "path": l.in("ro", "sub")}), CodeIO)
		wantCode(t, l.do(map[string]any{"op": "write", "path": l.in("ro", "sub", "clip.en.srt"), "content": b64("x")}), CodeIO)
		wantCode(t, l.do(map[string]any{"op": "rename", "src": l.in("ro", "other.en.srt"), "dst": l.in("ro", "sub", "clip.en.srt")}), CodeIO)
	})

	t.Run("readdir of an unreadable directory", func(t *testing.T) {
		l := newLib(t)
		l.put(l.in("locked", "clip.en.srt"), "body")
		denied(t, l.in("locked"), 0o000)
		wantCode(t, l.do(map[string]any{"op": "readdir", "path": l.in("locked")}), CodeIO)
	})

	t.Run("read of an unreadable file", func(t *testing.T) {
		l := newLib(t)
		p := l.put(l.in("clip.en.srt"), "body")
		denied(t, p, 0o000)
		wantCode(t, l.do(map[string]any{"op": "read", "path": p}), CodeIO)
	})
}
