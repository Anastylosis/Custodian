package reclaim

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/canonical"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/planning"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// r19 extends the random-session generator: two contents (one under 1800 s so
// the percentage arms bind), copies found by stash_id, phash, filename,
// title_date and multifile, scans restricted to some generators, canon through
// canonical.Fetch with runtimes arriving, changing and withdrawn, rejudge,
// confirm/dismiss/restore, complete/--undo, failed deleteFiles, interrupted
// apply and prune. Every op is recorded with its arguments so a hit replays
// and shrinks.

type r19Op struct {
	Op string
	A  string
	B  string
	N  int
}

func (o r19Op) String() string {
	s := o.Op
	if o.A != "" {
		s += ":" + o.A
	}
	if o.B != "" {
		s += ":" + o.B
	}
	if o.N != 0 {
		s += ":" + strconv.Itoa(o.N)
	}
	return s
}

type r19Copy struct {
	content int
	scene   string
	file    string
	dur     float64 // as Stash measures it now (0 = never probed)
	trueDur float64
	twin    string // same bytes as this file (dupfile)
}

type r19World struct {
	t       *testing.T
	f       *fakeStash
	c       server.Server
	pc      *stash.Client
	l       *ledger.Ledger
	r       *rand.Rand
	copies  map[string]*r19Copy // by file id, every copy ever
	content map[string]int      // scene id -> content
	sid     map[string]bool     // scene carries the stash id
	rtSB    [2]float64          // stash-box answer: -1 no match, 0 entry with no runtime
	rtFSS   [2]float64          // fss answer, same coding
	rtEver  [2][]float64        // every usable runtime ever put on file
	compl   map[string]bool     // file ids the operator marked complete
	handDel map[string]bool
	judged  map[string]bool
	trail   []r19Op
	viol    []string
	counts  map[string]int
	notes   map[string]int
	strict  bool
	everSig map[string]bool
	qdir    string // quarantine dir in config now ("" = default)
	r21     *r21State
	// On Cove: subtitles move through Cove's texts; subs is each text's
	// content, by file id.
	mover *sidecar.Mover
	subs  map[int]int
}

var r19Base = [2]float64{6000, 1500}
var r19Off = []float64{0, -10, -40, -70, -85, -95, -120, 10, 50, 80, -200, 150}

func (w *r19World) ctx() context.Context { return w.t.Context() }

func newR19World(t *testing.T, seed uint64) *r19World {
	f, c := newFakeStash(t)
	w := &r19World{t: t, f: f, c: sessionServer(t, f, c, seed), l: newLedger(t), r: rand.New(rand.NewPCG(seed, 19)),
		copies: map[string]*r19Copy{}, content: map[string]int{}, sid: map[string]bool{},
		compl: map[string]bool{}, handDel: map[string]bool{}, judged: map[string]bool{},
		counts: map[string]int{}, notes: map[string]int{}}
	w.rtSB = [2]float64{-1, -1}
	w.rtFSS = [2]float64{-1, -1}
	if ca, ok := w.c.(*coveAdapter); ok {
		mp, _ := pathmap.New(nil)
		mv, err := sidecar.NewMover(ca.s.SidecarFS(), mp, nil)
		if err != nil {
			t.Fatal(err)
		}
		w.mover, w.subs = mv, map[int]int{}
	}
	srv := httptest.NewServer(http.HandlerFunc(w.servePhash))
	t.Cleanup(srv.Close)
	w.pc = stash.NewClient(srv.URL)
	return w
}

