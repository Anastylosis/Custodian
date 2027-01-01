package cli

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
	"github.com/spf13/cobra"
)

//go:embed review.html
var reviewHTML string

var reviewPage = template.Must(template.New("review").Parse(reviewHTML))

var (
	flagReviewVerdict string
	flagReviewLimit   int
	flagReviewPort    int
)

func newReviewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review",
		Short: "Show groups side by side, with pictures, on a local web page",
		Long: `Serves a page on this machine only (127.0.0.1) that shows each group's
scenes side by side: cover, runtime, picture, bitrate and size, a link to each
scene on your media server, and the commands that confirm or dismiss the group.
Below them are frames of the same moments in both copies, and whether they look
like the same footage ("custodian groups compare" prints only that).

The page is read-only. Run the command you want in a terminal and reload: a
group you ruled on leaves the page and the next one takes its place. Ctrl-C
stops it.`,
		Args: cobra.NoArgs,
		RunE: runReview,
	}
	cmd.Flags().StringVar(&flagReviewVerdict, "verdict", "probable,conflicted", "comma-separated verdicts to show")
	cmd.Flags().IntVar(&flagReviewLimit, "limit", 50, "limit the number of groups on the page (0 = no limit)")
	cmd.Flags().IntVar(&flagReviewPort, "port", 0, "port to serve on (0 = any free one)")
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runReview(cmd *cobra.Command, _ []string) error {
	cfg, l, srv, cleanup, err := loadLedgerForReading(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	h, err := newReviewHandler(cfg, l, srv, splitVerdicts(flagReviewVerdict), flagReviewLimit, sameSetup(flagGroupsLedger))
	if err != nil {
		return err
	}
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := notifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(flagReviewPort)))
	if err != nil {
		return fmt.Errorf("review: %w", err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "review page at http://%s/ — Ctrl-C stops it\n", ln.Addr())
	return serveUntil(ctx, ln, h)
}

func serveUntil(ctx context.Context, ln net.Listener, h http.Handler) error {
	s := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()
	select {
	case err := <-done:
		return fmt.Errorf("review: %w", err)
	case <-ctx.Done():
		return s.Close()
	}
}

// coverFunc writes a scene's cover to w and returns its content type.
type coverFunc func(ctx context.Context, id string, w io.Writer) (string, error)

type reviewHandler struct {
	l        *ledger.Ledger
	cover    coverFunc
	sceneURL func(id string) string
	command  func(args ...string) string
	sheets   *sheets
	verdicts []string
	limit    int
}

