package reclaim

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// r20 extends r19's sessions with operations neither generator had: apply and
// prune under --limit, files re-probed with a new duration, scenes merged by
// hand in Stash, stash_id edits, an incremental sync that never tombstones,
// organize-style moves of a file inside the library, and an oracle that judges
// a deleted never-probed copy by its true length.

var r20Extra = []string{"applylimit", "prunelimit", "reprobe", "handmerge", "sidedit", "isync", "iscan", "organize"}

var r21Extra = []string{"renew", "outage", "back", "back", "qdir"}

func (w *r19World) gen20(kinds []string) r19Op {
	if w.r.IntN(3) != 0 {
		return w.gen(kinds)
	}
	extra := r20Extra
	if os.Getenv("CUSTODIAN_R21_OPS") != "" {
		extra = append(slices.Clone(r20Extra), r21Extra...)
	}
	k := extra[w.r.IntN(len(extra))]
	switch k {
	case "renew":
		ids := w.scenesWhere(func(sc stash.Scene) bool { return len(sc.Files) > 0 })
		if len(ids) == 0 {
			return r19Op{Op: "sync"}
		}
		return r19Op{Op: "renew", A: ids[w.r.IntN(len(ids))]}
	case "outage":
		return r19Op{Op: "outage", N: 1 + w.r.IntN(2)}
	case "back":
		return r19Op{Op: "back"}
	case "qdir":
		return r19Op{Op: "qdir"}
	case "applylimit":
		return r19Op{Op: "applylimit", N: 1 + w.r.IntN(2)}
	case "prunelimit":
		return r19Op{Op: "prunelimit", N: 1 + w.r.IntN(2)}
	case "reprobe":
		var ids []string
		for id, cp := range w.copies {
			if cp.dur > 0 {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		if len(ids) == 0 {
			return r19Op{Op: "sync"}
		}
		deltas := []int{-150, -95, -60, -30, 30, 60, 95, 150}
		return r19Op{Op: "reprobe", A: ids[w.r.IntN(len(ids))], N: deltas[w.r.IntN(len(deltas))] + 1000}
	case "handmerge":
		// src into dst, same content: half the time a quarantined loser into a live scene.
		var src []string
		if w.r.IntN(2) == 0 {
			src = w.scenesWhere(inQuar)
		} else {
			src = w.scenesWhere(func(sc stash.Scene) bool { return len(sc.Files) > 0 })
		}
		if len(src) == 0 {
			return r19Op{Op: "sync"}
		}
		s := src[w.r.IntN(len(src))]
		dst := w.scenesWhere(func(sc stash.Scene) bool {
			return sc.ID != s && len(sc.Files) > 0 && !inQuar(sc) && w.content[sc.ID] == w.content[s]
		})
		if len(dst) == 0 {
			return r19Op{Op: "sync"}
		}
		return r19Op{Op: "handmerge", A: s, B: dst[w.r.IntN(len(dst))]}
	case "sidedit":
		ids := w.scenesWhere(func(sc stash.Scene) bool { return len(sc.Files) > 0 })
		if len(ids) == 0 {
			return r19Op{Op: "sync"}
		}
		return r19Op{Op: "sidedit", A: ids[w.r.IntN(len(ids))]}
	case "organize":
		ids := w.scenesWhere(func(sc stash.Scene) bool { return len(sc.Files) > 0 })
		if len(ids) == 0 {
			return r19Op{Op: "sync"}
		}
		return r19Op{Op: "organize", A: ids[w.r.IntN(len(ids))], N: 1 + w.r.IntN(2)}
	case "isync":
		return r19Op{Op: "isync"}
	case "iscan":
		return r19Op{Op: "iscan", N: 1 + w.r.IntN(31)}
	}
	return r19Op{Op: "sync"}
}

func (w *r19World) isync() {
	ctx := w.ctx()
	run, _ := w.l.BeginRun(ctx, "incremental", "")
	w.f.mu.Lock()
	var all []stash.Scene
	for _, sc := range w.f.scenes {
		all = append(all, sc)
	}
	w.f.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if err := w.l.UpsertScenes(ctx, run, all); err != nil {
		w.fail("isync: " + err.Error())
	}
	_ = w.l.FinishRun(ctx, run, ledger.RunSummary{})
}

//nolint:gocyclo // one case per operation
func (w *r19World) exec20(o r19Op) {
	switch o.Op {
	case "applylimit", "prunelimit", "reprobe", "handmerge", "sidedit", "isync", "iscan", "organize", "rm", "renew", "outage", "back", "qdir":
	default:
		w.exec(o)
		w.check20(o)
		return
	}
	w.trail = append(w.trail, o)
	switch o.Op {
	case "applylimit":
		_, _ = Apply(w.ctx(), w.c, w.l, Options{Commit: true, Limit: o.N, BackupDir: w.t.TempDir(), QuarantineDir: w.qd()})
	case "prunelimit":
		ageApplied(w.t, w.l)
		_, _ = Prune(w.ctx(), w.c, w.l, PruneOptions{Commit: true, Limit: o.N, BackupDir: w.t.TempDir(), QuarantineDir: w.qd()})
	case "reprobe":
		w.f.mu.Lock()
		for id, sc := range w.f.scenes {
			for i := range sc.Files {
				if sc.Files[i].ID == o.A && sc.Files[i].Duration > 0 {
					cp := w.copies[o.A]
					nd := cp.dur + float64(o.N-1000)
					// same bytes, same length: every twin is re-probed with it
					for _, tw := range w.copies {
						if tw == cp || tw.twin == cp.file || cp.twin == tw.file || (cp.twin != "" && tw.twin == cp.twin) {
							tw.dur, tw.trueDur = nd, nd
						}
					}
					for id2, sc2 := range w.f.scenes {
						sc2.Files = slices.Clone(sc2.Files)
						for j := range sc2.Files {
							if c2 := w.copies[sc2.Files[j].ID]; c2 != nil && c2.dur == nd && sc2.Files[j].Duration > 0 {
								sc2.Files[j].Duration = nd
							}
						}
						w.f.scenes[id2] = sc2
					}
					_ = id
					w.counts["reprobe"]++
				}
			}
		}
		w.f.mu.Unlock()
	case "handmerge":
		w.f.mu.Lock()
		src, ok1 := w.f.scenes[o.A]
		dst, ok2 := w.f.scenes[o.B]
		if ok1 && ok2 {
			dst.Files = append(slices.Clone(dst.Files), src.Files...)
			for _, x := range src.StashIDs {
				if !slices.Contains(dst.StashIDs, x) {
					dst.StashIDs = append(slices.Clone(dst.StashIDs), x)
				}
			}
			w.f.scenes[o.B] = dst
			delete(w.f.scenes, o.A)
			for _, fl := range src.Files {
				if cp := w.copies[fl.ID]; cp != nil {
					cp.scene = o.B
				}
				delete(w.compl, fl.ID) // the mark is on oshash+scene
			}
			w.counts["handmerge"]++
		}
		w.f.mu.Unlock()
	case "sidedit":
		w.f.mu.Lock()
		if sc, ok := w.f.scenes[o.A]; ok {
			if len(sc.StashIDs) > 0 {
				sc.StashIDs = nil
				w.sid[o.A] = false
			} else {
				sc.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: fmt.Sprintf("uuid-%d", w.content[o.A])}}
				w.sid[o.A] = true
			}
			w.f.scenes[o.A] = sc
			w.counts["sidedit"]++
		}
		w.f.mu.Unlock()
	case "isync":
		w.isync()
	case "renew":
		w.doRenew(o)
	case "outage":
		w.doOutage(o)
	case "back":
		w.doBack()
	case "qdir":
		if w.qdir == "" {
			w.qdir = r21Q2
		} else {
			w.qdir = ""
		}
		w.counts["qdir"]++
	case "rm": // the operator deletes a scene and its files in Stash
		w.f.mu.Lock()
		if sc, ok := w.f.scenes[o.A]; ok {
			for _, fl := range sc.Files {
				w.handDel[fl.ID] = true
			}
			delete(w.f.scenes, o.A)
		}
		w.f.mu.Unlock()
	case "iscan":
		w.isync()
		w.scan(o.N)
	case "organize":
		// organize/file moves a primary file to its filed path in the library.
		w.f.mu.Lock()
		if sc, ok := w.f.scenes[o.A]; ok && len(sc.Files) > 0 {
			i := 0
			if o.N == 2 {
				i = len(sc.Files) - 1
			}
			if !inAnyQ(sc.Files[i].Path) {
				sc.Files = slices.Clone(sc.Files)
				sc.Files[i].Path = "/data/filed/" + o.A + "/" + sc.Files[i].ID + "-" + sc.Files[i].Basename
				w.f.scenes[o.A] = sc
				w.counts["organize"]++
			}
		}
		w.f.mu.Unlock()
	}
	w.oracle(o)
	w.check20(o)
}

