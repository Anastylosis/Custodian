package cli

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"image"
	"image/jpeg"
	"net/http"
	"strconv"

	"github.com/Anastylosis/Custodian/internal/pictures"
)

//go:embed frames.html
var framesHTML string

var framesPage = template.Must(template.New("frames").Parse(framesHTML))

type frameView struct {
	ID, At string
	N      int
}

type pairView struct {
	A, B, Found, More string
	Rows              [2][]frameView
}

// serveFrames is the part of the review page that takes time: the group's
// copies compared, and their frames side by side.
func (h *reviewHandler) serveFrames(w http.ResponseWriter, r *http.Request) {
	g, ok, err := h.l.GroupBySignature(r.Context(), r.PathValue("signature"))
	if err != nil || !ok {
		http.NotFound(w, r)
		return
	}
	files, err := h.l.PrimaryFiles(r.Context(), g.SceneIDs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var views []pairView
	for _, p := range pairsOf(g.SceneIDs) {
		c := h.sheets.compare(r.Context(), p[0], p[1], files)
		v := pairView{A: p[0], B: p[1], Found: c.found(), More: c.more(files)}
		if len(c.missing) == 0 {
			for _, m := range pictures.Moments(c.Result, c.sa, c.sb, 8) {
				v.Rows[0] = append(v.Rows[0], frameView{p[0], clock(c.sa[m.A].At), m.A})
				v.Rows[1] = append(v.Rows[1], frameView{p[1], clock(c.sb[m.B].At), m.B})
			}
		}
		views = append(views, v)
	}
	var b bytes.Buffer
	if err := framesPage.Execute(&b, views); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b.Bytes())
}

func (h *reviewHandler) serveFrame(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if _, idErr := strconv.ParseUint(id, 10, 63); err != nil || idErr != nil {
		http.NotFound(w, r)
		return
	}
	st, err := h.sheets.strip(r.Context(), id)
	if err != nil || n < 0 || n >= len(st) {
		http.NotFound(w, r)
		return
	}
	writeJPEG(w, st[n].Image)
}

func writeJPEG(w http.ResponseWriter, m image.Image) {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 88}); err != nil {
		http.Error(w, "no frame", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=600")
	_, _ = w.Write(b.Bytes())
}

func clock(sec float64) string {
	s := int(sec)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}