// servePhash answers findDuplicateScenes from the fake's scenes, one cluster
// per content: what Stash's phash would find for copies of one video.
func (w *r19World) servePhash(rw http.ResponseWriter, r *http.Request) {
	var req struct {
		Query string `json:"query"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	rw.Header().Set("Content-Type", "application/json")
	if !strings.Contains(req.Query, "findDuplicateScenes") {
		_, _ = rw.Write([]byte(`{"data":{}}`))
		return
	}
	w.f.mu.Lock()
	clusters := map[int][]stash.Scene{}
	for id, sc := range w.f.scenes {
		if len(sc.Files) == 0 {
			continue
		}
		clusters[w.content[id]] = append(clusters[w.content[id]], sc)
	}
	w.f.mu.Unlock()
	var out [][]stash.Scene
	for c := 0; c < 2; c++ {
		cl := clusters[c]
		sort.Slice(cl, func(i, j int) bool { return cl[i].ID < cl[j].ID })
		if len(cl) >= 2 {
			out = append(out, cl)
		}
	}
	b, _ := json.Marshal(map[string]any{"data": map[string]any{"findDuplicateScenes": out}})
	_, _ = rw.Write(b)
}

type r19Source struct {
	w   *r19World
	fss bool
}

func (s r19Source) Name() string {
	if s.fss {
		return "fss"
	}
	return "stash-box"
}

func (s r19Source) Identity() (string, string) {
	if s.fss {
		return "fss", "cat"
	}
	return "stash-box", "https://sb"
}

func (s r19Source) Lookup(_ context.Context, refs []ledger.SceneRef) ([]ledger.Canonical, error) {
	var out []ledger.Canonical
	for _, ref := range refs {
		c, ok := s.w.content[ref.ID]
		if !ok {
			continue
		}
		if s.fss {
			if s.w.rtFSS[c] < 0 || ref.Title == "" {
				continue
			}
			out = append(out, ledger.Canonical{SceneID: ref.ID, Source: "fss", Origin: "cat", Duration: s.w.rtFSS[c],
				Title: ref.Title, LookupKey: ledger.TitleDateKey(ref.Title, ref.Date)})
			if s.w.rtFSS[c] > 0 {
				s.w.rtEver[c] = append(s.w.rtEver[c], s.w.rtFSS[c])
			}
			continue
		}
		if s.w.rtSB[c] < 0 {
			continue
		}
		for _, x := range ref.StashIDs {
			if x.Endpoint == "https://sb" && x.StashID == fmt.Sprintf("uuid-%d", c) {
				out = append(out, ledger.Canonical{SceneID: ref.ID, Source: "stash-box", Origin: "https://sb", Duration: s.w.rtSB[c],
					Title: fmt.Sprintf("Scene %d", c), LookupKey: x.StashID})
				if s.w.rtSB[c] > 0 {
					s.w.rtEver[c] = append(s.w.rtEver[c], s.w.rtSB[c])
				}
			}
		}
	}
	return out, nil
}

// ---- operations ----

func (w *r19World) genNew() r19Op {
	id := strconv.Itoa(len(w.content) + 1)
	for w.content[id] != 0 || w.hasScene(id) {
		id += "x"
	}
	c := w.r.IntN(2)
	d := r19Base[c] + r19Off[w.r.IntN(len(r19Off))]
	if c == 1 {
		d = r19Base[1] + r19Off[w.r.IntN(len(r19Off))]/2
	}
	flags := w.r.IntN(128)
	return r19Op{Op: "new", A: id, N: c*1_000_000 + int(d)*10 + 0, B: strconv.Itoa(flags)}
}

func (w *r19World) hasScene(id string) bool {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	_, ok := w.f.scenes[id]
	return ok
}

func (w *r19World) doNew(o r19Op) {
	id := o.A
	c := o.N / 1_000_000
	d := float64((o.N % 1_000_000) / 10)
	flags, _ := strconv.Atoi(o.B)
	n := len(w.copies) + 1
	base := fmt.Sprintf("2024-01-0%d_Some.Performer-Scene.%d_1080p.mp4", c+1, c)
	if flags&1 != 0 {
		base = fmt.Sprintf("copy%s.mp4", id)
	}
	sc := scene(id, "/data/keep/"+id+"/"+base, int64(1+flags%8)<<30, withOshash(fmt.Sprintf("%016x", 0xa000+n*7+len(id))), withDur(d))
	sc.Files[0].ID = "f" + id
	if flags&2 != 0 {
		withRes(&sc, 3840, 2160)
	}
	sc.Files[0].BitRate = int64(5+(flags*7)%30) * 1_000_000
	if flags&4 == 0 { // most copies carry the stash id
		sc.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: fmt.Sprintf("uuid-%d", c)}}
		w.sid[id] = true
	}
	if flags&8 == 0 {
		sc.Title = fmt.Sprintf("Scene %d", c)
		sc.Date = fmt.Sprintf("2024-01-0%d", c+1)
	}
	probed := d
	if flags&112 == 112 { // rarely never probed
		sc.Files[0].Duration = 0
		probed = 0
	}
	w.f.mu.Lock()
	w.f.scenes[id] = sc
	if ca, ok := w.c.(*coveAdapter); ok && flags&16 != 0 {
		// A subtitle beside the copy, as a Cove library scan finds it.
		fc := ca.fc
		p := sc.Files[0].Path
		fc.texts = append(fc.texts, strings.TrimSuffix(p, path.Ext(p))+".en.srt")
		fc.syncTexts()
		w.subs[fc.textIDs[len(fc.textIDs)-1]] = c
	}
	w.f.mu.Unlock()
	w.content[id] = c
	w.copies[sc.Files[0].ID] = &r19Copy{content: c, scene: id, file: sc.Files[0].ID, dur: probed, trueDur: d}
	w.sync()
}

// dupfile: Stash attaches a second file with the same bytes to a scene.
func (w *r19World) doDupFile(o r19Op) {
	w.f.mu.Lock()
	sc, ok := w.f.scenes[o.A]
	if !ok || len(sc.Files) == 0 || inAnyQ(sc.Files[0].Path) {
		w.f.mu.Unlock()
		return
	}
	nf := sc.Files[0]
	nf.ID = o.B
	nf.Path = "/data/other/" + o.B + "/" + nf.Basename
	nf.Fingerprints = slices.Clone(nf.Fingerprints)
	sc.Files = append(slices.Clone(sc.Files), nf)
	w.f.scenes[o.A] = sc
	w.f.mu.Unlock()
	w.copies[nf.ID] = &r19Copy{content: w.content[o.A], scene: o.A, file: nf.ID, dur: nf.Duration, trueDur: w.copies[sc.Files[0].ID].trueDur, twin: sc.Files[0].ID}
	w.counts["dupfile"]++
}

func (w *r19World) doProbe(o r19Op) {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	for id, sc := range w.f.scenes {
		for i := range sc.Files {
			if sc.Files[i].ID == o.A && sc.Files[i].Duration == 0 {
				cp := w.copies[o.A]
				sc.Files[i].Duration = cp.trueDur
				cp.dur = cp.trueDur
				w.f.scenes[id] = sc
				w.counts["probe"]++
			}
		}
	}
}

func (w *r19World) sync() {
	ctx := w.ctx()
	run, _ := w.l.BeginRun(ctx, "full", "")
	w.f.mu.Lock()
	var all []stash.Scene
	for _, sc := range w.f.scenes {
		all = append(all, sc)
	}
	w.f.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if err := w.l.UpsertScenes(ctx, run, all); err != nil {
		w.fail("sync: " + err.Error())
	}
	_, _, _ = w.l.TombstoneUnseen(ctx, run)
	_ = w.l.FinishRun(ctx, run, ledger.RunSummary{})
}

func (w *r19World) gens(mask int) []evidence.Generator {
	var g []evidence.Generator
	if mask&1 != 0 {
		g = append(g, evidence.StashIDGenerator{})
	}
	if mask&2 != 0 {
		g = append(g, evidence.PhashGenerator{Client: w.pc, Distance: 0, DurationDiff: 1})
	}
	if mask&4 != 0 {
		r := keeper.DefaultRules()
		r.QuarantineDir = w.qd()
		g = append(g, evidence.MultifileGenerator{Rules: r})
	}
	if mask&8 != 0 {
		g = append(g, evidence.FilenameGenerator{})
	}
	if mask&16 != 0 {
		g = append(g, evidence.TitleDateGenerator{})
	}
	return g
}

func (w *r19World) scan(mask int) {
	before := w.liveSigs()
	if _, err := evidence.Run(w.ctx(), w.l, w.gens(mask), evidence.Policy{Tolerance: evidence.DefaultTolerance, Trimmed: evidence.DefaultTrimmed}); err != nil {
		w.fail("scan: " + err.Error())
	}
	after := w.liveSigs()
	for s := range before {
		if !after[s] {
			w.counts["tombstoned"]++
		}
	}
	for s := range after {
		if !before[s] && w.everSig[s] {
			w.counts["revived"]++
		}
		w.everSig[s] = true
	}
}

func (w *r19World) liveSigs() map[string]bool {
	gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{})
	out := map[string]bool{}
	for _, g := range gs {
		out[g.Signature] = true
	}
	return out
}

// plan is `custodian plan --verdict v`.
func (w *r19World) plan(v string) map[string]string {
	ctx := w.ctx()
	if err := evidence.MarkScenes(ctx, w.l, 0); err != nil {
		w.fail("plan mark: " + err.Error())
	}
	groups, _ := w.l.Groups(ctx, ledger.GroupFilter{Verdict: v})
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.SceneIDs...)
	}
	files, _ := w.l.PrimaryFiles(ctx, ids)
	r := keeper.DefaultRules()
	r.QuarantineDir = w.qd()
	if _, _, err := planning.Choose(ctx, w.l, groups, files, r); err != nil {
		w.fail("plan: " + err.Error())
	}
	noKeeper := map[string]string{}
	for _, g := range groups {
		g2, _, _ := w.l.GroupBySignature(ctx, g.Signature)
		if g2.Keeper == "" && len(g2.SceneIDs) >= 2 {
			for _, s := range g2.Steps {
				if s.Outcome == "no keeper" {
					noKeeper[g.Signature] = s.Detail
					w.note("plan: " + s.Detail)
				}
			}
		}
	}
	return noKeeper
}

var r19Norm = regexp.MustCompile(`[0-9a-f]{16}(\+[0-9a-f]{16})*|scene:\S+|\b\d+(\.\d+)?s?\b|/data/\S+|f\d+x*`)

func (w *r19World) note(s string) { w.notes[r19Norm.ReplaceAllString(s, "#")]++ }

func (w *r19World) fail(s string) { w.viol = append(w.viol, "ERROR "+s) }

// cancelAt cancels the run's context just before the nth write is answered.
func (w *r19World) cancelling(n int) (context.Context, func()) {
	ctx, cancel := context.WithCancel(w.ctx())
	if n <= 0 {
		return ctx, func() { cancel() }
	}
	k := 0
	w.f.onCall = func(op string, _ int) {
		if writeOps[op] && op != "backupDatabase" {
			k++
			if k == n {
				cancel()
				w.counts["cancel-landed"]++
			}
		}
	}
	return ctx, func() { w.f.onCall = nil; cancel() }
}

func (w *r19World) apply(failMove, cancelAt int) {
	if failMove > 0 {
		w.f.failNth = map[string]int{"moveFiles": failMove}
		w.f.seen = map[string]int{}
	}
	ctx, done := w.cancelling(cancelAt)
	rep, err := Apply(ctx, w.c, w.l, Options{Commit: true, BackupDir: w.t.TempDir(), QuarantineDir: w.qd(), Sidecars: w.mover})
	done()
	w.f.failNth = map[string]int{}
	if err != nil && cancelAt == 0 && failMove == 0 {
		w.note("apply err: " + err.Error())
	}
	for _, g := range rep.Groups {
		if g.Skipped {
			w.note("apply: " + g.Reason)
		}
		if g.Done {
			w.counts["applied"]++
		}
	}
	for _, m := range rep.Multifiles {
		if m.Done {
			w.counts["applied-multifile"]++
		} else if m.Skipped {
			w.note("apply multifile: " + m.Reason)
		}
	}
}

func (w *r19World) prune(failDelete bool, cancelAt int) []PruneGroup {
	ageApplied(w.t, w.l)
	if failDelete {
		w.f.failNth = map[string]int{"deleteFiles": 1}
		w.f.seen = map[string]int{}
	}
	ctx, done := w.cancelling(cancelAt)
	rep, err := Prune(ctx, w.c, w.l, PruneOptions{Commit: true, BackupDir: w.t.TempDir(), QuarantineDir: w.qd(), Sidecars: w.mover})
	done()
	w.f.failNth = map[string]int{}
	if err != nil && cancelAt == 0 && !failDelete {
		w.note("prune err: " + err.Error())
	}
	for _, g := range rep.Groups {
		if g.Skipped {
			w.note("prune: " + g.Reason)
		}
		if g.Done {
			w.counts["pruned"]++
		}
		if len(g.Leftovers) > 0 {
			w.counts["leftover-deleted"]++
		}
		for _, e := range g.Errs {
			if strings.Contains(e, "NOT deleted") {
				w.counts["leftover-made"]++
			}
		}
	}
	return rep.Groups
}

func (w *r19World) undo(sig string) (bool, string) {
	rep, err := Undo(w.ctx(), w.c, w.l, UndoOptions{Signature: sig, Commit: true, QuarantineDir: w.qd(), Sidecars: w.mover})
	if err != nil {
		return false, err.Error()
	}
	if len(rep.Multifiles) > 0 {
		m := rep.Multifiles[0]
		why := fmt.Sprintf("multifile %s %v", m.Reason, m.Errs)
		if !m.Done {
			w.note("undo: " + why)
		} else {
			w.counts["undone-multifile"]++
		}
		return m.Done, why
	}
	if len(rep.Groups) == 0 {
		return false, "no group"
	}
	g := rep.Groups[0]
	if os.Getenv("CUSTODIAN_SESSIONS_DEBUG") != "" {
		for _, lo := range g.Losers {
			w.t.Logf("  undo loser %s notes=%v errs=%v", lo.SceneID, lo.Notes, lo.Errs)
		}
	}
	why := fmt.Sprintf("%s %v", g.Reason, g.Errs)
	if !g.Done {
		w.note("undo: " + why)
	} else {
		w.counts["undone"]++
	}
	return g.Done, why
}

// confirm, dismiss and restore are cli.confirmGroup/dismissGroup/restoreGroup's
// ledger writes, with their guards.
func (w *r19World) confirm(sig string) {
	ctx := w.ctx()
	g, ok, _ := w.l.GroupBySignature(ctx, sig)
	if !ok || g.Verdict == ledger.VerdictQuarantined || g.Verdict == ledger.VerdictReclaimed || len(g.SceneIDs) < 2 {
		return
	}
	if _, vetoed, _ := w.l.VetoedPair(ctx, sig); vetoed {
		return
	}
	_ = w.l.PutDecision(ctx, ledger.Decision{Key: sig, Kind: "duplicate", DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "r19"})
	_ = w.l.UpdateVerdict(ctx, sig, ledger.VerdictCertain, "confirmed", nil)
	w.counts["confirm-"+g.Verdict]++
}

func (w *r19World) dismiss(sig string) {
	ctx := w.ctx()
	g, ok, _ := w.l.GroupBySignature(ctx, sig)
	if !ok || g.Verdict == ledger.VerdictQuarantined || g.Verdict == ledger.VerdictReclaimed {
		return
	}
	_ = w.l.PutDecision(ctx, ledger.Decision{Key: sig, Kind: "not_duplicate", DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "r19"})
	_ = w.l.UpdateVerdict(ctx, sig, ledger.VerdictDismissed, "dismissed", nil)
	_, _ = w.l.DismissVetoedGroups(ctx)
	w.counts["dismiss"]++
}

func (w *r19World) restore(sig string) {
	ctx := w.ctx()
	if _, ok, _ := w.l.GetDecision(ctx, sig); ok {
		_ = w.l.DeleteDecision(ctx, sig)
		w.counts["restore"]++
	}
}

func (w *r19World) complete(sceneID string, undo bool) {
	ctx := w.ctx()
	fid := w.primaryOf(sceneID)
	if fid == "" {
		return
	}
	if undo {
		if err := w.l.UnmarkComplete(ctx, sceneID); err == nil {
			delete(w.compl, fid)
			w.counts["uncomplete"]++
		}
		return
	}
	if err := w.l.MarkComplete(ctx, sceneID, "r19", time.Now().UTC().Format(time.RFC3339)); err == nil {
		w.compl[fid] = true
		w.counts["complete"]++
	}
}

func (w *r19World) primaryOf(sceneID string) string {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	if sc, ok := w.f.scenes[sceneID]; ok && len(sc.Files) > 0 {
		return sc.Files[0].ID
	}
	return ""
}

var r19CanonVerdicts = [][]string{
	{ledger.VerdictConflicted, ledger.VerdictRejected, ledger.VerdictQuarantined},
	{ledger.VerdictCertain},
	{ledger.VerdictCertain, ledger.VerdictPartial, ledger.VerdictConflicted, ledger.VerdictProbable, ledger.VerdictQuarantined},
}

func (w *r19World) canon(vi int, refresh bool) {
	srcs := []canonical.Source{r19Source{w: w}, r19Source{w: w, fss: true}}
	if _, err := canonical.Fetch(w.ctx(), w.l, srcs, canonical.Options{Verdicts: r19CanonVerdicts[vi%len(r19CanonVerdicts)], Refresh: refresh, Complete: true}); err != nil {
		w.fail("canon: " + err.Error())
	}
	w.counts["canon"]++
}

func (w *r19World) rejudge() {
	if _, err := evidence.Rejudge(w.ctx(), w.l, evidence.DefaultTrimmed); err != nil {
		w.fail("rejudge: " + err.Error())
	}
}

func (w *r19World) quarantined() []ledger.Group {
	gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	return gs
}

func (w *r19World) scenesWhere(pred func(stash.Scene) bool) []string {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	var out []string
	for id, sc := range w.f.scenes {
		if pred(sc) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func inQuar(sc stash.Scene) bool {
	pf := sc.PrimaryFile()
	return pf != nil && inAnyQ(pf.Path)
}

// gen picks one op and resolves its arguments against the current state.
//
//nolint:gocyclo // one case per operation
func (w *r19World) gen(kinds []string) r19Op {
	k := kinds[w.r.IntN(len(kinds))]
	pickSig := func(verdicts ...string) string {
		var sigs []string
		for _, v := range verdicts {
			gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{Verdict: v})
			for _, g := range gs {
				sigs = append(sigs, g.Signature)
			}
		}
		if len(sigs) == 0 {
			return ""
		}
		return sigs[w.r.IntN(len(sigs))]
	}
	pickScene := func(pred func(stash.Scene) bool) string {
		ids := w.scenesWhere(pred)
		if len(ids) == 0 {
			return ""
		}
		return ids[w.r.IntN(len(ids))]
	}
	switch k {
	case "new":
		return w.genNew()
	case "dupfile":
		return r19Op{Op: k, A: pickScene(func(sc stash.Scene) bool { return len(sc.Files) == 1 && !inQuar(sc) }), B: fmt.Sprintf("g%d", len(w.trail))}
	case "probe":
		var ids []string
		for id, cp := range w.copies {
			if cp.dur == 0 {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		if len(ids) == 0 {
			return r19Op{Op: "sync"}
		}
		return r19Op{Op: k, A: ids[w.r.IntN(len(ids))]}
	case "scan":
		return r19Op{Op: k, N: 1 + w.r.IntN(31)}
	case "scanall":
		return r19Op{Op: "scan", N: 31}
	case "plan":
		v := ledger.VerdictCertain
		if w.r.IntN(3) == 0 {
			v = ledger.VerdictPartial
		}
		return r19Op{Op: k, A: v}
	case "apply":
		return r19Op{Op: k}
	case "applyfail":
		return r19Op{Op: "apply", N: 1 + w.r.IntN(3)}
	case "applycancel":
		return r19Op{Op: "apply", B: strconv.Itoa(2 + w.r.IntN(6))}
	case "prune":
		return r19Op{Op: k}
	case "prunefail":
		return r19Op{Op: "prune", N: 1}
	case "prunecancel":
		return r19Op{Op: "prune", B: strconv.Itoa(1 + w.r.IntN(4))}
	case "undo":
		return r19Op{Op: k, A: pickSig(ledger.VerdictQuarantined)}
	case "handdel":
		return r19Op{Op: k, A: pickScene(inQuar)}
	case "rescue":
		return r19Op{Op: k, A: pickScene(inQuar)}
	case "cleanq": // operator deletes one file inside quarantine in Stash
		var ids []string
		w.f.mu.Lock()
		for _, sc := range w.f.scenes {
			for _, fl := range sc.Files {
				if inAnyQ(fl.Path) {
					ids = append(ids, fl.ID)
				}
			}
		}
		w.f.mu.Unlock()
		sort.Strings(ids)
		if len(ids) == 0 {
			return r19Op{Op: "sync"}
		}
		return r19Op{Op: k, A: ids[w.r.IntN(len(ids))]}
	case "untag":
		return r19Op{Op: k, A: pickScene(inQuar)}
	case "confirm":
		return r19Op{Op: k, A: pickSig(ledger.VerdictProbable, ledger.VerdictConflicted, ledger.VerdictPartial, ledger.VerdictDismissed)}
	case "dismiss":
		return r19Op{Op: k, A: pickSig(ledger.VerdictCertain, ledger.VerdictProbable, ledger.VerdictConflicted, ledger.VerdictPartial)}
	case "restore":
		return r19Op{Op: k, A: pickSig(ledger.VerdictDismissed, ledger.VerdictCertain)}
	case "complete":
		// The operator checks the file: only one not short of any copy known.
		var ids []string
		for _, id := range w.scenesWhere(func(sc stash.Scene) bool { pf := sc.PrimaryFile(); return pf != nil && !inQuar(sc) }) {
			if cp := w.copies[w.primaryOf(id)]; cp != nil && w.r21VsCopies(cp) {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return r19Op{Op: k}
		}
		return r19Op{Op: k, A: ids[w.r.IntN(len(ids))]}
	case "uncomplete":
		return r19Op{Op: k, A: pickScene(func(sc stash.Scene) bool { pf := sc.PrimaryFile(); return pf != nil && w.compl[pf.ID] })}
	case "canon":
		return r19Op{Op: k, N: w.r.IntN(3), B: strconv.FormatBool(w.r.IntN(3) == 0)}
	case "rt":
		c := w.r.IntN(2)
		vals := []float64{-1, 0, r19Base[c], r19Base[c] - 10, r19Base[c] + 100, r19Base[c] - 150, r19Base[c] + 40}
		if c == 1 {
			vals = []float64{-1, 0, 1500, 1490, 1525, 1460, 1510}
		}
		fss := w.r.IntN(3) == 0
		b := ""
		if fss {
			b = "fss"
		}
		return r19Op{Op: k, A: strconv.Itoa(c), B: b, N: int(vals[w.r.IntN(len(vals))])}
	case "rejudge":
		return r19Op{Op: k}
	case "sync":
		return r19Op{Op: k}
	case "cycle":
		return r19Op{Op: k, N: 1 + w.r.IntN(31)}
	}
	return r19Op{Op: "sync"}
}

//nolint:gocyclo // one case per operation
func (w *r19World) exec(o r19Op) {
	w.trail = append(w.trail, o)
	switch o.Op {
	case "new":
		w.doNew(o)
	case "dupfile":
		if o.A != "" {
			w.doDupFile(o)
		}
	case "probe":
		w.doProbe(o)
	case "sync":
		w.sync()
	case "scan":
		w.sync()
		w.scan(o.N)
	case "plan":
		w.plan(o.A)
	case "apply":
		n, _ := strconv.Atoi(o.B)
		w.apply(o.N, n)
	case "prune":
		n, _ := strconv.Atoi(o.B)
		w.prune(o.N == 1, n)
	case "undo":
		if o.A != "" {
			w.undo(o.A)
		}
	case "handdel":
		if o.A == "" {
			return
		}
		w.f.mu.Lock()
		if sc, ok := w.f.scenes[o.A]; ok && inQuar(sc) {
			for _, fl := range sc.Files {
				w.handDel[fl.ID] = true
			}
			delete(w.f.scenes, o.A)
		}
		w.f.mu.Unlock()
	case "cleanq":
		w.f.mu.Lock()
		for id, sc := range w.f.scenes {
			for i, fl := range sc.Files {
				if fl.ID != o.A || !inAnyQ(fl.Path) {
					continue
				}
				w.handDel[fl.ID] = true
				if len(sc.Files) == 1 {
					delete(w.f.scenes, id)
				} else {
					sc.Files = slices.Delete(slices.Clone(sc.Files), i, i+1)
					w.f.scenes[id] = sc
				}
				w.counts["cleanq"]++
				break
			}
		}
		w.f.mu.Unlock()
	case "rescue", "untag":
		if o.A == "" {
			return
		}
		w.f.mu.Lock()
		if sc, ok := w.f.scenes[o.A]; ok && inQuar(sc) {
			sc.Tags = nil
			if o.Op == "rescue" {
				sc.Files = slices.Clone(sc.Files)
				sc.Files[0].Path = "/data/keep/" + o.A + "/back-" + sc.Files[0].Basename
			}
			w.f.scenes[o.A] = sc
		}
		w.f.mu.Unlock()
	case "confirm":
		if o.A != "" {
			w.confirm(o.A)
		}
	case "dismiss":
		if o.A != "" {
			w.dismiss(o.A)
		}
	case "restore":
		if o.A != "" {
			w.restore(o.A)
		}
	case "complete":
		if o.A != "" {
			w.complete(o.A, false)
		}
	case "uncomplete":
		if o.A != "" {
			w.complete(o.A, true)
		}
	case "canon":
		w.canon(o.N, o.B == "true")
	case "rt":
		c, _ := strconv.Atoi(o.A)
		if o.B == "fss" {
			w.rtFSS[c] = float64(o.N)
		} else {
			w.rtSB[c] = float64(o.N)
		}
	case "rejudge":
		w.rejudge()
	case "cycle":
		w.sync()
		w.scan(o.N)
		w.plan(ledger.VerdictCertain)
		w.apply(0, 0)
	}
	w.oracle(o)
	if os.Getenv("CUSTODIAN_SESSIONS_DEBUG") != "" {
		w.dump(o.String())
	}
}

func (w *r19World) dump(what string) {
	w.f.mu.Lock()
	var st []string
	for id, sc := range w.f.scenes {
		for _, fl := range sc.Files {
			st = append(st, fmt.Sprintf("%s:%s:%.0f:%s:t%d", id, fl.ID, fl.Duration, fl.Path, len(sc.Tags)))
		}
	}
	w.f.mu.Unlock()
	sort.Strings(st)
	gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{})
	var gl []string
	for _, g := range gs {
		gl = append(gl, fmt.Sprintf("%s%v/%s/k%s", g.Signature[len(g.Signature)-3:], g.SceneIDs, g.Verdict, g.Keeper))
	}
	w.t.Logf("%s -> %v | groups %v", what, st, gl)
}

// ---- oracle ----

func (w *r19World) durs(c int) []float64 {
	var ds []float64
	for _, cp := range w.copies {
		if cp.content == c {
			ds = append(ds, w.eff(cp))
		}
	}
	return ds
}

// eff is a copy's measured length, or its same-bytes twin's.
func (w *r19World) eff(cp *r19Copy) float64 {
	d := cp.dur
	for _, o := range w.copies {
		if o.twin == cp.file || cp.twin == o.file || (cp.twin != "" && o.twin == cp.twin) {
			d = max(d, o.dur)
		}
	}
	return d
}

// onFile is every usable runtime the ledger holds for scenes of content c now.
func (w *r19World) onFile(c int) []float64 {
	rows, err := w.l.DB().Query(`SELECT scene_id, duration FROM canonical WHERE duration > 0`)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []float64
	for rows.Next() {
		var id string
		var d float64
		_ = rows.Scan(&id, &d)
		if cc, ok := w.content[id]; ok && cc == c {
			out = append(out, d)
		}
	}
	return out
}

func (w *r19World) wholeVsCopies(cp *r19Copy) bool {
	return w.eff(cp) > 0 && keeper.Whole(w.eff(cp), nil, false, w.durs(cp.content))
}

// whole is keeper.Whole over everything ever known for the content: every
// runtime ever put on file (strict) or on file now, and every copy ever seen.
func (w *r19World) whole(cp *r19Copy, strict bool) bool {
	d := w.eff(cp)
	if d <= 0 {
		return false
	}
	rts := w.onFile(cp.content)
	if strict {
		rts = append(rts, w.rtEver[cp.content]...)
	}
	return keeper.Whole(d, rts, w.compl[cp.file], w.durs(cp.content))
}

func (w *r19World) where() (live, quar map[string]bool) {
	live, quar = map[string]bool{}, map[string]bool{}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	for _, sc := range w.f.scenes {
		for _, fl := range sc.Files {
			if inAnyQ(fl.Path) {
				quar[fl.ID] = true
			} else {
				live[fl.ID] = true
			}
		}
	}
	return live, quar
}

func (w *r19World) liveWhole(c int, live map[string]bool, strict bool) bool {
	for id := range live {
		if cp := w.copies[id]; cp != nil && cp.content == c && w.whole(cp, strict) {
			return true
		}
	}
	return false
}

func (w *r19World) desc(c int, live map[string]bool) string {
	var s []string
	for id, cp := range w.copies {
		if cp.content != c {
			continue
		}
		st := "gone"
		if live[id] {
			st = "live"
		} else if w.handDel[id] {
			st = "hand"
		}
		s = append(s, fmt.Sprintf("%s/%s=%.0f:%s", cp.scene, id, cp.dur, st))
	}
	sort.Strings(s)
	return fmt.Sprintf("copies %v runtimes now %v ever %v complete %v", s, w.onFile(c), w.rtEver[c], w.compl)
}

// checkGone judges every file custodian deleted, at the moment it went.
func (w *r19World) checkGone(o r19Op) {
	live, quar := w.where()
	ids := make([]string, 0, len(w.copies))
	for id := range w.copies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		cp := w.copies[id]
		if live[id] || quar[id] || w.handDel[id] || w.judged[id] {
			continue
		}
		w.judged[id] = true
		for _, strict := range []bool{false, true} {
			if strict && !w.strict {
				continue
			}
			if w.whole(cp, strict) && !w.liveWhole(cp.content, live, strict) {
				kind := "DELETED"
				if strict {
					kind = "DELETED-STRICT"
				} else if w.outsideOnly(cp, live) {
					kind = "DELETED-OUTSIDE"
				}
				w.viol = append(w.viol, fmt.Sprintf("%s whole copy %s (%.0f) deleted by %s; no live whole copy left: %s", kind, id, cp.dur, o, w.desc(cp.content, live)))
				break
			}
		}
	}
}

// outsideOnly: with only the runtimes of the scenes that shared a reclaimed
// group with the deleted copy, the deletion would be no violation.
func (w *r19World) outsideOnly(cp *r19Copy, live map[string]bool) bool {
	gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{Verdict: ledger.VerdictReclaimed, IncludeGone: true})
	members := map[string]bool{}
	for _, g := range gs {
		if slices.Contains(g.SceneIDs, cp.scene) {
			for _, id := range g.SceneIDs {
				members[id] = true
			}
		}
	}
	rows, err := w.l.DB().Query(`SELECT scene_id, duration FROM canonical WHERE duration > 0`)
	if err != nil {
		return false
	}
	var rts []float64
	for rows.Next() {
		var id string
		var d float64
		_ = rows.Scan(&id, &d)
		if members[id] {
			rts = append(rts, d)
		}
	}
	_ = rows.Close()
	whole := func(c *r19Copy) bool {
		d := w.eff(c)
		return d > 0 && keeper.Whole(d, rts, w.compl[c.file], w.durs(c.content))
	}
	if !whole(cp) {
		return true
	}
	for id := range live {
		if c := w.copies[id]; c != nil && c.content == cp.content && whole(c) {
			return true
		}
	}
	return false
}

func (w *r19World) checkQuarantined() {
	live, quar := w.where()
	for c := 0; c < 2; c++ {
		if w.liveWhole(c, live, false) {
			continue
		}
		for id := range quar {
			if cp := w.copies[id]; cp != nil && cp.content == c && w.whole(cp, false) {
				kind := "QUARANTINED"
				if cp.twin != "" {
					kind = "QUARANTINEDTWIN"
				}
				w.viol = append(w.viol, fmt.Sprintf(kind+" whole copy %s (%.0f) after settle, no live whole copy: %s", id, cp.dur, w.desc(c, live)))
				break
			}
		}
	}
}

// ---- settle and liveness ----

var r19CompleteRe = regexp.MustCompile("custodian groups complete ([0-9x]+)`")

func (w *r19World) settle() {
	for round := 0; round < 5; round++ {
		w.exec(r19Op{Op: "scan", N: 31})
		w.exec(r19Op{Op: "canon", N: 0})
		w.exec(r19Op{Op: "rejudge"})
		for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
			nk := w.plan(v)
			sigs := slices.Sorted(func(yield func(string) bool) {
				for s := range nk {
					if !yield(s) {
						return
					}
				}
			})
			for _, sig := range sigs {
				w.followNoKeeper(sig, nk[sig])
			}
		}
		w.exec(r19Op{Op: "apply"})
		for _, g := range w.prune(false, 0) {
			if !g.Skipped {
				continue
			}
			if m := r19CompleteRe.FindStringSubmatch(g.Reason); m != nil {
				w.completeIfWhole(m[1])
			}
			if strings.Contains(g.Reason, "custodian undo "+g.Signature) {
				w.trail = append(w.trail, r19Op{Op: "undo-named", A: g.Signature})
				w.undo(g.Signature)
			}
		}
		w.oracle(r19Op{Op: "settle-prune"})
	}
}

// followNoKeeper does what a plan's no-keeper message tells the operator.
func (w *r19World) followNoKeeper(sig, detail string) {
	g, _, _ := w.l.GroupBySignature(w.ctx(), sig)
	if strings.Contains(detail, "custodian canon") {
		w.exec(r19Op{Op: "canon", N: 2, B: "true"})
	}
	if strings.Contains(detail, "groups complete") {
		for _, id := range g.SceneIDs {
			w.completeIfWholeIn(id, g)
		}
	}
	if strings.Contains(detail, "out of quarantine") || strings.Contains(detail, "inside "+w.qd()) {
		for _, q := range w.quarantined() {
			for _, id := range q.SceneIDs {
				if slices.Contains(g.SceneIDs, id) && id != q.Keeper {
					w.trail = append(w.trail, r19Op{Op: "undo-named", A: q.Signature})
					w.undo(q.Signature)
					break
				}
			}
		}
	}
}

func (w *r19World) completeIfWhole(sceneID string) {
	fid := w.primaryOf(sceneID)
	if cp := w.copies[fid]; cp != nil && w.r21VsCopies(cp) && !w.compl[fid] {
		w.exec(r19Op{Op: "complete", A: sceneID})
	}
}

func (w *r19World) liveness() {
	ctx := w.ctx()
	for _, g := range w.quarantined() {
		pr := w.prune(false, 0)
		reason := ""
		for _, p := range pr {
			if p.Signature == g.Signature {
				reason = p.Reason
			}
		}
		if g2, _, _ := w.l.GroupBySignature(ctx, g.Signature); g2.Verdict != ledger.VerdictQuarantined {
			continue
		}
		ok, why := w.undo(g.Signature)
		if !ok {
			kind := "PINNED"
			switch {
			case strings.Contains(why, "multifile scene") && strings.Contains(why, "is gone from Stash"):
				kind = "PINNEDMF"
			case strings.Contains(why, "multifile") && strings.Contains(reason, "nothing left to reclaim"):
				kind = "PINNEDMFCLEAN"
			case strings.Contains(why, "multifile") && strings.Contains(reason, "is not inside"):
				kind = "PINNEDMFMOVED"
			case strings.Contains(why, "multifile") && strings.Contains(reason, "left outside quarantine"):
				kind = "PINNEDMFOUT"
			}
			w.viol = append(w.viol, fmt.Sprintf("%s quarantined %s: prune says %q; undo: %s", kind, g.Signature, reason, why))
		}
	}
	// A planned group left with no keeper while a whole live copy sits in it.
	live, _ := w.where()
	for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		gs, _ := w.l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		for _, g := range gs {
			if g.Keeper != "" || len(g.SceneIDs) < 2 {
				continue
			}
			wholeIn := ""
			for _, id := range g.SceneIDs {
				fid := w.primaryOf(id)
				if cp := w.copies[fid]; cp != nil && live[fid] && w.whole(cp, false) {
					wholeIn = id
				}
			}
			if wholeIn == "" {
				continue
			}
			detail := ""
			for _, s := range g.Steps {
				if s.Outcome == "no keeper" {
					detail = s.Detail
				}
			}
			if strings.Contains(detail, "which decides them") {
				continue // overlap: waits for another group
			}
			kind := "NOKEEPER"
			if strings.Contains(detail, "every complete copy") {
				kind = "NOKEEPERPARTIAL"
			}
			w.viol = append(w.viol, fmt.Sprintf(kind+" %s %s: whole live copy %s; plan says %q", v, g.Signature, wholeIn, r19Norm.ReplaceAllString(detail, "#")))
		}
	}
}