func newReviewHandler(cfg *config.Config, l *ledger.Ledger, srv server.Server, verdicts []string, limit int, command func(args ...string) string) (http.Handler, error) {
	if len(verdicts) == 0 {
		return nil, errors.New("review: --verdict names no verdict")
	}
	kind, raw := cfg.Server()
	base, err := url.Parse(strings.TrimSuffix(raw, "/graphql"))
	if err != nil {
		return nil, fmt.Errorf("review: the server's URL cannot be read")
	}
	base.User = nil

	r := &reviewHandler{l: l, verdicts: verdicts, limit: limit, command: command, sheets: newSheets(srv)}
	page := "scenes"
	if kind == "cove" {
		page = "video"
	}
	r.sceneURL = func(id string) string { return base.JoinPath(page, id).String() }

	switch c := srv.(type) {
	case interface {
		SceneCover(context.Context, string, io.Writer) (string, error)
	}:
		r.cover = c.SceneCover
	case *stash.Client:
		r.cover = func(ctx context.Context, id string, w io.Writer) (string, error) {
			ct, _, err := c.Fetch(ctx, base.JoinPath("scene", id, "screenshot").String(), w)
			return ct, err
		}
	default:
		return nil, errors.New("review: this server offers no covers")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", r.servePage)
	mux.HandleFunc("GET /cover/{id}", r.serveCover)
	mux.HandleFunc("GET /frames/{signature}", r.serveFrames)
	mux.HandleFunc("GET /frame/{id}/{n}", r.serveFrame)
	return localOnly(mux), nil
}

// localOnly refuses a request that reached 127.0.0.1 under another name, so a
// website cannot read the page by pointing its own domain here.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" {
			http.Error(w, "open this page as http://127.0.0.1", http.StatusForbidden)
			return
		}
		ancestors := "'none'"
		if strings.HasPrefix(r.URL.Path, "/frames/") {
			ancestors = "'self'" // the review page shows it
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors "+ancestors)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (h *reviewHandler) serveCover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := strconv.ParseUint(id, 10, 63); err != nil {
		http.NotFound(w, r)
		return
	}
	var b bytes.Buffer
	ct, err := h.cover(r.Context(), id, &b)
	if err != nil || !strings.HasPrefix(ct, "image/") {
		slog.Info("review: no cover", "scene", id, "content_type", ct, "err", err)
		http.Error(w, "no cover", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=600")
	_, _ = w.Write(b.Bytes())
}

func (h *reviewHandler) servePage(w http.ResponseWriter, r *http.Request) {
	data, err := h.page(r.Context())
	var b bytes.Buffer
	if err == nil {
		err = reviewPage.Execute(&b, data)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b.Bytes())
}

type reviewData struct {
	Groups   []reviewGroup
	Total    int
	Verdicts string
}

type reviewGroup struct {
	Short, Verdict, Reason string
	Evidence               []string
	Scenes                 []reviewScene
	Note, Confirm, Dismiss string
	Frames                 string // address of the pictures, "" for one scene
	FramesHeight           int
}

type reviewScene struct {
	ID, URL, Basename, Duration, Picture, Bitrate, Size string
	Known                                               bool
	Keep, Out                                           string
}

func (h *reviewHandler) page(ctx context.Context) (reviewData, error) {
	d := reviewData{Verdicts: strings.Join(h.verdicts, ", ")}
	var groups []ledger.Group
	for _, v := range h.verdicts {
		g, err := h.l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return d, err
		}
		groups = append(groups, g...)
	}
	d.Total = len(groups)
	if h.limit > 0 && len(groups) > h.limit {
		groups = groups[:h.limit]
	}
	files, err := h.l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		return d, err
	}
	for _, g := range groups {
		d.Groups = append(d.Groups, h.group(g, files))
	}
	return d, nil
}

func (h *reviewHandler) group(g ledger.Group, files map[string]ledger.PrimaryFile) reviewGroup {
	out := reviewGroup{
		Short:   shortSignature(g.Signature),
		Verdict: g.Verdict,
		Reason:  g.Reason,
	}
	if err := refuseSettled(g); err != nil {
		out.Note = err.Error()
	} else {
		out.Dismiss = h.command("groups", "dismiss", g.Signature)
		if len(g.SceneIDs) > 1 {
			out.Confirm = h.command("groups", "confirm", g.Signature)
		}
	}
	if n := len(pairsOf(g.SceneIDs)); n > 0 {
		out.Frames = "/frames/" + url.PathEscape(g.Signature)
		out.FramesHeight = min(300*n, 900)
	}
	for _, e := range g.Evidence {
		if e.Kind == "multifile_mismatch" {
			out.Note = "One scene holding different files: split it, or delete the file you do not want, in your media server, then sync."
		}
		out.Evidence = append(out.Evidence, e.Generator+": "+e.Detail)
	}
	for _, id := range g.SceneIDs {
		s := reviewScene{ID: id, URL: h.sceneURL(id)}
		if out.Confirm != "" {
			s.Keep = h.command("groups", "confirm", g.Signature, "--keep", id)
		}
		if out.Dismiss != "" && len(g.SceneIDs) > 2 {
			s.Out = h.command("groups", "dismiss", g.Signature, "--only", id)
		}
		if f, ok := files[id]; ok {
			s.Known = true
			s.Basename = f.Basename
			s.Duration = formatSceneDuration(f.Duration)
			s.Picture = strings.TrimSpace(fmt.Sprintf("%d×%d %s", f.Width, f.Height, f.VideoCodec))
			s.Bitrate = formatBitrate(f.BitRate)
			s.Size = confirm.HumanBytes(f.Size)
		}
		out.Scenes = append(out.Scenes, s)
	}
	return out
}
