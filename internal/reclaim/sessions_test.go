package reclaim

import (
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/planning"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

type genWorld struct {
	t       *testing.T
	f       *fakeStash
	c       server.Server
	l       *ledger.Ledger
	r       *rand.Rand
	next    int
	mode    int // 0 no runtime, 1 runtime on every scene, 2 runtime on the first scene only
	ever    map[string]float64
	handDel map[string]bool
	trail   []string
	reasons map[string]int
	carried map[string]float64 // r21: copies prune deleted, capped at the runtime on file then
	preRts  []float64          // r21: the group's runtimes before the step
}

func (w *genWorld) rtsNow() []float64 {
	w.f.mu.Lock()
	_, one := w.f.scenes["1"]
	n := len(w.f.scenes)
	w.f.mu.Unlock()
	if w.mode == 1 && n > 0 || w.mode == 2 && one {
		return []float64{6000}
	}
	return nil
}

var genDurs = []float64{6000, 5990, 5960, 5930, 5915, 5905, 5880, 6010, 6050, 6080}

func (w *genWorld) addCopy() {
	w.next++
	id := strconv.Itoa(w.next)
	d := genDurs[w.r.IntN(len(genDurs))]
	sc := scene(id, "/data/keep/"+id+".mp4", int64(1+w.r.IntN(8))<<30, withOshash(fmt.Sprintf("%016x", 0xa000+w.next)), withDur(d))
	if w.r.IntN(2) == 0 {
		withRes(&sc, 3840, 2160)
	}
	sc.Files[0].BitRate = int64(5+w.r.IntN(30)) * 1_000_000
	sc.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "uuid-1"}}
	w.f.mu.Lock()
	w.f.scenes[id] = sc
	w.f.mu.Unlock()
	w.ever[sc.Files[0].ID] = d
	w.sync()
	if w.mode == 1 || (w.mode == 2 && w.next == 1) {
		if err := w.l.PutCanonical(w.t.Context(), ledger.Canonical{SceneID: id, Source: "stash-box", Origin: "https://sb", Duration: 6000, LookupKey: "uuid-1", FetchedRun: 1}); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *genWorld) sync() {
	ctx := w.t.Context()
	run, _ := w.l.BeginRun(ctx, "full", "")
	w.f.mu.Lock()
	var all []stash.Scene
	for _, sc := range w.f.scenes {
		all = append(all, sc)
	}
	w.f.mu.Unlock()
	if err := w.l.UpsertScenes(ctx, run, all); err != nil {
		w.t.Fatal(err)
	}
	_, _, _ = w.l.TombstoneUnseen(ctx, run)
	_ = w.l.FinishRun(ctx, run, ledger.RunSummary{})
}

func (w *genWorld) scan() {
	if _, err := evidence.Run(w.t.Context(), w.l, []evidence.Generator{evidence.StashIDGenerator{}}, evidence.Policy{Tolerance: evidence.DefaultTolerance, Trimmed: evidence.DefaultTrimmed}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *genWorld) plan() {
	ctx := w.t.Context()
	if err := evidence.MarkScenes(ctx, w.l, 0); err != nil {
		w.t.Fatal(err)
	}
	var groups []ledger.Group
	for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		gs, _ := w.l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		groups = append(groups, gs...)
	}
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.SceneIDs...)
	}
	files, _ := w.l.PrimaryFiles(ctx, ids)
	r := keeper.DefaultRules()
	r.QuarantineDir = DefaultQuarantineDir
	if _, _, err := planning.Choose(ctx, w.l, groups, files, r); err != nil {
		w.t.Fatal(err)
	}
	for _, g := range groups {
		g2, _, _ := w.l.GroupBySignature(ctx, g.Signature)
		if g2.Keeper == "" {
			for _, s := range g2.Steps {
				if s.Outcome == "no keeper" {
					w.note("plan: " + s.Detail)
				}
			}
		}
	}
}

var genNorm = regexp.MustCompile(`[0-9a-f]{16}(\+[0-9a-f]{16})*|\b\d+(\.\d+)?s?\b|/data/\S+`)

func (w *genWorld) note(s string) {
	w.reasons[genNorm.ReplaceAllString(s, "#")]++
}