// ---- driver ----

var r19Kinds = []string{"new", "new", "new", "dupfile", "probe", "scan", "scan", "scanall", "plan", "plan", "apply", "apply",
	"applyfail", "applycancel", "prune", "prune", "prunefail", "prunecancel", "undo", "handdel", "rescue", "untag",
	"confirm", "dismiss", "restore", "complete", "cleanq", "uncomplete", "canon", "canon", "rt", "rt", "rejudge", "sync", "cycle", "cycle"}

var r19Mixes = [][]string{
	r19Kinds,
	{"new", "new", "scan", "plan", "apply", "apply", "applyfail", "prune", "prune", "undo", "handdel", "rescue", "sync", "cycle", "cycle", "cycle",
		"canon", "rt", "complete", "confirm"},
	{"new", "new", "dupfile", "dupfile", "cycle", "cycle", "prune", "prunefail", "prunecancel", "applycancel", "applyfail", "undo", "handdel",
		"rescue", "untag", "scan", "scanall", "probe", "cleanq", "cleanq"},
	{"new", "new", "new", "cycle", "cycle", "prune", "prunefail", "undo", "cleanq", "cleanq", "handdel", "canon", "rt", "complete", "dupfile", "applyfail"},
}

func r19Kind(v string) string {
	if i := strings.IndexAny(v, " "); i > 0 {
		return v[:i]
	}
	return v
}

