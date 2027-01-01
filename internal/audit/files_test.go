package audit

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

func mp4(media int) string {
	box := func(kind string, n int) string {
		return string(binary.BigEndian.AppendUint32(nil, uint32(8+n))) + kind + strings.Repeat("\x00", n)
	}
	return box("ftyp", 8) + box("moov", 20) + box("mdat", media)
}

// checked runs r over files and returns each outcome as "result detail".
func checked(t *testing.T, r FileRun, files []ledger.AuditFile) (map[string]string, error) {
	t.Helper()
	got := map[string]string{}
	r.Save = func(_ context.Context, c ledger.FileCheck) error {
		got[c.FileID] = strings.TrimSpace(c.Result + " " + c.Detail)
		return nil
	}
	if r.Local == nil {
		r.Local = func(p string) string { return p }
	}
	err := r.Check(context.Background(), files)
	return got, err
}

func memWith(contents map[string]string) *vfs.Mem {
	m := vfs.NewMem()
	for p, c := range contents {
		m.Files[p], m.Contents[p] = true, c
	}
	return m
}

func TestQuickFileChecks(t *testing.T) {
	whole := mp4(500)
	m := memWith(map[string]string{"/a": whole, "/cut": whole[:len(whole)-9], "/other": "plain text in a file", "/grew": whole})
	n := int64(len(whole))
	got, err := checked(t, FileRun{FS: m, Workers: 4}, []ledger.AuditFile{
		{ID: "a", Path: "/a", Size: n}, {ID: "cut", Path: "/cut", Size: n - 9}, {ID: "other", Path: "/other", Size: 20},
		{ID: "grew", Path: "/grew", Size: 100}, {ID: "gone", Path: "/gone", Size: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"a": "ok", "cut": "damaged cut short: the last 9 B of the video are missing", "other": "unknown not a kind",
		"grew": "damaged 552 B on disk, where the server knows 100 B", "gone": "damaged not on disk",
	} {
		if !strings.HasPrefix(got[id], want) {
			t.Errorf("%s: %q, want %q", id, got[id], want)
		}
	}
}

func TestALibraryOutOfReachIsNoDamage(t *testing.T) {
	var files []ledger.AuditFile
	for i := range 50 {
		files = append(files, ledger.AuditFile{ID: fmt.Sprint(i), Path: fmt.Sprintf("/v/%d", i), Size: 1})
	}
	got, err := checked(t, FileRun{FS: memWith(nil), Workers: 3}, files)
	if !errors.Is(err, ErrUnreachable) || len(got) != 0 {
		t.Errorf("nothing there: %v %v", got, err)
	}
	if got, err := checked(t, FileRun{FS: memWith(nil)}, files[:1]); !errors.Is(err, ErrUnreachable) || len(got) != 0 {
		t.Errorf("one file: %v %v", got, err)
	}
	// Others that are there prove that these are gone.
	if got, err := checked(t, FileRun{FS: memWith(map[string]string{"/ok": "x"}), Known: []string{"/nope", "/ok"}}, files); err != nil || len(got) != 50 {
		t.Errorf("a known file is there: %d %v", len(got), err)
	}
	down := memWith(map[string]string{"/v/0": "x"})
	down.DownAfter = 1
	if got, err := checked(t, FileRun{FS: down}, files); !errors.Is(err, vfs.ErrBackendDown) || len(got) > 1 {
		t.Errorf("connection lost: %v %v", got, err)
	}
}

// The full check, with real files and the real ffmpeg.
func TestFullFileCheck(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	for name, args := range map[string][]string{
		"good.mp4": {"-c:v", "mpeg4"},
		"good.mkv": {"-c:v", "mpeg4"},
	} {
		cmd := exec.Command("ffmpeg", append(append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=20", "-g", "10"}, args...), at(name))...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("ffmpeg cannot make a clip: %v %s", err, out)
		}
	}
	good, err := os.ReadFile(at("good.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	hole := append([]byte{}, good...)
	for i := len(hole) / 3; i < len(hole)/2; i++ {
		hole[i] = 0xA5
	}
	mkv, err := os.ReadFile(at("good.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"hole.mp4": hole, "half.mkv": mkv[:len(mkv)/2], "text.mp4": []byte("no video here")} {
		if err := os.WriteFile(at(name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var files []ledger.AuditFile
	for _, name := range []string{"good.mp4", "good.mkv", "hole.mp4", "half.mkv", "text.mp4"} {
		st, err := os.Stat(at(name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, ledger.AuditFile{ID: name, Path: at(name), Size: st.Size(), Duration: 20})
	}
	got, err := checked(t, FileRun{FS: vfs.NewLocal(), Full: true}, files)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"good.mp4": "ok", "good.mkv": "ok", "hole.mp4": "damaged plays ", "half.mkv": "damaged plays for ", "text.mp4": "damaged ffmpeg cannot play it: ",
	} {
		if !strings.HasPrefix(got[id], want) || want == "ok" && got[id] != want || strings.Contains(got[id], "127.0.0.1") || strings.Contains(got[id], "0x") {
			t.Errorf("%s: %q, want %q", id, got[id], want)
		}
	}
	if _, err := checked(t, FileRun{FS: vfs.NewLocal(), Full: true, FFmpeg: at("no-such")}, files[:1]); err == nil {
		t.Error("a missing ffmpeg passes")
	}
}
