package container

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func box(kind string, n int) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(8+n))
	return append(append(b, kind...), make([]byte, n)...)
}

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func riff(n, claim int) []byte {
	b := binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(claim))
	return append(append(b, "AVI "...), make([]byte, n-4)...)
}

func wmv(data, claim int) []byte {
	head := append(append([]byte{}, asfHeader...), binary.LittleEndian.AppendUint64(nil, 100)...)
	head = append(head, make([]byte, 100-len(head))...)
	head = append(append(head, asfData...), binary.LittleEndian.AppendUint64(nil, uint64(claim))...)
	return append(head, make([]byte, data)...)
}

func TestCheck(t *testing.T) {
	ftyp, moov, mdat := box("ftyp", 16), box("moov", 100), box("mdat", 1000)
	whole := join(ftyp, moov, mdat)
	big := join(ftyp, moov, []byte{0, 0, 0, 1}, []byte("mdat"), binary.BigEndian.AppendUint64(nil, 1016), make([]byte, 1000))
	toEnd := join(ftyp, moov, []byte{0, 0, 0, 0}, []byte("mdat"), make([]byte, 50))
	ebml := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x84, 1, 2, 3, 4}
	segment := []byte{0x18, 0x53, 0x80, 0x67}
	var parts [][]byte
	for range 200 {
		parts = append(parts, box("moof", 8), box("mdat", 8))
	}
	for name, c := range map[string]struct {
		data            []byte
		kind            string
		problem, unsure string
	}{
		"mp4":                          {whole, "mp4", "", ""},
		"index last":                   {join(ftyp, mdat, moov), "mp4", "", ""},
		"64-bit size":                  {big, "mp4", "", ""},
		"64-bit size, cut":             {big[:len(big)-5], "mp4", "the last 5 B of the video are missing", ""},
		"video up to the end":          {toEnd, "mp4", "", ""},
		"a tag after the video":        {join(whole, []byte("some shop's 51 bytes, which are no box at all ......")), "mp4", "", ""},
		"two bytes after the video":    {join(whole, []byte{1, 2}), "mp4", "", ""},
		"cut by 3 bytes":               {whole[:len(whole)-3], "mp4", "the last 3 B of the video are missing", ""},
		"cut in the middle":            {whole[:600], "mp4", "of the video are missing", ""},
		"cut before the index":         {join(ftyp, mdat), "mp4", "no index", ""},
		"cut in the index":             {join(ftyp, mdat, moov[:50]), "mp4", "of its index are missing", ""},
		"index only":                   {join(ftyp, moov), "mp4", "no video", ""},
		"fragments":                    {join(append([][]byte{ftyp, moov}, parts...)...), "mp4", "", "too many parts"},
		"cut in a fragment":            {join(ftyp, moov, box("moof", 8), box("mdat", 80)[:40]), "mp4", "of the video are missing", ""},
		"a senseless size":             {join(ftyp, moov, []byte{0, 0, 0, 3}, []byte("mdat")), "mp4", "make no sense", ""},
		"empty":                        {nil, "", "empty", ""},
		"zeros":                        {make([]byte, 5000), "", "zeros", ""},
		"something else":               {[]byte("this is a text, not a video at all"), "", "", "not a kind"},
		"mkv":                          {join(ebml, segment, []byte{0x84, 1, 2, 3, 4}), "mkv", "", ""},
		"mkv with a tail":              {join(ebml, segment, []byte{0x84, 1, 2, 3, 4, 9, 9, 9}), "mkv", "", ""},
		"mkv cut":                      {join(ebml, segment, []byte{0x84, 1, 2}), "mkv", "the last 2 B of the video are missing", ""},
		"mkv of unknown length":        {join(ebml, segment, []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 7}), "mkv", "", "does not say"},
		"mkv without a segment":        {ebml, "mkv", "no video", ""},
		"avi":                          {riff(200, 200), "avi", "", ""},
		"avi in two parts":             {join(riff(200, 200), riff(300, 300)), "avi", "", ""},
		"avi cut":                      {riff(200, 250), "avi", "the last 50 B of the video are missing", ""},
		"avi cut in its second part":   {join(riff(200, 200), riff(300, 310)), "avi", "the last 10 B", ""},
		"avi never finished":           {riff(200, 0), "avi", "", "does not say"},
		"wmv":                          {wmv(500, 524), "wmv", "", ""},
		"wmv with an index after it":   {join(wmv(500, 524), make([]byte, 80)), "wmv", "", ""},
		"wmv cut":                      {wmv(500, 624), "wmv", "the last 100 B", ""},
		"wmv, live and never finished": {wmv(500, 0), "wmv", "", "does not say"},
		"wmv header only":              {wmv(0, 0)[:90], "wmv", "ends inside its header", ""},
	} {
		got, err := Check(bytes.NewReader(c.data), int64(len(c.data)))
		if err != nil || got.Kind != c.kind || (got.Problem == "") != (c.problem == "") || !strings.Contains(got.Problem, c.problem) ||
			(got.Unsure == "") != (c.unsure == "") || !strings.Contains(got.Unsure, c.unsure) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

// Real files, as ffmpeg writes them: two seconds of its test picture.
func TestCheckRealClips(t *testing.T) {
	dir := "testdata/clips"
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		b, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		r, err := Check(bytes.NewReader(b), int64(len(b)))
		if err != nil || r.Problem != "" {
			t.Errorf("%s: %+v %v", e.Name(), r, err)
		}
		if r.Kind == "" {
			t.Errorf("%s is not known", e.Name())
		}
		n++
		if r, _ := Check(bytes.NewReader(b[:len(b)*2/3]), int64(len(b)*2/3)); r.Problem == "" && r.Unsure == "" {
			t.Errorf("%s cut by a third passes: %+v", e.Name(), r)
		}
	}
	if n == 0 {
		t.Error("no clips were checked")
	}
}

type broken struct{}

func (broken) ReadAt([]byte, int64) (int, error) { return 0, errors.New("read error") }

func TestAFailedReadIsNoVerdict(t *testing.T) {
	if r, err := Check(broken{}, 1000); err == nil || r.Problem != "" {
		t.Errorf("%+v %v", r, err)
	}
}

// counted fails a check that reads on and on.
type counted struct {
	io.ReaderAt
	n int
}

func (c *counted) ReadAt(b []byte, off int64) (int, error) {
	if c.n++; c.n > maxParts+10 {
		panic("does not stop reading")
	}
	if off < 0 {
		panic("reads before the file")
	}
	return c.ReaderAt.ReadAt(b, off)
}

func FuzzCheck(f *testing.F) {
	f.Add(join(box("ftyp", 16), box("moov", 10), box("mdat", 10)))
	f.Add([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x84, 1, 2, 3, 4, 0x18, 0x53, 0x80, 0x67, 0x84, 1, 2, 3, 4})
	f.Add(join(riff(20, 20), riff(30, 30)))
	f.Add(wmv(50, 74))
	f.Add(join(box("ftyp", 0), []byte{0, 0, 0, 1}, []byte("mdat"), bytes.Repeat([]byte{0xFF}, 8)))
	f.Fuzz(func(t *testing.T, b []byte) {
		if _, err := Check(&counted{ReaderAt: bytes.NewReader(b)}, int64(len(b))); err != nil {
			t.Error(err)
		}
	})
}
