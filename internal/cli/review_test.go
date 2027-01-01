package cli

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// reviewFixture is a review handler over seedDecisionGroups' ledger and a
// Stash, under a path prefix, that serves one cover and wants an API key.
func reviewFixture(t *testing.T, verdicts []string, limit int) (http.Handler, *ledger.Ledger) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("ApiKey") != "topsecret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/stash/scene/4/screenshot":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg"))
		case "/stash/scene/5/screenshot":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<script>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	l := newPlanTestLedger(t)
	seedDecisionGroups(t, l)
	insertSceneFile(t, l, "4", "/data/x.mp4", `<b>"x".mp4`, 1<<30, 1920, 1080, 8_000_000, "h264")

	base := srv.URL + "/stash"
	cfg := &config.Config{Stash: config.Stash{URL: strings.Replace(base, "http://", "http://user:hunter2@", 1)}}
	h, err := newReviewHandler(cfg, l, stash.NewClient(base, stash.WithAPIKey("topsecret")), verdicts, limit, bareCommand)
	if err != nil {
		t.Fatalf("newReviewHandler: %v", err)
	}
	return h, l
}

func bareCommand(args ...string) string { return "custodian " + strings.Join(args, " ") }

func reviewGet(h http.Handler, method, host, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+host+path, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestReviewPage(t *testing.T) {
	h, l := reviewFixture(t, []string{ledger.VerdictProbable, ledger.VerdictConflicted}, 50)
	w := reviewGet(h, "GET", "127.0.0.1:8080", "/")
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("GET / = %d: %s", w.Code, body)
	}
	for _, want := range []string{
		"Showing 1 of 1", `src="/cover/4"`, "/stash/scenes/4", "1920×1080 h264", "8.0 Mbps", "1.00 GiB",
		"&lt;b&gt;", "custodian groups confirm h3&#43;h4", "custodian groups dismiss h3&#43;h4", "no live file",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, not := range []string{"topsecret", "hunter2", "<b>", "h1&#43;h2"} {
		if strings.Contains(body, not) {
			t.Errorf("page holds %q", not)
		}
	}

	// A ruling made while the page is up takes the group off it.
	if _, err := dismissGroup(context.Background(), l, mustGroup(t, l, "h3+h4"), "checked"); err != nil {
		t.Fatal(err)
	}
	if body := reviewGet(h, "GET", "localhost", "/").Body.String(); !strings.Contains(body, "Nothing to review") {
		t.Error("a dismissed group is still on the page")
	}
}

func TestReviewOffersToDismissOneOfSeveral(t *testing.T) {
	h := &reviewHandler{command: bareCommand, sceneURL: func(id string) string { return id }}
	for ids, want := range map[string]string{"1 2 3": "custodian groups dismiss h1+h2 --only 2", "1 2": ""} {
		g := h.group(ledger.Group{Signature: "h1+h2", SceneIDs: strings.Fields(ids), Verdict: ledger.VerdictProbable}, nil)
		if g.Scenes[1].Out != want {
			t.Errorf("%s: %q, want %q", ids, g.Scenes[1].Out, want)
		}
	}
}

func TestReviewLimit(t *testing.T) {
	h, _ := reviewFixture(t, []string{ledger.VerdictCertain}, 1)
	if body := reviewGet(h, "GET", "127.0.0.1", "/").Body.String(); !strings.Contains(body, "Showing 1 of 2") {
		t.Error("page does not say 1 of 2 groups are shown")
	}
}

func TestReviewCoverAndGuards(t *testing.T) {
	h, _ := reviewFixture(t, []string{ledger.VerdictProbable}, 50)
	w := reviewGet(h, "GET", "127.0.0.1:1", "/cover/4")
	if w.Code != http.StatusOK || w.Body.String() != "jpeg" || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("cover 4 = %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	for _, c := range []struct {
		method, host, path string
		want               int
	}{
		{"GET", "127.0.0.1", "/cover/5", http.StatusBadGateway}, // not an image
		{"GET", "127.0.0.1", "/cover/6", http.StatusBadGateway},
		{"GET", "127.0.0.1", "/cover/x", http.StatusNotFound},
		{"GET", "127.0.0.1", "/cover/..%2f4", http.StatusNotFound},
		{"GET", "127.0.0.1", "/other", http.StatusNotFound},
		{"POST", "127.0.0.1", "/", http.StatusMethodNotAllowed},
		{"GET", "rebind.example.test", "/", http.StatusForbidden},
		{"GET", "rebind.example.test:8080", "/cover/4", http.StatusForbidden},
	} {
		if got := reviewGet(h, c.method, c.host, c.path).Code; got != c.want {
			t.Errorf("%s %s%s = %d, want %d", c.method, c.host, c.path, got, c.want)
		}
	}
}

// A scene holding different files has no keeper to confirm.
func TestReviewSingleSceneGroupOffersNoConfirm(t *testing.T) {
	h := &reviewHandler{command: bareCommand, sceneURL: func(id string) string { return id }}
	one := ledger.Group{Signature: "h9", SceneIDs: []string{"9"}, Verdict: ledger.VerdictConflicted,
		Evidence: []ledger.Evidence{{Generator: "multifile", Kind: "multifile_mismatch"}}}
	g := h.group(one, nil)
	if g.Confirm != "" || g.Dismiss != "custodian groups dismiss h9" || !strings.Contains(g.Note, "different files") {
		t.Errorf("Confirm = %q, Dismiss = %q, Note = %q", g.Confirm, g.Dismiss, g.Note)
	}

	one.Verdict, one.Evidence[0].Kind = ledger.VerdictCertain, "multifile"
	if g := h.group(one, nil); g.Confirm != "" || g.Note != "" {
		t.Errorf("identical files: Confirm = %q, Note = %q, want neither", g.Confirm, g.Note)
	}
}

func TestReviewSettledGroupOffersNoCommands(t *testing.T) {
	h := &reviewHandler{command: bareCommand, sceneURL: func(id string) string { return id }}
	g := h.group(ledger.Group{Signature: "h1+h2", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictQuarantined}, nil)
	if g.Confirm != "" || g.Dismiss != "" || !strings.Contains(g.Note, "custodian undo h1+h2") {
		t.Errorf("Confirm = %q, Dismiss = %q, Note = %q", g.Confirm, g.Dismiss, g.Note)
	}
}

func TestReviewStopsWithItsContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntil(ctx, ln, http.NotFoundHandler()) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveUntil = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveUntil did not stop")
	}
}
