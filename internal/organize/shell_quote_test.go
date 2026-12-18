package organize

import (
	"os/exec"
	"runtime"
	"testing"
)

// pasted is what the user's shell makes of arg: PowerShell on Windows, sh
// elsewhere.
func pasted(t *testing.T, arg string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("powershell", "-NoProfile", "-Command", "[Console]::Write("+arg+")").Output()
		return string(out), err
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	out, err := exec.Command(sh, "-c", "printf %s "+arg).Output()
	return string(out), err
}

func TestShellQuoteRoundTrips(t *testing.T) {
	for _, s := range []string{"/s/a\nb.srt", "/s/Don't $(id) `x` \\n.srt", `C:\My Videos\it's.srt`} {
		out, err := pasted(t, shellQuote(s))
		if err != nil || string(out) != s {
			t.Errorf("%q -> %q (%v)", s, out, err)
		}
		t.Logf("note: %q", pinnedNote(s))
	}
}