func (w *genWorld) apply(fail bool) {
	if fail {
		w.f.failNth = map[string]int{"moveFiles": 1 + w.r.IntN(2)}
		w.f.seen = map[string]int{}
	}
	rep, _ := Apply(w.t.Context(), w.c, w.l, Options{Commit: true, BackupDir: w.t.TempDir()})
	w.f.failNth = map[string]int{}
	for _, g := range rep.Groups {
		if g.Skipped {
			w.note("apply: " + g.Reason)
		}
	}
}

func (w *genWorld) prune() []PruneGroup {
	ageApplied(w.t, w.l)
	rep, _ := Prune(w.t.Context(), w.c, w.l, PruneOptions{Commit: true, BackupDir: w.t.TempDir()})
	for _, g := range rep.Groups {
		if g.Skipped {
			w.note("prune: " + g.Reason)
		}
	}
	return rep.Groups
}

func (w *genWorld) quarantined() []ledger.Group {
	gs, _ := w.l.Groups(w.t.Context(), ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	return gs
}

func (w *genWorld) undo(sig string) bool {
	ok, _ := w.undoWhy(sig)
	return ok
}

func (w *genWorld) undoWhy(sig string) (bool, string) {
	rep, err := Undo(w.t.Context(), w.c, w.l, UndoOptions{Signature: sig, Commit: true})
	if err != nil {
		return false, err.Error()
	}
	if len(rep.Groups) == 0 {
		return false, "no group"
	}
	g := rep.Groups[0]
	why := fmt.Sprintf("%s %v", g.Reason, g.Errs)
	if !g.Done {
		w.note("undo: " + why)
	}
	return g.Done, why
}

func (w *genWorld) quarantineScenes() []string {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	var out []string
	for id, sc := range w.f.scenes {
		if pf := sc.PrimaryFile(); pf != nil && insideDir(pf.Path, DefaultQuarantineDir) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (w *genWorld) step(op string) {
	w.trail = append(w.trail, op)
	w.preRts = w.rtsNow()
	defer func() {
		if os.Getenv("CUSTODIAN_GEN_DEBUG") != "" {
			w.f.mu.Lock()
			var st []string
			for id, sc := range w.f.scenes {
				for _, fl := range sc.Files {
					st = append(st, fmt.Sprintf("%s:%s:%.0f:%s:t%d", id, fl.ID, fl.Duration, fl.Path, len(sc.Tags)))
				}
			}
			w.f.mu.Unlock()
			sort.Strings(st)
			gs, _ := w.l.Groups(w.t.Context(), ledger.GroupFilter{})
			var gl []string
			for _, g := range gs {
				gl = append(gl, fmt.Sprintf("%v/%s/k%s", g.SceneIDs, g.Verdict, g.Keeper))
			}
			m, _ := w.l.MergedLengths(w.t.Context(), []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"})
			w.t.Logf("%s -> %v | groups %v | merged %v", op, st, gl, m)
		}
	}()
	switch op {
	case "new":
		w.addCopy()
	case "sync":
		w.sync()
	case "scan":
		w.sync()
		w.scan()
	case "plan":
		w.plan()
	case "cycle":
		w.sync()
		w.scan()
		w.plan()
		w.apply(w.r.IntN(4) == 0)
	case "apply":
		w.apply(false)
	case "applyfail":
		w.apply(true)
	case "prune":
		w.prune()
	case "undo":
		if q := w.quarantined(); len(q) > 0 {
			w.undo(q[w.r.IntN(len(q))].Signature)
		}
	case "handdel": // operator deletes a quarantined scene and its file in Stash
		if q := w.quarantineScenes(); len(q) > 0 {
			id := q[w.r.IntN(len(q))]
			w.f.mu.Lock()
			for _, fl := range w.f.scenes[id].Files {
				w.handDel[fl.ID] = true
			}
			delete(w.f.scenes, id)
			w.f.mu.Unlock()
		}
	case "rescue": // operator un-tags a quarantined scene and moves its file back
		if q := w.quarantineScenes(); len(q) > 0 {
			id := q[w.r.IntN(len(q))]
			w.f.mu.Lock()
			sc := w.f.scenes[id]
			sc.Tags = nil
			sc.Files[0].Path = "/data/keep/" + id + "-back.mp4"
			w.f.scenes[id] = sc
			w.f.mu.Unlock()
		}
	}
}

// wholeO is the spec over everything ever known: within the trimmed line of
// the runtime, or with none, not short of any copy that ever existed.
func (w *genWorld) wholeO(d float64) bool {
	if os.Getenv("CUSTODIAN_OLD_ORACLE") != "" {
		if w.mode == 1 || (w.mode == 2 && !keeper.Short(d, 6000)) {
			return !keeper.Short(d, 6000)
		}
		for _, o := range w.ever {
			if keeper.Short(d, o) {
				return false
			}
		}
		return true
	}
	// r21: the group's runtimes (scene 1's only while it is in Stash) and its
	// copies: those in Stash plus what prune merged.
	rts := w.rtsNow()
	present := map[string]float64{}
	w.f.mu.Lock()
	for _, sc := range w.f.scenes {
		for _, fl := range sc.Files {
			present[fl.ID] = fl.Duration
		}
	}
	w.f.mu.Unlock()
	for id, dd := range w.ever {
		if _, ok := present[id]; !ok && !w.handDel[id] {
			if _, seen := w.carried[id]; !seen {
				w.carried[id] = capAt(dd, append(slices.Clone(w.preRts), rts...))
			}
		}
	}
	var others []float64
	for _, o := range present {
		others = append(others, o)
	}
	for _, o := range w.carried {
		others = append(others, o)
	}
	return keeper.Whole(d, rts, false, others)
}

// checkAt: mid-session (final false) a copy in quarantine is not yet lost.
func (w *genWorld) checkAt(final bool) string {
	w.f.mu.Lock()
	live := map[string]float64{}
	quar := map[string]float64{}
	for _, sc := range w.f.scenes {
		for _, fl := range sc.Files {
			if insideDir(fl.Path, DefaultQuarantineDir) {
				quar[fl.ID] = fl.Duration
			} else {
				live[fl.ID] = fl.Duration
			}
		}
	}
	w.f.mu.Unlock()
	var lost []string
	for id, d := range w.ever {
		_, l := live[id]
		_, q := quar[id]
		if ((q && (final || os.Getenv("CUSTODIAN_OLD_ORACLE") != "")) || (!l && !q && !w.handDel[id])) && w.wholeO(d) {
			lost = append(lost, fmt.Sprintf("%s(%.0f)", id, d))
		}
	}
	if len(lost) == 0 || len(live) == 0 {
		return ""
	}
	for _, d := range live {
		if w.wholeO(d) {
			return ""
		}
	}
	// only a finished state counts: something must be reclaimed or no group
	// left to act
	sort.Strings(lost)
	return fmt.Sprintf("live %v all not whole; whole copies lost to custodian: %v", live, lost)
}

func TestRandomSessionsKeepWholeCopiesAndSettle(t *testing.T) {
	seeds, start, steps := platformSeeds(40), 1, 25
	if s := os.Getenv("CUSTODIAN_GEN_SEEDS"); s != "" {
		seeds, _ = strconv.Atoi(s)
	}
	if s := os.Getenv("CUSTODIAN_GEN_START"); s != "" {
		start, _ = strconv.Atoi(s)
	}
	if s := os.Getenv("CUSTODIAN_GEN_STEPS"); s != "" {
		steps, _ = strconv.Atoi(s)
	}
	ops := []string{"new", "new", "scan", "plan", "apply", "apply", "applyfail", "prune", "prune", "undo", "handdel", "rescue", "sync", "cycle", "cycle", "cycle"}
	all := map[string]int{}
	viol := 0
	for seed := start; seed < start+seeds; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			f, c := newFakeStash(t)
			w := &genWorld{t: t, f: f, c: sessionServer(t, f, c, uint64(seed)), l: newLedger(t), r: rand.New(rand.NewPCG(uint64(seed), 77)),
				ever: map[string]float64{}, handDel: map[string]bool{}, reasons: map[string]int{}, carried: map[string]float64{}}
			w.mode = seed % 3
			for i := 0; i < 3; i++ {
				w.step("new")
			}
			for i := 0; i < steps; i++ {
				w.step(ops[w.r.IntN(len(ops))])
				if v := w.checkAt(false); v != "" {
					viol++
					t.Errorf("seed %d mode %d: %s after %v", seed, w.mode, v, w.trail)
					return
				}
			}
			// settle: follow the cycle and any undo a message names
			for round := 0; round < 4; round++ {
				w.step("scan")
				w.step("plan")
				w.step("apply")
				for _, g := range w.prune() {
					if g.Skipped && strings.Contains(g.Reason, "custodian undo "+g.Signature) {
						w.trail = append(w.trail, "undo-named")
						w.undo(g.Signature)
					}
				}
				if v := w.checkAt(round == 3); v != "" {
					viol++
					t.Errorf("seed %d mode %d settle: %s after %v", seed, w.mode, v, w.trail)
					return
				}
			}
			for _, g := range w.quarantined() {
				pr := w.prune()
				reason := ""
				for _, p := range pr {
					if p.Signature == g.Signature {
						reason = genNorm.ReplaceAllString(p.Reason, "#")
					}
				}
				ok, why := w.undoWhy(g.Signature)
				msg := fmt.Sprintf("STUCK after settle: prune says %q; undo works=%v %s", reason, ok, genNorm.ReplaceAllString(why, "#"))
				all[msg]++
				if !ok {
					t.Errorf("seed %d mode %d: pinned %s (%s) trail=%v", seed, w.mode, g.Signature, msg, w.trail)
				}
			}
			for k, v := range w.reasons {
				all[k] += v
			}
		})
	}
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("%5d  %s", all[k], k)
	}
	t.Logf("seeds=%d violations=%d", seeds, viol)
}