// r19Run plays ops (or generates them) and returns the first violation.
func r19Run(t *testing.T, seed uint64, steps int, script []r19Op, strict bool) (string, []r19Op, *r19World) {
	w := newR19World(t, seed)
	w.everSig = map[string]bool{}
	w.strict = strict
	if script == nil {
		for i := 0; i < 3; i++ {
			w.exec(w.genNew())
		}
		for i := 0; i < steps && len(w.viol) == 0; i++ {
			mix := r19Mixes[int(seed)%len(r19Mixes)]
			if m := os.Getenv("CUSTODIAN_SESSIONS_MIX"); m != "" {
				n, _ := strconv.Atoi(m)
				mix = r19Mixes[n]
			}
			w.exec(w.gen(mix))
		}
	} else {
		for _, o := range script {
			if len(w.viol) > 0 {
				break
			}
			if o.Op == "undo-named" {
				w.trail = append(w.trail, o)
				w.undo(o.A)
				continue
			}
			w.exec(o)
		}
	}
	random := len(w.trail)
	if len(w.viol) == 0 {
		w.settle()
	}
	if len(w.viol) == 0 {
		w.endChecks()
	}
	known := os.Getenv("CUSTODIAN_SESSIONS_KNOWN")
	for _, v := range w.viol {
		if known == "" || !slices.Contains(strings.Split(known, ","), r19Kind(v)) {
			return v, w.trail[:random], w
		}
	}
	return "", w.trail[:random], w
}

