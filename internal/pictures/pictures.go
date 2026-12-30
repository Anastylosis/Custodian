// Package pictures tells whether two videos show the same footage, from the
// sheets of small frames a media server makes for its seek bar. A phash cannot:
// it samples the whole video, so an added intro or a longer cut shifts it.
package pictures

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg" // the servers' sheets
	_ "image/png"  // in case one changes its mind
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Frame is one picture of a video and the second it was taken at.
type Frame struct {
	At    float64
	Image image.Image
	look  []float32 // nil for a frame too plain to compare
}

// Strip is a video's frames, in order.
type Strip []Frame

const (
	maxPixels = 100_000_000
	maxFrames = 200
	lookW     = 24
	lookH     = 14
)

var cue = regexp.MustCompile(`([\d:.]+)\s+-->[^\n]*\r?\n[^\n]*#xywh=(\d+),(\d+),(\d+),(\d+)`)

// Parse cuts a sheet into frames by its WebVTT file. More than 200 are thinned
// out evenly.
func Parse(sheet, vtt []byte) (Strip, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(sheet))
	if err != nil {
		return nil, fmt.Errorf("pictures: reading the sheet: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxPixels/cfg.Height {
		return nil, fmt.Errorf("pictures: a sheet of %d by %d pixels", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(sheet))
	if err != nil {
		return nil, fmt.Errorf("pictures: reading the sheet: %w", err)
	}
	all := image.NewRGBA(src.Bounds())
	draw.Draw(all, all.Bounds(), src, src.Bounds().Min, draw.Src)

	cues := cue.FindAllSubmatch(vtt, -1)
	step := (len(cues) + maxFrames - 1) / maxFrames
	var out Strip
	for i, m := range cues {
		if i%step != 0 {
			continue
		}
		at, err := seconds(string(m[1]))
		if err != nil {
			return nil, err
		}
		var box [4]int
		for k := range box {
			if box[k], err = strconv.Atoi(string(m[k+2])); err != nil || box[k] > maxPixels {
				return nil, errors.New("pictures: the sheet's index is not readable")
			}
		}
		r := image.Rect(box[0], box[1], box[0]+box[2], box[1]+box[3]).Add(all.Bounds().Min)
		if r.Empty() || !r.In(all.Bounds()) {
			continue // the servers' last row can be short
		}
		part := all.SubImage(r).(*image.RGBA)
		out = append(out, Frame{At: at, Image: part, look: lookOf(part)})
	}
	if len(out) == 0 {
		return nil, errors.New("pictures: the sheet's index names no frames")
	}
	return out, nil
}

func seconds(s string) (float64, error) {
	total := 0.0
	for _, part := range strings.Split(s, ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, fmt.Errorf("pictures: %q is not a time", s)
		}
		total = total*60 + v
	}
	return total, nil
}

// lookOf shrinks a frame, without its edges where logos sit, to a unit vector
// free of brightness, contrast and tint.
func lookOf(m *image.RGBA) []float32 {
	b := m.Bounds()
	b = image.Rect(b.Min.X+b.Dx()/10, b.Min.Y+b.Dy()/10, b.Max.X-b.Dx()/10, b.Max.Y-b.Dy()/10)
	if b.Dx() < lookW || b.Dy() < lookH {
		return nil
	}
	v := make([]float64, 0, lookW*lookH*3)
	var mean [3]float64
	var grey, grey2 float64
	for y := range lookH {
		for x := range lookW {
			var sum [3]float64
			x0, x1 := b.Min.X+x*b.Dx()/lookW, b.Min.X+(x+1)*b.Dx()/lookW
			y0, y1 := b.Min.Y+y*b.Dy()/lookH, b.Min.Y+(y+1)*b.Dy()/lookH
			for py := y0; py < y1; py++ {
				for px := x0; px < x1; px++ {
					i := m.PixOffset(px, py)
					for c := range sum {
						sum[c] += float64(m.Pix[i+c])
					}
				}
			}
			n := float64((x1 - x0) * (y1 - y0))
			g := 0.0
			for c := range sum {
				v = append(v, sum[c]/n)
				mean[c] += sum[c] / n / (lookW * lookH)
				g += sum[c] / n / 3
			}
			grey += g / (lookW * lookH)
			grey2 += g * g / (lookW * lookH)
		}
	}
	if grey2-grey*grey < 36 {
		return nil // black, a fade, a plain card
	}
	norm := 0.0
	for i := range v {
		v[i] -= mean[i%3]
		norm += v[i] * v[i]
	}
	norm = math.Sqrt(norm)
	out := make([]float32, len(v))
	for i := range v {
		out[i] = float32(v[i] / norm)
	}
	return out
}

