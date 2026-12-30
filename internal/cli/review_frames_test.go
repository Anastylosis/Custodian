package cli

import (
	"image/jpeg"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestReviewShowsFramesOfBothCopies(t *testing.T) {
	l, srv := compareLedger(t), pictureServer(t)
	h, err := newReviewHandler(&config.Config{Stash: config.Stash{URL: srv.URL}}, l, stash.NewClient(srv.URL), []string{ledger.VerdictMistag}, 5, bareCommand)
	if err != nil {
		t.Fatal(err)
	}
	page := reviewGet(h, "GET", "127.0.0.1:1", "/").Body.String()
	for _, want := range []string{`<iframe src="/frames/h1&#43;h2&#43;h3&#43;h4"`, "custodian groups confirm h1&#43;h2&#43;h3&#43;h4 --keep 2"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	w := reviewGet(h, "GET", "127.0.0.1:1", "/frames/h1+h2+h3+h4")
	body := w.Body.String()
	for _, want := range []string{"1 and 2: same footage", "1 and 3: no shared footage", "no frames for 4", `src="/frame/1/`, `src="/frame/2/`} {
		if !strings.Contains(body, want) {
			t.Errorf("frames lack %q", want)
		}
	}
	if p := w.Header().Get("Content-Security-Policy"); !strings.Contains(p, "frame-ancestors 'self'") {
		t.Errorf("policy = %q: the page could not show it", p)
	}
	w = reviewGet(h, "GET", "127.0.0.1:1", "/frame/1/3")
	if _, err := jpeg.Decode(w.Body); err != nil || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("frame: %v, %s", err, w.Header().Get("Content-Type"))
	}
	for _, path := range []string{"/frame/1/36", "/frame/1/-1", "/frame/x/1", "/frame/4/0", "/frames/none"} {
		if w := reviewGet(h, "GET", "127.0.0.1:1", path); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, w.Code)
		}
	}
	if w := reviewGet(h, "GET", "evil.test", "/frame/1/3"); w.Code != http.StatusForbidden {
		t.Errorf("another host = %d, want 403", w.Code)
	}
}

func TestSameSetupIsReadyToPaste(t *testing.T) {
	old := flagConfigPath
	t.Cleanup(func() { flagConfigPath = old })
	dir := t.TempDir()
	flagConfigPath = filepath.Join(dir, "it's mine", "config.yaml")
	got := sameSetup(filepath.Join(dir, "l.sqlite"))("groups", "confirm", "h1+h2", "--keep", "7")
	for _, want := range []string{" groups confirm h1+h2 --keep 7 --config ", "config.yaml", " --ledger ", "l.sqlite"} {
		if !strings.Contains(got, want) {
			t.Errorf("command %q lacks %q", got, want)
		}
	}
	for in, want := range map[string]string{"a b": "'a b'", "it's": `'it'\''s'`, "h1+h2": "h1+h2", "$(x)": "'$(x)'", "": "''"} {
		if w := shellWord(in, false); w != want {
			t.Errorf("shellWord(%q) = %s, want %s", in, w, want)
		}
	}
	if w := shellWord(`C:\My Files\l.sqlite`, true); w != `"C:\My Files\l.sqlite"` {
		t.Errorf("windows: %s", w)
	}
}
