package cli

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pictures"
	stash "github.com/Anastylosis/stash-go"
)

// sheetOf is a sheet of 36 small frames, each its own pattern by seed, and its
// index with one frame every ten seconds.
func sheetOf(t *testing.T, seed int) (sheet []byte, index string) {
	t.Helper()
	const cols, w, h = 6, 80, 45
	m := image.NewRGBA(image.Rect(0, 0, cols*w, 6*h))
	index = "WEBVTT\n\n"
	for i := range 36 {
		x0, y0, n := i%cols*w, i/cols*h, (i+1)*(seed*7919+13)
		for y := range h {
			for x := range w {
				k := (x/16+1)*(y/15+3)*n + x/16*seed*31 + y/15*n%17
				m.Set(x0+x, y0+y, color.RGBA{uint8(k * 53), uint8(k * 97), uint8(k * 193), 255})
			}
		}
		index += fmt.Sprintf("00:%02d:%02d.000 --> 00:59:59.000\nx.jpg#xywh=%d,%d,%d,%d\n\n", i*10/60, i*10%60, x0, y0, w, h)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes(), index
}

// pictureServer is a Stash whose scenes 1 and 2 show the same thing, 3
// something else, and 4 has no sheet.
func pictureServer(t *testing.T) *httptest.Server {
	t.Helper()
	seeds := map[string]int{"1": 1, "2": 1, "3": 2}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			var b bytes.Buffer
			_, _ = b.ReadFrom(r.Body)
			for _, id := range []string{"1", "2", "3", "4"} {
				if strings.Contains(b.String(), `"id":"`+id+`"`) {
					fmt.Fprintf(w, `{"data":{"findScene":{"paths":{"sprite":"%[1]s/scene/%[2]s_sprite.jpg","vtt":"%[1]s/scene/%[2]s_thumbs.vtt"}}}}`, srv.URL, id)
					return
				}
			}
		}
		id, kind, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/scene/"), "_")
		seed, ok := seeds[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sheet, index := sheetOf(t, seed)
		if kind == "thumbs.vtt" {
			_, _ = w.Write([]byte(index))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(sheet)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSheetsCompare(t *testing.T) {
	l := compareLedger(t)
	s := newSheets(stash.NewClient(pictureServer(t).URL))
	files, err := l.PrimaryFiles(t.Context(), []string{"1", "2", "3", "4"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ a, b, want string }{
		{"1", "2", string(pictures.Same)}, {"1", "3", string(pictures.Different)}, {"1", "4", "not compared"},
	} {
		c := s.compare(t.Context(), tc.a, tc.b, files)
		if c.found() != tc.want {
			t.Errorf("%s and %s: %s, want %s", tc.a, tc.b, c.found(), tc.want)
		}
		if tc.b == "4" && !strings.Contains(c.more(files), "no frames for 4") {
			t.Errorf("more = %q", c.more(files))
		}
	}
	long := files["2"]
	long.Duration = 900
	files["2"] = long
	if c := s.compare(t.Context(), "1", "2", files); c.Kind != pictures.Longer || !strings.HasPrefix(c.more(files), "2 has 9m0s more") {
		t.Errorf("with a longer copy: %s, %q", c.Kind, c.more(files))
	}
}

func TestSheetsKeepsOnlyTheLastFew(t *testing.T) {
	sheet, index := sheetOf(t, 1)
	s := &sheets{kept: map[string]pictures.Strip{}, fetch: func(_ context.Context, _ string, a, b io.Writer) error {
		_, err := a.Write(sheet)
		if err == nil {
			_, err = b.Write([]byte(index))
		}
		return err
	}}
	for i := range keptSheets + 3 {
		if _, err := s.strip(t.Context(), fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, old := s.kept["0"]; old || len(s.kept) != keptSheets || len(s.order) != keptSheets {
		t.Errorf("kept %d, order %d, first still there: %v", len(s.kept), len(s.order), old)
	}
	var c capped
	if _, err := c.Write(make([]byte, maxSheetBytes+1)); err == nil {
		t.Error("a sheet past the limit was taken")
	}
}

func TestPairsOf(t *testing.T) {
	if got := pairsOf([]string{"1", "2", "3", "4", "5"}); len(got) != 4 || !slices.Contains(got, [2]string{"1", "5"}) {
		t.Errorf("pairsOf five = %v, want each against the first", got)
	}
}