// r19Shrink drops ops while the same kind of violation still shows.
func r19Shrink(t *testing.T, seed uint64, trail []r19Op, kind string, strict bool) []r19Op {
	var script []r19Op
	for _, o := range trail {
		if o.Op != "undo-named" {
			script = append(script, o)
		}
	}
	for changed := true; changed; {
		changed = false
		for i := len(script) - 1; i >= 0; i-- {
			cand := slices.Delete(slices.Clone(script), i, i+1)
			var v string
			t.Run("shrink", func(t *testing.T) { v, _, _ = r19Run(t, seed, 0, cand, strict) })
			if v != "" && r19Kind(v) == kind {
				script, changed = cand, true
			}
		}
	}
	return script
}

func TestRandomSessionsWithOperatorActions(t *testing.T) {
	seeds, start := platformSeeds(40), 1
	if s := os.Getenv("CUSTODIAN_SESSIONS_SEEDS"); s != "" {
		seeds, _ = strconv.Atoi(s)
	}
	if s := os.Getenv("CUSTODIAN_SESSIONS_START"); s != "" {
		start, _ = strconv.Atoi(s)
	}
	steps := 30
	if s := os.Getenv("CUSTODIAN_SESSIONS_STEPS"); s != "" {
		steps, _ = strconv.Atoi(s)
	}
	strict := os.Getenv("CUSTODIAN_SESSIONS_STRICT") != ""
	shrink := os.Getenv("CUSTODIAN_SESSIONS_SHRINK") != ""
	counts := map[string]int{}
	notes := map[string]int{}
	kinds := map[string]int{}
	for seed := start; seed < start+seeds; seed++ {
		var v string
		var trail []r19Op
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			var w *r19World
			v, trail, w = r19Run(t, uint64(seed), steps, nil, strict)
			for k, n := range w.counts {
				counts[k] += n
			}
			for k, n := range w.notes {
				notes[k] += n
			}
		})
		if v == "" {
			continue
		}
		k := r19Kind(v)
		kinds[k]++
		msg := fmt.Sprintf("seed %d: %s\n  trail %v", seed, v, trail)
		if shrink && kinds[k] <= 3 {
			shrunk := r19Shrink(t, uint64(seed), trail, k, strict)
			var mv string
			t.Run("min", func(t *testing.T) { mv, _, _ = r19Run(t, uint64(seed), 0, shrunk, strict) })
			msg += fmt.Sprintf("\n  MIN %v\n  -> %s", shrunk, mv)
		}
		t.Log(msg)
	}
	for _, m := range []map[string]int{counts, notes} {
		keys := slices.Sorted(func(yield func(string) bool) {
			for k := range m {
				if !yield(k) {
					return
				}
			}
		})
		for _, k := range keys {
			t.Logf("%6d  %s", m[k], k)
		}
	}
	t.Logf("seeds %d..%d violations by kind: %v", start, start+seeds-1, kinds)
	if len(kinds) > 0 && os.Getenv("CUSTODIAN_SESSIONS_FAIL") != "" {
		t.Fail()
	}
}

