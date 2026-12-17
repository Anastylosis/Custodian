//go:build !windows

package fsplugin

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// A FIFO swapped in for the copy's source must not hang the plugin.
func TestRule5_CopyDoesNotBlockOnAFIFO(t *testing.T) {
	l := newLib(t)
	l.h.link = func(_ *os.Root, _, _ string) error { return errCrossDevice }
	src := l.put(l.in("a", "clip.en.srt"), "caption")
	swapped := false
	l.h.afterConfine = func() {
		if swapped {
			return
		}
		swapped = true
		_ = os.Remove(src)
		if err := syscall.Mkfifo(src, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan Response, 1)
	go func() { done <- l.do(map[string]any{"op": "rename", "src": src, "dst": l.in("b", "clip.en.srt")}) }()
	select {
	case r := <-done:
		if r.OK {
			t.Errorf("rename of a FIFO succeeded: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rename blocked on a FIFO")
	}
}