// Kind is what a comparison found.
type Kind string

// The kinds. None of them is a ruling: a mirrored, cropped or very dark copy
// can look like another video.
const (
	Same      Kind = "same footage"
	Longer    Kind = "same footage, one runs longer"
	Unsure    Kind = "not sure"
	Different Kind = "no shared footage found"
)

// Match is a pair of frames that show the same moment, by index.
type Match struct{ A, B int }

// Result is a comparison of two strips.
type Result struct {
	Kind    Kind
	Score   float64
	Matches []Match
}

const (
	alike      = 0.7 // how close two frames have to be to count at all
	sureScore  = 1.0 // unrelated videos reached 0.5 at most
	noiseScore = 0.2
	maxSkip    = 8
	minUsable  = 10
)

// Compare looks for a run of moments that both videos show in the same order
// and at about the same pace, wherever it starts in either. Footage put in or
// taken out in between costs a little, so a different cut still matches.
func Compare(a, b Strip, durationA, durationB float64) Result {
	if usable(a) < minUsable || usable(b) < minUsable {
		return Result{Kind: Unsure}
	}
	score, matches := run(a, b)
	r := Result{Kind: Different, Score: score, Matches: matches}
	switch {
	case score >= sureScore && math.Abs(durationA-durationB) > 0.1*min(durationA, durationB):
		r.Kind = Longer
	case score >= sureScore:
		r.Kind = Same
	case score >= noiseScore:
		r.Kind = Unsure
	}
	return r
}

func usable(s Strip) int {
	n := 0
	for _, f := range s {
		if f.look != nil {
			n++
		}
	}
	return n
}

func run(a, b Strip) (float64, []Match) {
	type cell struct {
		score float64
		from  Match
	}
	none := Match{-1, -1}
	best, end := 0.0, none
	pace := max(step(a), step(b))
	if pace <= 0 {
		return 0, nil
	}
	grid := make([][]cell, len(a))
	for i := range a {
		grid[i] = make([]cell, len(b))
		for j := range b {
			gain := dot(a[i].look, b[j].look) - alike
			if gain <= 0 {
				continue
			}
			c := cell{score: gain, from: none}
			for back := 1; back <= maxSkip && back <= i; back++ {
				for k := 0; k <= j; k++ {
					p := grid[i-back][k].score
					if p <= 0 || gain+p <= c.score {
						continue
					}
					drift := math.Abs((b[j].At-b[k].At)-(a[i].At-a[i-back].At))/pace - 1
					s := gain + p - 0.05*min(max(drift, 0), 6) - 0.02*float64(back-1)
					if s > c.score {
						c = cell{s, Match{i - back, k}}
					}
				}
			}
			grid[i][j] = c
			if c.score > best {
				best, end = c.score, Match{i, j}
			}
		}
	}
	var out []Match
	for m := end; m != none; m = grid[m.A][m.B].from {
		out = append([]Match{m}, out...)
	}
	return best, out
}

func step(s Strip) float64 {
	if len(s) < 2 {
		return 0
	}
	return (s[len(s)-1].At - s[0].At) / float64(len(s)-1)
}

func dot(a, b []float32) float64 {
	if a == nil || b == nil {
		return -1
	}
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return float64(s)
}

// Moments picks up to n pairs of frames to show side by side: matched ones
// where there are enough, else frames spread over both videos.
func Moments(r Result, a, b Strip, n int) []Match {
	if r.Kind != Different && len(r.Matches) >= 2 {
		return spread(r.Matches, n)
	}
	out := make([]Match, 0, n)
	for i := range n {
		at := (float64(i) + 0.5) / float64(n)
		out = append(out, Match{int(at * float64(len(a))), int(at * float64(len(b)))})
	}
	return out
}

func spread(m []Match, n int) []Match {
	if len(m) <= n {
		return m
	}
	out := make([]Match, 0, n)
	for i := range n {
		out = append(out, m[i*(len(m)-1)/(n-1)])
	}
	return out
}