func TestReplaySession(t *testing.T) {
	spec := os.Getenv("CUSTODIAN_SESSIONS_REPLAY")
	if spec == "" {
		t.Skip()
	}
	script := r19Parse(spec)
	v, trail, _ := r19Run(t, 1, 0, script, os.Getenv("CUSTODIAN_SESSIONS_STRICT") != "")
	t.Logf("violation: %s\ntrail %v", v, trail)
}

// ---- minimised reproductions ----

func TestUndoRecordsACappedLength(t *testing.T) {
	uhd := func(sc *stash.Scene) { withRes(sc, 3840, 2160) }
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(5915), uhd),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(6010),
			withTitle("T"), func(sc *stash.Scene) { sc.Date = "2020-01-01" }),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "", scenes})
	if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: "11", Source: "fss", Origin: "cat", Duration: 6000,
		LookupKey: "T\x1f2020-01-01", FetchedRun: 1}); err != nil {
		t.Fatal(err)
	}
	if k := planAll(t, l)[ab]; k != "10" {
		t.Fatalf("plan kept %q", k)
	}
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.scenes, "11") // operator deletes the quarantined loser (scene + file) in Stash
	f.mu.Unlock()
	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: ab, Commit: true})
	if err != nil || len(urep.Groups) == 0 || !urep.Groups[0].Done {
		t.Fatalf("undo: %v %+v", err, urep)
	}
	m, _ := l.MergedLengths(t.Context(), []string{"10"})
	t.Logf("merged_length(10) after undo = %v (prune would record %v)", m["10"], 6000.0)

	// a later 5905 s copy: no runtime on either member
	x := scene("13", "/data/keep/x.mp4", 9<<30, withOshash("dddddddddddddddd"), withDur(5905))
	f.mu.Lock()
	f.scenes["13"] = x
	live := []stash.Scene{f.scenes["10"], x}
	f.mu.Unlock()
	ax := "aaaaaaaaaaaaaaaa+dddddddddddddddd"
	r2, _ := l.BeginRun(t.Context(), "full", "")
	_ = l.UpsertScenes(t.Context(), r2, live)
	_ = l.ReplaceGroups(t.Context(), r2, []ledger.Group{{Signature: ax, SceneIDs: []string{"10", "13"}, Verdict: ledger.VerdictCertain, Reason: "x"}})
	_ = l.FinishRun(t.Context(), r2, ledger.RunSummary{})
	k := planAll(t, l)[ax]
	for _, id := range []string{"10"} { // the message's way out: 10 is whole (5915 against the 6000 runtime)
		if err := l.MarkComplete(t.Context(), id, "whole", "2026-12-17T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	k2 := planAll(t, l)[ax]
	g, _, _ := l.GroupBySignature(t.Context(), ax)
	if k == "" && k2 == "" {
		t.Errorf("no keeper before or after `groups complete 10`; merged_length(10)=%v; plan says %q", m["10"], g.Steps[0].Detail)
	}
}

func TestAMultifileTwinOfAMergedSceneIsSettled(t *testing.T) {
	sid := func(sc *stash.Scene) { sc.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "uuid-1"}} }
	a := scene("1", "/data/keep/1/a.mp4", 4<<30, withOshash("000000000000a008"), withDur(5880), sid)
	twin := a.Files[0]
	twin.ID, twin.Path = "g7", "/data/other/g7/a.mp4"
	a.Files = append(a.Files, twin)
	b := scene("3", "/data/keep/3/b.mp4", 8<<30, withOshash("000000000000a00f"), withDur(5800), sid,
		func(sc *stash.Scene) { withRes(sc, 3840, 2160) })
	f, c := newFakeStash(t, a, b)
	l := newLedger(t)
	ctx := t.Context()
	sync := func() {
		run, _ := l.BeginRun(ctx, "full", "")
		f.mu.Lock()
		all := []stash.Scene{}
		for _, id := range []string{"1", "3"} {
			if sc, ok := f.scenes[id]; ok {
				all = append(all, sc)
			}
		}
		f.mu.Unlock()
		_ = l.UpsertScenes(ctx, run, all)
		_, _, _ = l.TombstoneUnseen(ctx, run)
		_ = l.FinishRun(ctx, run, ledger.RunSummary{})
	}
	sync()
	w := &r19World{t: t, f: f, c: c, l: l, everSig: map[string]bool{}, counts: map[string]int{}, notes: map[string]int{}}
	w.scan(1 | 4) // stash_id, multifile
	w.plan(ledger.VerdictCertain)
	if _, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	ageApplied(t, l)
	for i := 0; i < 2; i++ {
		rep, _ := Prune(ctx, c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range rep.Groups {
			t.Logf("prune%d %s done=%v reason=%q", i, g.Signature, g.Done, g.Reason)
		}
	}
	urep, err := Undo(ctx, c, l, UndoOptions{Signature: "000000000000a008", Commit: true})
	for _, m := range urep.Multifiles {
		t.Logf("undo multifile done=%v reason=%q errs=%v", m.Done, m.Reason, m.Errs)
	}
	t.Logf("undo err=%v", err)
	k, _ := f.scene("3")
	for _, fl := range k.Files {
		t.Logf("keeper 3 holds %s at %s", fl.ID, fl.Path)
	}
	if verdictOf(t, l, "000000000000a008") == ledger.VerdictQuarantined {
		t.Errorf("multifile group pinned quarantined: prune says its scene is gone, undo refuses; twin g7 stays in quarantine on keeper 3")
	}
}