// check20: a never-probed copy deleted while its true length was whole and no
// whole copy is left live.
func (w *r19World) check20(o r19Op) {
	if os.Getenv("CUSTODIAN_LONG_TRUEDUR") == "" {
		return
	}
	live, quar := w.where()
	ids := make([]string, 0, len(w.copies))
	for id := range w.copies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		cp := w.copies[id]
		if cp.dur > 0 || cp.trueDur <= 0 || live[id] || quar[id] || w.handDel[id] || w.judged["u"+id] {
			continue
		}
		twinLeft := false
		for tid, tw := range w.copies {
			if (tw.twin == cp.file || cp.twin == tw.file || (cp.twin != "" && tw.twin == cp.twin)) && (live[tid] || quar[tid]) {
				twinLeft = true
			}
		}
		if twinLeft {
			continue
		}
		w.judged["u"+id] = true
		fileScene, _, _, live2, primary := w.snapshot()
		cands := w.candidates(id, cp.scene)
		bad := 0
		for _, g := range cands {
			if w.wholeIn(cp, cp.trueDur, g, fileScene, primary) && len(w.liveWholeIn(g, fileScene, primary, live2)) == 0 {
				bad++
			}
		}
		if len(cands) > 0 && bad == len(cands) {
			w.viol = append(w.viol, fmt.Sprintf("DELETED-UNPROBED copy %s (true %.0f) deleted by %s; no live whole copy left: %s", id, cp.trueDur, o, w.desc(cp.content, live)))
		}
	}
}