func TestPruneKeepsAGoneLosersLengthBesideALiveOne(t *testing.T) {
	uhd := func(sc *stash.Scene) { withRes(sc, 3840, 2160) }
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3530), uhd),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3500)),
		scene("12", "/data/keep/c.mp4", 4<<30, withOshash("cccccccccccccccc"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb+cccccccccccccccc"
	seedGroups(t, l, planned{abc, "", scenes})
	if k := planAll(t, l)[abc]; k != "10" {
		t.Fatalf("plan kept %q", k)
	}
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.scenes, "12") // operator deletes the 3600 s loser (scene + file) in Stash
	f.mu.Unlock()
	ageApplied(t, l)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune done=%v reason=%q settled=%q err=%v", g.Done, g.Reason, g.Settled, err)
	}
	m, _ := l.MergedLengths(t.Context(), []string{"10"})
	t.Logf("verdict=%s merged_length(10)=%v", verdictOf(t, l, abc), m)

	// weeks later a 4K 3440 s copy turns up beside the keeper (no runtime on file)
	x := scene("13", "/data/keep/x.mp4", 9<<30, withOshash("dddddddddddddddd"), withDur(3440), uhd, func(sc *stash.Scene) { sc.Files[0].BitRate = 40_000_000 })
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
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	ageApplied(t, l)
	prep, _ = Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune2 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	_, still := f.scene("10")
	if k == "13" && !still && m["10"] < 3600 {
		t.Errorf("kept 13 (3440 s, short of the 3600 s copy 12 by 160 s) and deleted 10 (3530 s, whole against every copy); merged_length(10)=%v", m["10"])
	}
}