func r19TwoSceneWorld(t *testing.T) (*r19World, *fakeStash) {
	sid := func(sc *stash.Scene) { sc.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "uuid-1"}} }
	a := scene("1", "/data/keep/1/a.mp4", 4<<30, withOshash("000000000000a008"), withDur(5990), sid)
	twin := a.Files[0]
	twin.ID, twin.Path = "g24", "/data/other/g24/a.mp4"
	a.Files = append(a.Files, twin)
	b := scene("5", "/data/keep/5/b.mp4", 8<<30, withOshash("000000000000a024"), withDur(5990), sid,
		func(sc *stash.Scene) { withRes(sc, 3840, 2160) })
	f, c := newFakeStash(t, a, b)
	w := &r19World{t: t, f: f, c: c, l: newLedger(t), everSig: map[string]bool{}, counts: map[string]int{}, notes: map[string]int{},
		copies: map[string]*r19Copy{}, content: map[string]int{"1": 0, "5": 0}}
	w.sync()
	return w, f
}

func TestAPartialGroupHonoursACompleteMark(t *testing.T) {
	sid := func(sc *stash.Scene) { sc.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "uuid-1"}} }
	f, c := newFakeStash(t,
		scene("1", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(5905), sid,
			withTitle("T"), func(sc *stash.Scene) { sc.Date = "2020-01-01" }),
		scene("2", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(5930), sid))
	w := &r19World{t: t, f: f, c: c, l: newLedger(t), everSig: map[string]bool{}, counts: map[string]int{}, notes: map[string]int{}}
	w.sync()
	w.scan(1)
	ab := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	ctx := t.Context()
	for _, cn := range []ledger.Canonical{ // stash-box 5990 on both, FSS 6040 on 1: 50 s apart, they agree
		{SceneID: "1", Source: "stash-box", Origin: "https://sb", Duration: 5990, LookupKey: "uuid-1", FetchedRun: 1},
		{SceneID: "2", Source: "stash-box", Origin: "https://sb", Duration: 5990, LookupKey: "uuid-1", FetchedRun: 1},
		{SceneID: "1", Source: "fss", Origin: "cat", Duration: 6040, LookupKey: "T\x1f2020-01-01", FetchedRun: 1},
	} {
		if err := w.l.PutCanonical(ctx, cn); err != nil {
			t.Fatal(err)
		}
	}
	w.rejudge()
	t.Logf("verdict %s", verdictOf(t, w.l, ab))
	// both copies are short of 6040; plan names `groups complete <id>` if one
	// is whole. The operator checks 1: whole (not short of 2's 5930).
	if err := w.l.MarkComplete(ctx, "1", "whole", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	k := planVerdict(t, w.l, ledger.VerdictPartial)[ab]
	g, _, _ := w.l.GroupBySignature(ctx, ab)
	if k == "" {
		t.Errorf("no keeper though 1 is whole (complete, not short of 2's 5930); plan says %q", g.Steps[0].Detail)
	}
}

