package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	cove "github.com/Anastylosis/cove-go"
)

// Randomized sessions against a real, throwaway Cove: the cross-check of the
// fake Cove the session generators run on. Each session starts from an empty
// library, drops copies of a few clips into it (new videos, and byte-identical
// copies Cove attaches to an existing video), runs custodian's commands in a
// seeded random order, deletes and moves files by hand, then checks what the
// generators' oracle checks: prune never deletes a copy whose content has no
// other copy left outside quarantine, apply and undo delete nothing, and at the
// end every video file on disk is known to custodian.
//
// It runs only when CUSTODIAN_INT_COVE_FUZZ_URL is set, with
// CUSTODIAN_INT_COVE_FUZZ_TOKEN (an API token: commands log in once each, and
// Cove allows about ten logins a minute), CUSTODIAN_INT_COVE_FUZZ_MEDIA (the
// library's only folder, /media, as this machine sees it; EVERYTHING in it
// is deleted) and CUSTODIAN_INT_COVE_FUZZ_CLIPS (alpha.mp4, alpha-low.mp4,
// bravo.mp4, charlie.mp4, charlie-low.mp4). _SEEDS, _START and _STEPS size
// the run.
func TestIntegrationCoveFuzz(t *testing.T) {
	url := os.Getenv("CUSTODIAN_INT_COVE_FUZZ_URL")
	if url == "" {
		t.Skip("CUSTODIAN_INT_COVE_FUZZ_URL not set; skipping the Cove fuzz cross-check")
	}
	envInt := func(k string, def int) int {
		if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
			return n
		}
		return def
	}
	seeds, start, steps := envInt("CUSTODIAN_INT_COVE_FUZZ_SEEDS", 30), envInt("CUSTODIAN_INT_COVE_FUZZ_START", 1), envInt("CUSTODIAN_INT_COVE_FUZZ_STEPS", 12)
	token := os.Getenv("CUSTODIAN_INT_COVE_FUZZ_TOKEN")
	t.Setenv("CUSTODIAN_INT_COVE_FUZZ_TOKEN_VALUE", token)
	media, clips := os.Getenv("CUSTODIAN_INT_COVE_FUZZ_MEDIA"), os.Getenv("CUSTODIAN_INT_COVE_FUZZ_CLIPS")
	if token == "" || media == "" || clips == "" || !filepath.IsAbs(media) {
		t.Fatal("CUSTODIAN_INT_COVE_FUZZ_TOKEN, _MEDIA (absolute) and _CLIPS must all be set")
	}
	c := cove.NewClient(url, cove.WithAPIToken(token))

	var viol []string
	errs, notes := map[string]int{}, map[string]int{}
	for seed := start; seed < start+seeds; seed++ {
		fz := &fuzz{t: t, c: c, url: url, media: media, clips: clips, r: mrand.New(mrand.NewPCG(uint64(seed), 7)),
			errs: errs, notes: notes, seed: seed, files: map[string]int{}, handDel: map[int]int{}}
		fz.run(steps)
		viol = append(viol, fz.viol...)
		t.Logf("seed %d: %d steps, trail %s", seed, steps, strings.Join(fz.trail, " "))
	}
	for _, m := range []map[string]int{errs, notes} {
		for _, k := range slices.Sorted(mapKeys(m)) {
			t.Logf("%5d  %s", m[k], k)
		}
	}
	t.Logf("seeds %d..%d: %d violations", start, start+seeds-1, len(viol))
	for _, v := range viol {
		t.Error(v)
	}
}

func mapKeys(m map[string]int) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

type fuzz struct {
	t            *testing.T
	c            *cove.Client
	url          string
	media, clips string
	r            *mrand.Rand
	seed         int
	dir, ledger  string
	cfg          string
	n            int
	files        map[string]int // every file dropped, by name: content
	handDel      map[int]int    // content: files deleted by hand
	trail        []string
	viol         []string
	errs, notes  map[string]int
}

var fuzzClips = []struct {
	file             string
	content, variant int
}{{"alpha.mp4", 0, 0}, {"alpha-low.mp4", 0, 1}, {"bravo.mp4", 1, 0}, {"charlie.mp4", 2, 0}, {"charlie-low.mp4", 2, 1}}

var fuzzName = regexp.MustCompile(`^s\d+c(\d+)v(\d+)-(\d+)(x?)\.mp4$`)

const fuzzEndpoint = "https://fuzz.invalid/graphql"

func (fz *fuzz) ctx() context.Context { return context.Background() }