func TestARuntimeVouchedKeeperIsNotOutweighedLater(t *testing.T) {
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
	ageApplied(t, l)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune done=%v reason=%q err=%v", g.Done, g.Reason, err)
	}
	m, _ := l.MergedLengths(t.Context(), []string{"10"})
	t.Logf("merged_length(10)=%v", m)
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
	g, _, _ := l.GroupBySignature(t.Context(), ax)
	for _, st := range g.Steps {
		t.Logf("  step %s: %s %s", st.Rule, st.Outcome, st.Detail)
	}
	for _, id := range []string{"10", "13"} {
		if err := l.MarkComplete(t.Context(), id, "whole", "2026-12-17T00:00:00Z"); err != nil {
			t.Logf("complete %s: %v", id, err)
		}
	}
	k2 := planAll(t, l)[ax]
	t.Logf("keeper before complete=%q after complete 10 and 13=%q", k, k2)
	if k == "" && k2 == "" {
		t.Errorf("plan names `groups complete`; completing both copies still leaves no keeper")
	}
}

func TestAnUndoneApplysRowsDoNotPinAGroup(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
		scene("12", "/data/keep/c.mp4", 4<<30, withOshash("cccccccccccccccc"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb+cccccccccccccccc"
	seedGroups(t, l, planned{abc, "", scenes})
	planAll(t, l)
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: abc, Commit: true})
	t.Logf("undo1 err=%v done=%v", err, urep.Groups[0].Done)
	planAll(t, l)
	f.failOn["moveFiles"] = "boom" // the second apply breaks at loser 11's move
	rep, _ := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply2 done=%v recorded=%v errs=%v", g.Done, g.Recorded, g.Errs)
	}
	delete(f.failOn, "moveFiles")
	f.mu.Lock()
	delete(f.scenes, "12") // never reached by apply 2; deleted by hand
	f.mu.Unlock()
	ageApplied(t, l)
	for i := 0; i < 2; i++ {
		prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range prep.Groups {
			t.Logf("prune%d done=%v reason=%q", i, g.Done, g.Reason)
		}
		urep, _ = Undo(t.Context(), c, l, UndoOptions{Signature: abc, Commit: true})
		for _, g := range urep.Groups {
			for _, lo := range g.Losers {
				t.Logf("undo%d loser %s errs=%v notes=%v", i, lo.SceneID, lo.Errs, lo.Notes)
			}
			t.Logf("undo%d done=%v errs=%v", i, g.Done, g.Errs)
		}
	}
	if v := verdictOf(t, l, abc); v == ledger.VerdictQuarantined {
		t.Errorf("group pinned: prune names undo, undo refuses loser 12 on applied_file rows a reversed apply left")
	}
}