func TestUndoLeavesAnotherGroupsLoserAlone(t *testing.T) {
	w, f := r19TwoSceneWorld(t)
	w.scan(1 | 4) // both groups found
	w.plan(ledger.VerdictCertain)
	// apply acts on the stash_id group only: here, by tombstoning the multifile group first
	w.scan(1)
	w.plan(ledger.VerdictCertain)
	w.apply(0, 0)
	w.scan(1 | 4) // the multifile group revives, planned, never applied
	g, _, _ := w.l.GroupBySignature(t.Context(), "000000000000a008")
	t.Logf("multifile group verdict=%s applied=%d", g.Verdict, g.AppliedRun)
	ok, why := w.undo("000000000000a008")
	t.Logf("undo of the never-applied multifile group ok=%v %s", ok, why)
	sc, _ := f.scene("1")
	for _, fl := range sc.Files {
		t.Logf("scene 1 holds %s at %s tags=%d", fl.ID, fl.Path, len(sc.Tags))
	}
	t.Logf("stash group verdict %s", verdictOf(t, w.l, "000000000000a008+000000000000a024"))
	if ok && !insideDir(sc.Files[0].Path, DefaultQuarantineDir) {
		t.Errorf("undo of the never-applied multifile group moved the stash_id group's loser file out of quarantine")
	}
}

func TestAMultifileGroupKeepsTheProbedFile(t *testing.T) {
	a := scene("1", "/data/keep/1/a.mp4", 4<<30, withOshash("000000000000a008"), withDur(0))
	twin := a.Files[0]
	twin.ID, twin.Path, twin.Duration = "g6", "/data/other/g6/a.mp4", 6150
	a.Files = append(a.Files, twin)
	f, c := newFakeStash(t, a)
	w := &r19World{t: t, f: f, c: c, l: newLedger(t), everSig: map[string]bool{}, counts: map[string]int{}, notes: map[string]int{}}
	w.sync()
	w.scan(4)
	w.plan(ledger.VerdictCertain)
	w.apply(0, 0)
	w.prune(false, 0)
	sc, _ := f.scene("1")
	for _, fl := range sc.Files {
		t.Logf("scene 1 holds %s (%.0f s) at %s", fl.ID, fl.Duration, fl.Path)
	}
	if len(sc.Files) == 1 && sc.Files[0].Duration <= 0 {
		t.Errorf("multifile prune kept the file with no duration and deleted the measured one")
	}
}

func TestAMultifileGroupWithItsQuarantineCleanedSettles(t *testing.T) {
	a := scene("1", "/data/keep/1/a.mp4", 4<<30, withOshash("000000000000a008"), withDur(5990))
	twin := a.Files[0]
	twin.ID, twin.Path = "g7", "/data/other/g7/a.mp4"
	a.Files = append(a.Files, twin)
	f, c := newFakeStash(t, a)
	w := &r19World{t: t, f: f, c: c, l: newLedger(t), everSig: map[string]bool{}, counts: map[string]int{}, notes: map[string]int{}}
	w.sync()
	w.scan(4)
	w.plan(ledger.VerdictCertain)
	w.apply(0, 0)
	f.mu.Lock()
	sc := f.scenes["1"]
	var kept []stash.File
	for _, fl := range sc.Files {
		if !insideDir(fl.Path, DefaultQuarantineDir) {
			kept = append(kept, fl)
		}
	}
	sc.Files = kept // the operator deletes the quarantined file in Stash
	f.scenes["1"] = sc
	f.mu.Unlock()
	pr := w.prune(false, 0)
	for _, g := range pr {
		t.Logf("prune %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	ok, why := w.undo("000000000000a008")
	t.Logf("undo ok=%v %s", ok, why)
	if verdictOf(t, w.l, "000000000000a008") == ledger.VerdictQuarantined {
		t.Errorf("multifile group pinned quarantined after its twin was deleted from quarantine by hand")
	}
}

func TestUndoBringsALeftoverOutOfQuarantine(t *testing.T) {
	script := r19Parse("new:1:56:59600 new:2:33:59300 scan:23 plan:certain rt:0:6040 apply prune:1 undo:000000000000a008+000000000000a00f")
	if v, trail, _ := r19Run(t, 1, 0, script, false); v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
}

func r19Parse(spec string) []r19Op {
	var script []r19Op
	for _, f := range strings.Fields(spec) {
		p := strings.Split(f, ":")
		o := r19Op{Op: p[0]}
		// op[:A][:B][:N] — N is the last all-digit field when present
		rest := p[1:]
		if len(rest) > 0 {
			if n, err := strconv.Atoi(rest[len(rest)-1]); err == nil && (o.Op == "new" || o.Op == "scan" || o.Op == "cycle" || o.Op == "rt" || o.Op == "canon" || o.Op == "apply" || o.Op == "prune") && len(rest) >= 1 {
				o.N = n
				rest = rest[:len(rest)-1]
			}
		}
		if len(rest) > 0 {
			o.A = rest[0]
		}
		if len(rest) > 1 {
			o.B = rest[1]
		}
		script = append(script, o)
	}
	return script
}

// checkSubs: no content loses its last subtitle. Cove deletes a loser's
// subtitle only when the keeper has one of that name.
func (w *r19World) checkSubs() {
	ca, ok := w.c.(*coveAdapter)
	if !ok || len(w.subs) == 0 {
		return
	}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	left := map[int]bool{}
	for i, id := range ca.fc.textIDs {
		if c, ok := w.subs[id]; ok {
			left[c] = true
			if inAnyQ(ca.fc.texts[i]) {
				w.counts["subtitle-in-quarantine"]++
			}
		}
	}
	w.counts["subtitle-deleted"] += len(w.subs) - len(ca.fc.textIDs)
	for _, c := range w.subs {
		if !left[c] {
			w.viol = append(w.viol, fmt.Sprintf("SUBTITLE content %d lost its last subtitle", c))
			return
		}
	}
}