func r20Run(t *testing.T, seed uint64, steps int, script []r19Op, strict bool) (string, []r19Op, *r19World) {
	w := newR19World(t, seed)
	w.everSig = map[string]bool{}
	w.strict = strict
	if script == nil {
		for i := 0; i < 3; i++ {
			w.exec20(w.genNew())
		}
		for i := 0; i < steps && len(w.viol) == 0; i++ {
			mix := r19Mixes[int(seed)%len(r19Mixes)]
			w.exec20(w.gen20(mix))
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
			w.exec20(o)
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
		if strings.HasPrefix(v, "PINNED ") && strings.Contains(v, "[keeper ") && strings.Contains(v, "is gone from Stash]") {
			v = "PINNEDKEEPERGONE" + strings.TrimPrefix(v, "PINNED")
		}
		if known == "" || !slices.Contains(strings.Split(known, ","), r19Kind(v)) {
			return v, w.trail[:random], w
		}
	}
	return "", w.trail[:random], w
}

func r20Shrink(t *testing.T, seed uint64, trail []r19Op, kind string, strict bool) []r19Op {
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
			t.Run("shrink", func(t *testing.T) { v, _, _ = r20Run(t, seed, 0, cand, strict) })
			if v != "" && r19Kind(v) == kind {
				script, changed = cand, true
			}
		}
	}
	return script
}

func TestLongSessionsWithHandEdits(t *testing.T) {
	seeds, start, steps := platformSeeds(40), 1, 60
	if s := os.Getenv("CUSTODIAN_LONG_SEEDS"); s != "" {
		seeds, _ = strconv.Atoi(s)
	}
	if s := os.Getenv("CUSTODIAN_LONG_START"); s != "" {
		start, _ = strconv.Atoi(s)
	}
	if s := os.Getenv("CUSTODIAN_LONG_STEPS"); s != "" {
		steps, _ = strconv.Atoi(s)
	}
	strict := os.Getenv("CUSTODIAN_LONG_STRICT") != ""
	shrink := os.Getenv("CUSTODIAN_LONG_SHRINK") != ""
	kinds := map[string]int{}
	counts := map[string]int{}
	notes := map[string]int{}
	for seed := start; seed < start+seeds; seed++ {
		var v string
		var trail []r19Op
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			var w *r19World
			v, trail, w = r20Run(t, uint64(seed), steps, nil, strict)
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
		if shrink && kinds[k] <= 2 {
			shrunk := r20Shrink(t, uint64(seed), trail, k, strict)
			var mv string
			t.Run("min", func(t *testing.T) { mv, _, _ = r20Run(t, uint64(seed), 0, shrunk, strict) })
			msg += fmt.Sprintf("\n  MIN %v\n  -> %s", shrunk, mv)
		}
		t.Log(msg)
	}
	if os.Getenv("CUSTODIAN_LONG_NOTES") != "" {
		for _, m := range []map[string]int{counts, notes} {
			for _, k := range slices.Sorted(func(yield func(string) bool) {
				for k := range m {
					if !yield(k) {
						return
					}
				}
			}) {
				t.Logf("%6d  %s", m[k], k)
			}
		}
	}
	t.Logf("seeds %d..%d violations by kind: %v", start, start+seeds-1, kinds)
}