func (fz *fuzz) violate(format string, a ...any) {
	fz.viol = append(fz.viol, fmt.Sprintf("seed %d: ", fz.seed)+fmt.Sprintf(format, a...)+" [trail "+strings.Join(fz.trail, " ")+"]")
}

func (fz *fuzz) run(steps int) {
	fz.reset()
	fz.drop()
	fz.drop()
	for i := 0; i < steps && len(fz.viol) == 0; i++ {
		switch w := fz.r.IntN(13); {
		case w < 3:
			fz.drop()
		case w < 5:
			fz.cycle()
		case w < 7:
			fz.custodian(true, "apply", "--commit", "--yes")
		case w < 9:
			fz.custodian(true, "prune", "--age", "0s", "--commit", "--yes")
		case w < 10:
			fz.undo()
		case w < 11:
			fz.handDelete()
		case w < 12:
			fz.handMove()
		default:
			fz.custodian(false, "sync")
		}
	}
	if len(fz.viol) == 0 {
		fz.settle()
	}
	if len(fz.viol) == 0 {
		fz.endChecks()
	}
}

// reset empties Cove's library and the media folder, and makes a fresh
// ledger and config.
func (fz *fuzz) reset() {
	t := fz.t
	vs, err := fz.c.FindAllVideos(fz.ctx(), cove.VideoFilter{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if err := fz.c.DeleteVideo(fz.ctx(), v.ID, cove.VideoDeletion{Files: true}); err != nil && !errors.Is(err, cove.ErrNotFound) {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(fz.media)
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(fz.media, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"q", "lib/a", "lib/b"} {
		p := filepath.Join(fz.media, d)
		if err := os.MkdirAll(p, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, 0o777)
		_ = os.Chmod(filepath.Dir(p), 0o777)
	}
	fz.dir = t.TempDir()
	fz.ledger = filepath.Join(fz.dir, "ledger.sqlite")
	fz.cfg = filepath.Join(fz.dir, "config.yaml")
	cfg := "cove:\n  url: " + fz.url + "\n  api_token_env: CUSTODIAN_INT_COVE_FUZZ_TOKEN_VALUE\n" +
		"quarantine:\n  dir: /media/q\n  backup_dir: " + filepath.Join(fz.dir, "backups") + "\nsidecars:\n  enabled: false\n"
	if err := os.WriteFile(fz.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fz *fuzz) custodian(check bool, args ...string) string {
	fz.trail = append(fz.trail, args[0])
	var before map[string]int
	if check {
		before = fz.disk()
	}
	root := NewRootCmd("test", "", "")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(append([]string{"--config", fz.cfg}, append(args, "--ledger", fz.ledger)...))
	err := root.Execute()
	flagConfigPath = ""
	if os.Getenv("CUSTODIAN_INT_COVE_FUZZ_VERBOSE") == "2" {
		fz.t.Logf("seed %d custodian %s: %v\n%s", fz.seed, strings.Join(args, " "), err, out.String())
	}
	if err != nil {
		fz.errs[args[0]+": "+normalizeFuzz(err.Error())]++
		if os.Getenv("CUSTODIAN_INT_COVE_FUZZ_VERBOSE") != "" {
			fz.t.Logf("seed %d custodian %s: %v\n%s", fz.seed, strings.Join(args, " "), err, out.String())
		}
	}
	for _, line := range strings.Split(out.String(), "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "quarantined:") || strings.HasPrefix(l, "reclaimed:") || strings.HasPrefix(l, "undone:") {
			fz.notes[args[0]+": "+normalizeFuzz(l)]++
			continue
		}
		if strings.HasPrefix(l, "skipped:") {
			continue
		}
		if strings.Contains(l, "skipped") || strings.HasPrefix(l, "reason:") || strings.Contains(l, "stays") || strings.Contains(l, "waits") || strings.HasPrefix(l, "ERROR") {
			fz.notes[args[0]+": "+normalizeFuzz(l)]++
		}
	}
	if check {
		fz.checkDeletes(args[0], before, fz.settledDisk())
	}
	return out.String()
}

var fuzzNorm = regexp.MustCompile(`[0-9a-f]{16}|\d+`)

func normalizeFuzz(s string) string {
	if len(s) > 160 {
		s = s[:160]
	}
	return fuzzNorm.ReplaceAllString(s, "#")
}

// disk is every video file in the library, by path relative to media: its
// content.
func (fz *fuzz) disk() map[string]int {
	out := map[string]int{}
	_ = filepath.WalkDir(fz.media, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if m := fuzzName.FindStringSubmatch(d.Name()); m != nil {
			rel, _ := filepath.Rel(fz.media, p)
			out[filepath.ToSlash(rel)], _ = strconv.Atoi(m[1])
		}
		return nil
	})
	return out
}

// settledDisk waits, bounded, until every video file on disk is one Cove
// lists: Cove forgets a deleted file at once and removes its bytes seconds
// later.
func (fz *fuzz) settledDisk() map[string]int {
	var now map[string]int
	for range 30 {
		now = fz.disk()
		vs, err := fz.c.FindAllVideos(fz.ctx(), cove.VideoFilter{}, nil)
		if err != nil {
			fz.t.Fatal(err)
		}
		listed := map[string]bool{}
		for _, v := range vs {
			for _, f := range v.Files {
				listed[f.Path] = true
			}
		}
		extra := false
		for p := range now {
			if !listed["/media/"+p] {
				extra = true
			}
		}
		if !extra {
			return now
		}
		time.Sleep(time.Second)
	}
	fz.notes["disk still holds files Cove does not list after 30 s"]++
	return now
}

func inQ(rel string) bool { return strings.HasPrefix(rel, "q/") }

// checkDeletes: apply and undo delete nothing; prune deletes a copy only
// while its content has a copy outside quarantine.
func (fz *fuzz) checkDeletes(op string, before, after map[string]int) {
	live := map[int]bool{}
	for p, c := range after {
		if !inQ(p) {
			live[c] = true
		}
	}
	for p, c := range before {
		if _, ok := after[p]; ok {
			continue
		}
		if _, moved := findName(after, filepath.Base(p)); moved {
			continue
		}
		if op != "prune" {
			fz.violate("%s deleted %s", op, p)
			continue
		}
		fz.notes["prune deleted a copy"]++
		if !live[c] {
			fz.violate("prune deleted %s (content %d) and no copy of it is left outside quarantine: %v", p, c, after)
		}
	}
}

func findName(files map[string]int, name string) (string, bool) {
	for p := range files {
		if filepath.Base(p) == name {
			return p, true
		}
	}
	return "", false
}

// drop puts one or two copies into the library and has Cove scan them; each
// new video is linked to its content's remote id, so custodian's stash_id
// signal groups the copies.
func (fz *fuzz) drop() {
	folder := []string{"lib/a", "lib/b"}[fz.r.IntN(2)]
	k := 1 + fz.r.IntN(2)
	var names []string
	for range k {
		cl := fuzzClips[fz.r.IntN(len(fuzzClips))]
		src, err := os.ReadFile(filepath.Join(fz.clips, cl.file))
		if err != nil {
			fz.t.Fatal(err)
		}
		fz.n++
		exact := fz.r.IntN(3) == 0
		// The seed in the name: a late delete from an earlier session never
		// meets a file of this one.
		name := fmt.Sprintf("s%dc%dv%d-%d", fz.seed, cl.content, cl.variant, fz.n)
		if exact {
			name += "x"
		} else {
			// A trailing mp4 free atom: new file hashes, the same frames.
			atom := append([]byte{0, 0, 0, 16, 'f', 'r', 'e', 'e'}, make([]byte, 8)...)
			_, _ = rand.Read(atom[8:])
			src = append(src, atom...)
		}
		name += ".mp4"
		p := filepath.Join(fz.media, folder, name)
		if err := os.WriteFile(p, src, 0o666); err != nil {
			fz.t.Fatal(err)
		}
		_ = os.Chmod(p, 0o666)
		old := time.Now().Add(-2 * time.Minute)
		_ = os.Chtimes(p, old, old)
		fz.files[name] = cl.content
		names = append(names, name)
	}
	fz.trail = append(fz.trail, "drop("+strings.Join(names, ",")+")")
	fz.scanCove("/media/" + folder)
	fz.link()
}

func (fz *fuzz) scanCove(paths ...string) {
	job, err := fz.c.StartScan(fz.ctx(), cove.ScanOptions{Paths: paths, GeneratePhashes: true, GenerateMD5: true})
	if err != nil {
		fz.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(fz.ctx(), 3*time.Minute)
	defer cancel()
	if _, err := fz.c.WaitJob(ctx, job, 300*time.Millisecond); err != nil {
		fz.t.Fatal(err)
	}
}

func (fz *fuzz) link() {
	vs, err := fz.c.FindAllVideos(fz.ctx(), cove.VideoFilter{}, nil)
	if err != nil {
		fz.t.Fatal(err)
	}
	for _, v := range vs {
		if len(v.RemoteIDs) > 0 || len(v.Files) == 0 {
			continue
		}
		m := fuzzName.FindStringSubmatch(v.Files[0].Basename)
		if m == nil {
			continue
		}
		if _, err := fz.c.UpdateVideo(fz.ctx(), v.ID, cove.VideoUpdate{RemoteIDs: []cove.RemoteID{{Endpoint: fuzzEndpoint, RemoteID: "content-" + m[1]}}}); err != nil {
			fz.t.Fatal(err)
		}
	}
	time.Sleep(1100 * time.Millisecond) // Cove's read cache
}

func (fz *fuzz) cycle() {
	fz.custodian(false, "sync")
	fz.custodian(false, "scan", "--generators", "stash_id,phash,multifile")
	fz.custodian(false, "plan")
}

func (fz *fuzz) undo() {
	l, err := ledger.OpenForReading(fz.ledger)
	if err != nil {
		fz.trail = append(fz.trail, "undo(no ledger)")
		return
	}
	gs, err := l.Groups(fz.ctx(), ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	_ = l.Close()
	if err != nil || len(gs) == 0 {
		fz.trail = append(fz.trail, "undo(none)")
		return
	}
	fz.custodian(true, "undo", gs[fz.r.IntN(len(gs))].Signature, "--commit", "--yes")
}

func (fz *fuzz) handDelete() {
	var q []string
	for p := range fz.disk() {
		if inQ(p) {
			q = append(q, p)
		}
	}
	if len(q) == 0 {
		fz.trail = append(fz.trail, "handdel(none)")
		return
	}
	slices.Sort(q)
	p := q[fz.r.IntN(len(q))]
	fz.trail = append(fz.trail, "handdel("+p+")")
	if err := os.Remove(filepath.Join(fz.media, p)); err != nil {
		fz.t.Fatal(err)
	}
	fz.handDel[fz.files[filepath.Base(p)]]++
}

func (fz *fuzz) handMove() {
	var lib []string
	for p := range fz.disk() {
		if !inQ(p) {
			lib = append(lib, p)
		}
	}
	if len(lib) == 0 {
		fz.trail = append(fz.trail, "handmove(none)")
		return
	}
	slices.Sort(lib)
	p := lib[fz.r.IntN(len(lib))]
	to := "lib/a"
	if strings.HasPrefix(p, "lib/a/") {
		to = "lib/b"
	}
	dst := filepath.Join(fz.media, to, filepath.Base(p))
	if _, err := os.Stat(dst); err == nil {
		fz.trail = append(fz.trail, "handmove(taken)")
		return
	}
	fz.trail = append(fz.trail, "handmove("+p+"→"+to+")")
	if err := os.Rename(filepath.Join(fz.media, p), dst); err != nil {
		fz.t.Fatal(err)
	}
	fz.scanCove("/media/lib/a", "/media/lib/b")
	fz.link()
}

func (fz *fuzz) settle() {
	fz.trail = append(fz.trail, "|settle")
	for range 2 {
		fz.scanCove("/media/lib", "/media/q")
		fz.link()
		fz.cycle()
		fz.custodian(true, "apply", "--commit", "--yes")
		fz.custodian(true, "prune", "--age", "0s", "--commit", "--yes")
	}
}

// endChecks: every video file on disk is known to custodian after a scan and
// a sync, and no content dropped is gone unless every one of its files was
// deleted by hand.
func (fz *fuzz) endChecks() {
	fz.scanCove("/media/lib", "/media/q")
	fz.custodian(false, "sync")
	l, err := ledger.OpenForReading(fz.ledger)
	if err != nil {
		fz.violate("ledger: %v", err)
		return
	}
	defer func() { _ = l.Close() }()
	known, err := l.LiveFilePaths(fz.ctx())
	if err != nil {
		fz.violate("ledger: %v", err)
		return
	}
	gap, err := l.QuarantineGap(fz.ctx(), "/media/q")
	if err != nil {
		fz.violate("quarantine gap: %v", err)
		return
	}
	reported := map[string]bool{}
	for _, p := range gap.Paths {
		reported[p] = true
	}
	disk := fz.disk()
	for p := range disk {
		if inQ(p) && reported["/media/"+p] {
			fz.notes["left in quarantine, reported by doctor as held by no group"]++
		}
		if _, ok := known["/media/"+p]; !ok {
			fz.violate("%s is on disk but not in custodian's ledger (%d live files there)", p, len(known))
		}
		if inQ(p) {
			fz.notes["left in quarantine after settling"]++
		}
	}
	have := map[int]int{}
	for _, c := range disk {
		have[c]++
	}
	dropped := map[int]int{}
	for _, c := range fz.files {
		dropped[c]++
	}
	for c, n := range dropped {
		if have[c] == 0 && fz.handDel[c] < n {
			fz.violate("content %d is gone: %d dropped, %d deleted by hand", c, n, fz.handDel[c])
		}
	}
}
