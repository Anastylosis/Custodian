package pictures

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand/v2"
	"strings"
	"testing"
)

// film is a made-up video: every shot a random picture, held for a few frames
// and changing a little in each.
type film struct{ frames []*image.RGBA }

func shoot(seed uint64, n int) film {
	r := rand.New(rand.NewPCG(seed, 7))
	var f film
	var blobs [6][6]int
	for i := range n {
		if i%3 == 0 {
			for b := range blobs {
				blobs[b] = [6]int{r.IntN(160), r.IntN(90), 15 + r.IntN(40), r.IntN(256), r.IntN(256), r.IntN(256)}
			}
		}
		m := image.NewRGBA(image.Rect(0, 0, 160, 90))
		for y := range 90 {
			for x := range 160 {
				c := color.RGBA{40, 40, 50, 255}
				for _, b := range blobs {
					if dx, dy := x-b[0]-i%3*3, y-b[1]; dx*dx+dy*dy < b[2]*b[2] {
						c = color.RGBA{uint8(b[3]), uint8(b[4]), uint8(b[5]), 255}
					}
				}
				m.Set(x, y, c)
			}
		}
		f.frames = append(f.frames, m)
	}
	return f
}

func (f film) then(g film) film {
	return film{append(append([]*image.RGBA{}, f.frames...), g.frames...)}
}

func (f film) darker() film {
	var out film
	for _, m := range f.frames {
		d := image.NewRGBA(m.Bounds())
		for i := range m.Pix {
			d.Pix[i] = uint8(int(m.Pix[i])*6/10 + 10)
		}
		out.frames = append(out.frames, d)
	}
	return out
}

// strip puts the film through a real sheet and its index, one frame every sec
// seconds.
func (f film) strip(t *testing.T, sec float64) Strip {
	t.Helper()
	const cols = 9
	sheet := image.NewRGBA(image.Rect(0, 0, cols*160, (len(f.frames)+cols-1)/cols*90))
	vtt := "WEBVTT\n\n"
	stamp := func(s float64) string {
		return fmt.Sprintf("%02d:%02d:%06.3f", int(s)/3600, int(s)/60%60, s-float64(int(s)/60*60))
	}
	for i, m := range f.frames {
		x, y := i%cols*160, i/cols*90
		for py := range 90 {
			copy(sheet.Pix[sheet.PixOffset(x, y+py):], m.Pix[m.PixOffset(0, py):m.PixOffset(0, py)+160*4])
		}
		vtt += fmt.Sprintf("%s --> %s\nabc_sprite.jpg#xywh=%d,%d,160,90\n\n", stamp(float64(i)*sec), stamp(float64(i+1)*sec), x, y)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, sheet, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	s, err := Parse(b.Bytes(), []byte(vtt))
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != len(f.frames) {
		t.Fatalf("Parse gave %d frames, want %d", len(s), len(f.frames))
	}
	return s
}

func TestCompare(t *testing.T) {
	x, y, intro := shoot(1, 60), shoot(2, 60), shoot(3, 25)
	black := film{}
	for range 60 {
		black.frames = append(black.frames, image.NewRGBA(image.Rect(0, 0, 160, 90)))
	}
	cut := film{append(append([]*image.RGBA{}, x.frames[:25]...), x.frames[32:]...)}
	for _, tc := range []struct {
		name string
		a, b film
		want Kind
	}{
		{"the same video", x, x, Same},
		{"graded darker", x, x.darker(), Same},
		{"an intro in front", x, intro.then(x), Longer},
		{"another video after it", x, x.then(y), Longer},
		{"a piece cut out", x, cut, Longer},
		{"another video", x, y, Different},
		{"nothing but black", x, black, Unsure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := tc.a.strip(t, 10), tc.b.strip(t, 10)
			for _, r := range []Result{
				Compare(a, b, float64(len(a))*10, float64(len(b))*10),
				Compare(b, a, float64(len(b))*10, float64(len(a))*10),
			} {
				if r.Kind != tc.want {
					t.Errorf("Compare = %s (%.2f, %d matches), want %s", r.Kind, r.Score, len(r.Matches), tc.want)
				}
			}
		})
	}
}

func TestMatchesNameTheSameMoment(t *testing.T) {
	x, intro := shoot(1, 60), shoot(3, 25)
	a, b := x.strip(t, 10), intro.then(x).strip(t, 10)
	r := Compare(a, b, 600, 850)
	if len(r.Matches) < 50 {
		t.Fatalf("%d matches, want nearly all 60", len(r.Matches))
	}
	for _, m := range r.Matches {
		if d := m.B - m.A - 25; d < -1 || d > 1 {
			t.Errorf("frame %d matched with %d, want about %d", m.A, m.B, m.A+25)
		}
	}
	if got := Moments(r, a, b, 8); len(got) != 8 || got[0] == got[7] {
		t.Errorf("Moments = %v, want 8 spread out", got)
	}
}

func TestMomentsOfDifferentVideosStayInside(t *testing.T) {
	a, b := shoot(1, 60).strip(t, 10), shoot(2, 11).strip(t, 10)
	for _, m := range Moments(Result{Kind: Different}, a, b, 8) {
		if m.A < 0 || m.A >= len(a) || m.B < 0 || m.B >= len(b) {
			t.Errorf("%v is outside the strips", m)
		}
	}
}

func TestParseRefusesWhatIsNoSheet(t *testing.T) {
	var small bytes.Buffer
	if err := jpeg.Encode(&small, image.NewRGBA(image.Rect(0, 0, 160, 90)), nil); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		sheet []byte
		vtt   string
	}{
		"not a picture":     {[]byte("<html>"), "00:00:00.000 --> 00:00:01.000\nx#xywh=0,0,160,90"},
		"no index":          {small.Bytes(), "WEBVTT\n"},
		"outside the sheet": {small.Bytes(), "00:00:00.000 --> 00:00:01.000\nx#xywh=900,0,160,90"},
		"huge numbers":      {small.Bytes(), "00:00:00.000 --> 00:00:01.000\nx#xywh=" + strings.Repeat("9", 30) + ",0,160,90"},
	} {
		if s, err := Parse(tc.sheet, []byte(tc.vtt)); err == nil {
			t.Errorf("%s: Parse gave %d frames, want an error", name, len(s))
		}
	}
}