func TestReplayLongSession(t *testing.T) {
	spec := os.Getenv("CUSTODIAN_LONG_REPLAY")
	if spec == "" {
		t.Skip()
	}
	v, trail, _ := r20Run(t, 1, 0, r20Parse(spec), os.Getenv("CUSTODIAN_LONG_STRICT") != "")
	t.Logf("violation: %s\ntrail %v", v, trail)
}

func r20Parse(spec string) []r19Op {
	var script []r19Op
	for _, f := range strings.Fields(spec) {
		p := strings.Split(f, ":")
		o := r19Op{Op: p[0]}
		rest := p[1:]
		numeric := map[string]bool{"new": true, "scan": true, "cycle": true, "rt": true, "canon": true, "apply": true, "prune": true,
			"applylimit": true, "prunelimit": true, "reprobe": true, "organize": true, "iscan": true, "outage": true}
		if len(rest) > 0 && numeric[o.Op] {
			if n, err := strconv.Atoi(rest[len(rest)-1]); err == nil {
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

func TestACarriedMergedLengthIsCapped(t *testing.T) {
	uhd := func(sc *stash.Scene) { withRes(sc, 3840, 2160) }
	a0 := scene("20", "/data/keep/a0.mp4", 2<<30, withOshash("aaaaaaaaaaaaaaa0"), withDur(5990))
	a := scene("21", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaa1"), withDur(5990), uhd, withTitle("T"), func(sc *stash.Scene) { sc.Date = "2020-01-01" })
	b := scene("22", "/data/keep/b.mp4", 9<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(5880), uhd)
	b.Files[0].BitRate = 40_000_000
	f, c := newFakeStash(t, a0, a, b)
	l := newLedger(t)
	ctx := t.Context()
	s1 := "aaaaaaaaaaaaaaa0+aaaaaaaaaaaaaaa1"
	seedGroups(t, l, planned{s1, "", []stash.Scene{a0, a}})
	if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: "20", Source: "stash-box", Origin: "https://sb", Duration: 6000, LookupKey: "u", FetchedRun: 1}); err != nil {
		t.Fatal(err)
	}
	if k := planAll(t, l)[s1]; k != "21" {
		t.Fatalf("plan 1 kept %q", k)
	}
	if _, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	ageApplied(t, l)
	if _, err := Prune(ctx, c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	m1, _ := l.MergedLengths(ctx, []string{"21"})
	t.Logf("merged_length(21) after prune 1 = %v (cap 6000)", m1["21"])

	// second group: 21 and 22, an fss runtime of 5850 on both vouches 22
	f.mu.Lock()
	live := []stash.Scene{f.scenes["21"], f.scenes["22"]}
	f.mu.Unlock()
	s2 := "aaaaaaaaaaaaaaa1+bbbbbbbbbbbbbbbb"
	r2, _ := l.BeginRun(ctx, "full", "")
	_ = l.UpsertScenes(ctx, r2, live)
	_ = l.ReplaceGroups(ctx, r2, []ledger.Group{{Signature: s2, SceneIDs: []string{"21", "22"}, Verdict: ledger.VerdictCertain, Reason: "x"}})
	_ = l.FinishRun(ctx, r2, ledger.RunSummary{})
	// fss knows 21 only: its 5850 s vouches 22 and leaves with 21 at the merge
	if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: "21", Source: "fss", Origin: "cat", Duration: 5850, LookupKey: "T\x1f2020-01-01", FetchedRun: r2}); err != nil {
		t.Fatal(err)
	}
	if err := evidence.MarkScenes(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	cuts, _ := l.CutScenes(ctx, []string{"21", "22"})
	t.Logf("cuts %v", cuts)
	if k := planAll(t, l)[s2]; k != "22" {
		g, _, _ := l.GroupBySignature(ctx, s2)
		t.Fatalf("plan 2 kept %q: %+v", k, g.Steps)
	}
	if _, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	ageApplied(t, l)
	rep, err := Prune(ctx, c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range rep.Groups {
		t.Logf("prune 2 %s done=%v %q", g.Signature, g.Done, g.Reason)
	}
	m2, _ := l.MergedLengths(ctx, []string{"22"})
	if m2["22"] > 5850 {
		t.Errorf("merged_length(22) = %v: keeper 22 was vouched by a 5850 s runtime, but 21's carried 5990 s was recorded uncapped", m2["22"])
	}
	// A new copy arrives; with 21 merged away no runtime is on file for the group.
	x := scene("23", "/data/keep/x.mp4", 3<<30, withOshash("cccccccccccccccc"), withDur(5880))
	f.mu.Lock()
	k := f.scenes["22"]
	f.scenes["23"] = x
	f.mu.Unlock()
	s3 := "bbbbbbbbbbbbbbbb+cccccccccccccccc"
	r3, _ := l.BeginRun(ctx, "full", "")
	_ = l.UpsertScenes(ctx, r3, []stash.Scene{k, x})
	_ = l.ReplaceGroups(ctx, r3, []ledger.Group{{Signature: s3, SceneIDs: []string{"22", "23"}, Verdict: ledger.VerdictCertain, Reason: "x"}})
	_ = l.FinishRun(ctx, r3, ledger.RunSummary{})
	k3 := planAll(t, l)[s3]
	if err := l.MarkComplete(ctx, "22", "whole", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	k4 := planAll(t, l)[s3]
	g, _, _ := l.GroupBySignature(ctx, s3)
	if k3 == "" && k4 == "" {
		t.Errorf("{22,23} has no keeper before or after `groups complete 22`; plan says %q", g.Steps[0].Detail)
	}
}

func TestUndoBringsAHandMergedLosersFileOutOfQuarantine(t *testing.T) {
	script := r20Parse("new:1:99:60500 new:8:96:60000 new:10:126:60100 cycle:15 reprobe:f8:1150 handmerge:8:10")
	if v, trail, _ := r20Run(t, 1, 0, script, false); v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
}

func TestMultifilePruneTakesOnlyItsOwnFiles(t *testing.T) {
	for _, spec := range []string{
		"new:5:90:1014950 new:15:82:1015050 dupfile:15:g87 cycle:23 handmerge:5:15 cleanq:g87",
		"new:1:13:1014950 new:2:76:58800 new:3:111:1014650 dupfile:1:g10 dupfile:2:g17 new:4:99:1014950 new:5:45:61500 new:6:74:1014400 dupfile:4:g45 dupfile:6:g49 cycle:30 undo:000000000000a039 handmerge:6:4 cleanq:g45",
		"new:6:62:60100 new:20:13:59900 dupfile:6:g157 dupfile:20:g182 cycle:21 handmerge:20:6 cleanq:g157",
	} {
		if v, trail, _ := r20Run(t, 1, 0, r20Parse(spec), false); v != "" {
			t.Errorf("%s\ntrail %v", v, trail)
		}
	}
}

func TestUndoReleasesAGroupWhoseKeeperIsGone(t *testing.T) {
	for _, spec := range []string{
		"new:1:8:59600 new:2:31:1015050 new:3:32:1014950 new:4:102:1015400 scan:31 confirm:000000000000a016+000000000000a01d cycle:11 new:6:106:1014800 handmerge:4:6",
		"new:1:8:59600 new:2:31:1015050 new:3:32:1014950 new:4:102:1015400 scan:31 confirm:000000000000a016+000000000000a01d cycle:11 rm:4",
	} {
		if v, trail, _ := r20Run(t, 1, 0, r20Parse(spec), false); v != "" {
			t.Errorf("%s\ntrail %v", v, trail)
		}
	}
}
