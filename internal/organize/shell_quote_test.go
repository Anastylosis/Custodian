package organize

import (
	"os/exec"
	"testing"
)

func TestShellQuoteRoundTrips(t *testing.T) {
	for _, s := range []string{"/s/a\nb.srt", "/s/Don't $(id) `x` \\n.srt", `C:\My Videos\it's.srt`} {
		out, err := exec.Command("sh", "-c", "printf %s "+shellQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("%q -> %q (%v)", s, out, err)
		}
		t.Logf("note: %q", pinnedNote(s))
	}
}