func TestABrokenApplyWithItsQuarantineCleanedIsReleased(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
		scene("12", "/data/keep/c.mp4", 4<<30, withOshash("cccccccccccccccc"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb+cccccccccccccccc"
	seedGroups(t, l, planned{abc, "", scenes})
	planAll(t, l)
	f.failNth = map[string]int{"moveFiles": 2}
	rep, _ := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply done=%v recorded=%v errs=%v", g.Done, g.Recorded, g.Errs)
	}
	f.failNth = map[string]int{}
	f.mu.Lock()
	t.Logf("11 now at %s", f.scenes["11"].Files[0].Path)
	delete(f.scenes, "11") // the quarantined loser, deleted by hand
	f.mu.Unlock()
	ageApplied(t, l)
	for i := 0; i < 2; i++ {
		prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range prep.Groups {
			t.Logf("prune%d done=%v reason=%q", i, g.Done, g.Reason)
		}
		urep, _ := Undo(t.Context(), c, l, UndoOptions{Signature: abc, Commit: true})
		for _, g := range urep.Groups {
			t.Logf("undo%d done=%v errs=%v", i, g.Done, g.Errs)
		}
	}
	if v := verdictOf(t, l, abc); v == ledger.VerdictQuarantined {
		t.Errorf("group pinned: prune names undo, undo refuses the gone loser 11")
	}
}

func TestARescueAndACleanedQuarantineIsReleased(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
		scene("12", "/data/keep/c.mp4", 4<<30, withOshash("cccccccccccccccc"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb+cccccccccccccccc"
	seedGroups(t, l, planned{abc, "", scenes})
	planAll(t, l)
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	sc := f.scenes["12"]
	sc.Tags = nil
	sc.Files[0].Path = "/data/keep/c.mp4"
	f.scenes["12"] = sc
	delete(f.scenes, "11")
	f.mu.Unlock()
	ageApplied(t, l)
	prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune done=%v reason=%q", g.Done, g.Reason)
	}
	urep, _ := Undo(t.Context(), c, l, UndoOptions{Signature: abc, Commit: true})
	for _, g := range urep.Groups {
		t.Logf("undo done=%v errs=%v", g.Done, g.Errs)
	}
	if v := verdictOf(t, l, abc); v == ledger.VerdictQuarantined {
		t.Errorf("group pinned quarantined: no command releases it")
	}
}
