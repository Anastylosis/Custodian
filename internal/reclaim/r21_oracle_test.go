package reclaim

import (
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// r21: the spec's oracle, scoped to the group. A copy is judged against the
// usable runtimes of its group's scenes and against the group's other copies
// (primary files of member scenes in Stash) plus what the oracle itself saw
// prune merge into a member, capped at the group's longest runtime.

var r21Q2 = "/data/_q2"

func inAnyQ(p string) bool { return insideDir(p, DefaultQuarantineDir) || insideDir(p, r21Q2) }

func (w *r19World) qd() string {
	if w.qdir == "" {
		return DefaultQuarantineDir
	}
	return w.qdir
}

type r21State struct {
	carried   map[string]float64  // scene -> longest copy prune merged into it
	qGroup    map[string][]string // file -> groups that quarantined it
	prevFile  map[string]string   // file -> scene, before the op
	prevScene map[string]bool
	prevQuar  map[string]bool
	outage    []stash.Scene
	renamed   map[string]string          // old file id -> new (Stash re-created it)
	was       map[string]map[string]bool // file -> every scene it has been on
	verdict   map[string]string          // signature -> verdict before the op
	handQ     map[string][]float64       // signature -> lengths of its quarantined losers deleted by hand (W1)
	isPrim    map[string]bool            // file is its scene's primary (last snapshot)
	inQ       map[string]bool            // file is in a quarantine dir (last snapshot)
}

func (w *r19World) st() *r21State {
	if w.r21 == nil {
		w.r21 = &r21State{carried: map[string]float64{}, qGroup: map[string][]string{}, prevFile: map[string]string{},
			prevScene: map[string]bool{}, prevQuar: map[string]bool{}, renamed: map[string]string{}, was: map[string]map[string]bool{}}
	}
	return w.r21
}

func (w *r19World) oracle(o r19Op) {
	if os.Getenv("CUSTODIAN_OLD_ORACLE") != "" {
		w.checkGone(o)
		return
	}
	w.r21Observe(o)
}

func (w *r19World) endChecks() {
	if os.Getenv("CUSTODIAN_OLD_ORACLE") != "" {
		w.checkQuarantined()
		if len(w.viol) == 0 {
			w.liveness()
		}
		if len(w.viol) == 0 {
			w.checkSubs()
		}
		return
	}
	w.r21Quarantined()
	if len(w.viol) == 0 {
		w.r21Liveness()
	}
	if len(w.viol) == 0 {
		w.checkSubs()
	}
}

func (w *r19World) snapshot() (fileScene map[string]string, scenes, quar, live map[string]bool, primary map[string]string) {
	fileScene, scenes, quar, live, primary = map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]string{}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	for id, sc := range w.f.scenes {
		scenes[id] = true
		for i, fl := range sc.Files {
			fileScene[fl.ID] = id
			if i == 0 {
				primary[id] = fl.ID
			}
			if inAnyQ(fl.Path) {
				quar[fl.ID] = true
			} else {
				live[fl.ID] = true
			}
		}
	}
	st := w.st()
	st.isPrim, st.inQ = map[string]bool{}, quar
	for _, fid := range primary {
		st.isPrim[fid] = true
	}
	return
}

func (w *r19World) groupsWith(scene string, gone bool, verdicts ...string) []ledger.Group {
	gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{IncludeGone: gone})
	var out []ledger.Group
	for _, g := range gs {
		if slices.Contains(g.SceneIDs, scene) && (len(verdicts) == 0 || slices.Contains(verdicts, g.Verdict)) {
			out = append(out, g)
		}
	}
	return out
}

func (w *r19World) groupBySig(sig string) (ledger.Group, bool) {
	gs, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{IncludeGone: true})
	for _, g := range gs {
		if g.Signature == sig {
			return g, true
		}
	}
	return ledger.Group{}, false
}

// rts are the group's usable runtimes on file.
func (w *r19World) rts(g ledger.Group) []float64 {
	cs, _ := w.l.Canonicals(w.ctx(), g.SceneIDs)
	var out []float64
	for _, id := range g.SceneIDs {
		for _, c := range cs[id] {
			if c.Duration > 0 {
				out = append(out, c.Duration)
			}
		}
	}
	return out
}

func capAt(d float64, rts []float64) float64 {
	if len(rts) > 0 {
		return math.Min(d, slices.Max(rts))
	}
	return d
}

// others: every copy in g but self — primary files of member scenes in Stash
// (or, for a one-scene multifile group, all its files) and what was merged in.
func (w *r19World) others(g ledger.Group, self string, fileScene map[string]string, primary map[string]string) []float64 {
	var ds []float64
	multi := len(g.SceneIDs) == 1
	for _, id := range g.SceneIDs {
		ds = append(ds, w.st().carried[id])
		if multi {
			for fid, s := range fileScene {
				if s == id && fid != self && w.copies[fid] != nil {
					ds = append(ds, w.eff(w.copies[fid]))
				}
			}
			continue
		}
		if fid, ok := primary[id]; ok && fid != self && w.copies[fid] != nil {
			ds = append(ds, w.eff(w.copies[fid]))
		}
	}
	return ds
}

func (w *r19World) wholeIn(cp *r19Copy, d float64, g ledger.Group, fileScene, primary map[string]string) bool {
	return d > 0 && keeper.Whole(d, w.rts(g), w.complTwin(cp.file), w.others(g, cp.file, fileScene, primary))
}

// liveWholeIn lists the member scenes holding a live file whole in g (any
// file: a merged keeper carries its losers' files until multifile settles it).
func (w *r19World) liveWholeIn(g ledger.Group, fileScene, primary map[string]string, live map[string]bool) []string {
	return w.liveWholeOf(g, fileScene, primary, live, false)
}

// liveWholeOf with primaryOnly: the copies the group itself could keep.
func (w *r19World) liveWholeOf(g ledger.Group, fileScene, primary map[string]string, live map[string]bool, primaryOnly bool) []string {
	var out []string
	for _, id := range g.SceneIDs {
		for fid, s := range fileScene {
			if s != id || !live[fid] || w.copies[fid] == nil || (primaryOnly && primary[id] != fid) {
				continue
			}
			if w.wholeIn(w.copies[fid], w.eff(w.copies[fid]), g, fileScene, primary) {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

func (w *r19World) candidates(fid, scene string) []ledger.Group {
	var out []ledger.Group
	for _, sig := range w.st().qGroup[fid] {
		if g, ok := w.groupBySig(sig); ok {
			out = append(out, g)
		}
	}
	if scene != "" {
		for _, g := range w.groupsWith(scene, true, ledger.VerdictReclaimed, ledger.VerdictQuarantined) {
			if !slices.ContainsFunc(out, func(x ledger.Group) bool { return x.Signature == g.Signature }) {
				out = append(out, g)
			}
		}
	}
	return out
}

var r21PruneOps = map[string]bool{"prune": true, "prunelimit": true, "settle-prune": true}
var r21HandOps = map[string]bool{"handdel": true, "cleanq": true, "rm": true, "handmerge": true, "renew": true, "outage": true}

//nolint:gocyclo // one case per operation
func (w *r19World) r21Observe(o r19Op) {
	st := w.st()
	fileScene, scenes, quar, live, _ := w.snapshot()
	// files newly in quarantine: remember the groups that hold them
	for fid := range quar {
		if st.prevQuar[fid] {
			continue
		}
		sc := fileScene[fid]
		var sigs []string
		for _, g := range w.groupsWith(sc, false) {
			if g.Verdict == ledger.VerdictQuarantined || (g.Keeper != "" && g.Keeper != sc) || len(g.SceneIDs) == 1 {
				sigs = append(sigs, g.Signature)
			}
		}
		if len(sigs) > 0 {
			st.qGroup[fid] = sigs
		}
	}
	// scenes prune merged away: what they carried goes to the keeper
	if r21PruneOps[o.Op] {
		for s := range st.prevScene {
			if scenes[s] {
				continue
			}
			for _, g := range w.groupsWith(s, true, ledger.VerdictReclaimed, ledger.VerdictQuarantined) {
				if g.Keeper != "" && g.Keeper != s && scenes[g.Keeper] {
					d := capAt(st.carried[s], w.rts(g))
					st.carried[g.Keeper] = math.Max(st.carried[g.Keeper], d)
					break
				}
			}
		}
	}
	// W1: a quarantined loser deleted by hand still holds the keeper once its
	// group leaves quarantine (pruned or released).
	if st.handQ == nil {
		st.handQ = map[string][]float64{}
	}
	for fid := range st.prevFile {
		if _, ok := fileScene[fid]; !ok && w.handDel[fid] && st.prevQuar[fid] && w.copies[fid] != nil {
			for _, sig := range st.qGroup[fid] {
				st.handQ[sig] = append(st.handQ[sig], w.eff(w.copies[fid]))
			}
		}
	}
	for sig, ds := range st.handQ {
		g, ok := w.groupBySig(sig)
		if !ok || g.Verdict == ledger.VerdictQuarantined {
			continue
		}
		if g.Keeper != "" && len(g.SceneIDs) > 1 && scenes[g.Keeper] {
			for _, d := range ds {
				st.carried[g.Keeper] = math.Max(st.carried[g.Keeper], capAt(d, w.rts(g)))
			}
		}
		delete(st.handQ, sig)
	}
	var gone []string
	for fid := range st.prevFile {
		if _, ok := fileScene[fid]; !ok && !w.handDel[fid] && w.copies[fid] != nil {
			gone = append(gone, fid)
		}
	}
	sort.Strings(gone)
	// a deleted copy lives on as its keeper's merged length
	for _, fid := range gone {
		cp := w.copies[fid]
		var by []ledger.Group
		for _, sig := range st.qGroup[fid] {
			if g, ok := w.groupBySig(sig); ok {
				by = append(by, g)
			}
		}
		if len(st.qGroup[fid]) == 0 {
			by = w.candidates(fid, st.prevFile[fid])
		}
		for _, g := range by {
			k := g.Keeper // a multifile twin is the survivor's own bytes: nothing merged
			if len(g.SceneIDs) > 1 && k != "" && scenes[k] {
				st.carried[k] = math.Max(st.carried[k], capAt(w.eff(cp), w.rts(g)))
			}
		}
	}
	for _, fid := range gone {
		if w.judged[fid] {
			continue
		}
		w.judged[fid] = true
		cp := w.copies[fid]
		cands := w.candidates(fid, st.prevFile[fid])
		if len(cands) == 0 {
			w.viol = append(w.viol, fmt.Sprintf("DELETED-NOGROUP copy %s (%.0f) by %s: %s", fid, cp.dur, o, w.desc(cp.content, live)))
			continue
		}
		// judged by the group that deleted it: the one this op reclaimed
		var by []ledger.Group
		for _, g := range cands {
			if g.Verdict == ledger.VerdictReclaimed && st.verdict[g.Signature] != ledger.VerdictReclaimed {
				by = append(by, g)
			}
		}
		if len(by) == 0 || os.Getenv("CUSTODIAN_R21_ANYGROUP") != "" {
			by = cands
		}
		if os.Getenv("CUSTODIAN_R21_EXPLAIN") != "" {
			for _, g := range by {
				sc := w.scopeOf([]ledger.Group{g})
				w.t.Logf("EXPLAIN %s %s (%.0f compl=%v) by %s group %s %v keeper %s: scope rts %v others %v whole=%v liveWhole=%v", o, fid, w.eff(cp), w.compl[fid], g.Verdict, g.Signature, g.SceneIDs, g.Keeper,
					sc.rts, w.othersAll(sc, fid, fileScene), w.wholeAll(cp, w.eff(cp), sc, fileScene), w.liveWholeAll(sc, fileScene, live))
			}
		}
		if why := w.strandedIn(cp, by, fileScene, live); why != "" {
			w.viol = append(w.viol, fmt.Sprintf("DELETED whole copy %s (%.0f) by %s; no live whole copy in its group: %s | %s", fid, cp.dur, o, why, w.desc(cp.content, live)))
		}
	}
	// hand removals drop what the scene carried (only prune carries lengths)
	if r21HandOps[o.Op] {
		for s := range st.prevScene {
			if !scenes[s] {
				delete(st.carried, s)
			}
		}
	}
	for fid, sc := range fileScene {
		if st.was[fid] == nil {
			st.was[fid] = map[string]bool{}
		}
		st.was[fid][sc] = true
	}
	st.prevFile, st.prevScene, st.prevQuar = fileScene, scenes, quar
	st.verdict = map[string]string{}
	all, _ := w.l.Groups(w.ctx(), ledger.GroupFilter{IncludeGone: true})
	for _, g := range all {
		st.verdict[g.Signature] = g.Verdict
	}
}

// complTwin: a complete mark goes by content (oshash), so a same-bytes twin
// shares it.
func (w *r19World) complTwin(fid string) bool {
	if w.compl[fid] {
		return true
	}
	cp := w.copies[fid]
	if cp == nil {
		return false
	}
	for id, o := range w.copies {
		if w.compl[id] && (o.twin == fid || (cp.twin != "" && (cp.twin == id || o.twin == cp.twin))) {
			return true
		}
	}
	return false
}

// doctorNames: a file custodian never moved (re-created by Stash, put there by
// hand) that doctor's quarantine gap lists has its way out named.
func (w *r19World) doctorNames(fid string) bool {
	var moved int
	if err := w.l.DB().QueryRow(`SELECT COUNT(*) FROM mutation_log WHERE kind = 'move' AND target = ?`, "file "+fid).Scan(&moved); err != nil {
		w.fail("moved: " + err.Error())
	}
	if moved > 0 {
		return false
	}
	gap, err := w.l.QuarantineGap(w.ctx(), w.qd())
	if err != nil {
		w.fail("quarantine gap: " + err.Error())
	}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	for _, sc := range w.f.scenes {
		for _, f := range sc.Files {
			if f.ID == fid {
				return slices.Contains(gap.Paths, f.Path)
			}
		}
	}
	return false
}

// r21Quarantined: no whole copy left in quarantine with no live whole copy in
// its group. Every hit is reported.
func (w *r19World) r21Quarantined() {
	fileScene, _, quar, live, _ := w.snapshot()
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range quar {
			if !yield(id) {
				return
			}
		}
	})
	for _, fid := range ids {
		cp := w.copies[fid]
		if cp == nil {
			continue
		}
		cands := w.candidates(fid, fileScene[fid])
		for _, g := range w.groupsWith(fileScene[fid], false) {
			if !slices.ContainsFunc(cands, func(x ledger.Group) bool { return x.Signature == g.Signature }) {
				cands = append(cands, g)
			}
		}
		if len(cands) == 0 {
			if w.r21VsCopies(cp) && !w.liveWhole(cp.content, live, false) && !w.doctorNames(fid) {
				w.viol = append(w.viol, fmt.Sprintf("QUARANTINED-NOGROUP whole copy %s (%.0f): %s", fid, cp.dur, w.desc(cp.content, live)))
			}
			continue
		}
		if why := w.strandedIn(cp, cands, fileScene, live); why != "" && !w.doctorNames(fid) {
			kind := "QUARANTINED"
			if cp.twin != "" {
				kind = "QUARANTINEDTWIN"
			}
			_, scenes, _, _, _ := w.snapshot()
			for _, g := range cands {
				if g.Verdict == ledger.VerdictQuarantined && g.Keeper != "" && !scenes[g.Keeper] {
					kind += "-KEEPERGONE"
					break
				}
			}
			w.viol = append(w.viol, fmt.Sprintf("%s whole copy %s (%.0f) on scene %s after settle, no live whole copy in its group: %s | %s",
				kind, fid, cp.dur, fileScene[fid], why, w.desc(cp.content, live)))
		}
	}
}

func (w *r19World) r21Liveness() {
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
	fileScene, _, _, live, primary := w.snapshot()
	for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		gs, _ := w.l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		for _, g := range gs {
			if g.Keeper != "" || len(g.SceneIDs) < 2 {
				continue
			}
			lw := w.liveWholeOf(g, fileScene, primary, live, true)
			if len(lw) == 0 {
				continue
			}
			detail := ""
			for _, s := range g.Steps {
				if s.Outcome == "no keeper" {
					detail = s.Detail
				}
			}
			if strings.Contains(detail, "which decides them") {
				continue
			}
			kind := "NOKEEPER"
			if strings.Contains(detail, "every complete copy") {
				kind = "NOKEEPERPARTIAL"
			}
			prt, pcomp, pmerged, _ := w.l.Wholeness(ctx, g.SceneIDs)
			pf, _ := w.l.PrimaryFiles(ctx, g.SceneIDs)
			var pd, od []string
			for _, id := range g.SceneIDs {
				pd = append(pd, fmt.Sprintf("%s=%s:%.0f", id, pf[id].Path, pf[id].Duration))
				if fid := primary[id]; fid != "" && w.copies[fid] != nil {
					od = append(od, fmt.Sprintf("%s=%s:%.0f", id, fid, w.eff(w.copies[fid])))
				}
			}
			w.viol = append(w.viol, fmt.Sprintf(kind+" %s %s %v: whole live copies %v (runtimes %v); plan says %q | product rts %v complete %v merged %v files %v | oracle carried %v files %v compl %v",
				v, g.Signature, g.SceneIDs, lw, w.rts(g), r19Norm.ReplaceAllString(detail, "#"), prt, pcomp, pmerged, pd, w.st().carried, od, w.compl))
			if os.Getenv("CUSTODIAN_R21_DUMP") != "" {
				rows, _ := w.l.DB().Query(`SELECT scene_id, source, origin, accuser, canon, detail FROM cut_suspect`)
				for rows.Next() {
					var a, b, c, d2, f string
					var e float64
					_ = rows.Scan(&a, &b, &c, &d2, &e, &f)
					w.t.Logf("CUT %s %s %s accuser=%s canon=%.0f %s", a, b, c, d2, e, f)
				}
				_ = rows.Close()
				all, _ := w.l.Groups(ctx, ledger.GroupFilter{})
				for _, x := range all {
					w.t.Logf("GROUP %s %v %s keeper=%s steps=%v", x.Signature, x.SceneIDs, x.Verdict, x.Keeper, x.Steps)
				}
				w.dump("end")
			}
		}
	}
}

// r21VsCopies: what an operator checking a file before `groups complete`
// sees — not short of any other copy in the scene's live groups.
func (w *r19World) r21VsCopies(cp *r19Copy) bool {
	d := w.eff(cp)
	if d <= 0 {
		return false
	}
	fileScene, _, _, _, primary := w.snapshot()
	gs := w.groupsWith(fileScene[cp.file], false, ledger.VerdictCertain, ledger.VerdictPartial, ledger.VerdictProbable,
		ledger.VerdictConflicted, ledger.VerdictQuarantined)
	if len(gs) == 0 {
		return w.wholeVsCopies(cp)
	}
	for _, g := range gs {
		if !keeper.Whole(d, nil, false, w.others(g, cp.file, fileScene, primary)) {
			return false
		}
	}
	return true
}

// ---- Stash behaviour the generators lacked ----

// outage: a share drops and Stash's clean removes every scene under it (half
// the library, by parity of the scene's position); files stay on disk.
func (w *r19World) doOutage(o r19Op) {
	st := w.st()
	if len(st.outage) > 0 {
		return
	}
	ids := w.scenesWhere(func(sc stash.Scene) bool { return len(sc.Files) > 0 })
	w.f.mu.Lock()
	for i, id := range ids {
		if i%2 != o.N%2 {
			continue
		}
		sc := w.f.scenes[id]
		st.outage = append(st.outage, sc)
		delete(w.f.scenes, id)
		for _, fl := range sc.Files {
			w.handDel[fl.ID] = true // out of custodian's hands
		}
	}
	w.f.mu.Unlock()
	w.counts["outage"]++
}

// back: the share returns and a scan re-creates each scene under a new id,
// its files under new ids, with no metadata and no tags.
func (w *r19World) doBack() {
	st := w.st()
	if len(st.outage) == 0 {
		return
	}
	w.f.mu.Lock()
	for _, sc := range st.outage {
		nid := sc.ID + "n"
		for w.used(nid) {
			nid += "n"
		}
		c := w.content[sc.ID]
		ns := stash.Scene{ID: nid}
		for _, fl := range sc.Files {
			nf := fl
			nf.ID = fl.ID + "n"
			nf.Fingerprints = slices.Clone(fl.Fingerprints)
			ns.Files = append(ns.Files, nf)
			st.renamed[fl.ID] = nf.ID
		}
		w.f.scenes[nid] = ns
		w.content[nid] = c
		for _, fl := range sc.Files {
			old := w.copies[fl.ID]
			if old == nil {
				continue
			}
			nc := *old
			nc.file, nc.scene = fl.ID+"n", nid
			if nc.twin != "" {
				if r, ok := st.renamed[nc.twin]; ok {
					nc.twin = r
				}
			}
			w.copies[nc.file] = &nc
		}
	}
	st.outage = nil
	w.f.mu.Unlock()
	w.counts["back"]++
}

// renew: Stash re-creates one scene under a new id (scene deleted, file
// kept, rescanned): same file ids, no metadata, no tags.
func (w *r19World) doRenew(o r19Op) {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	sc, ok := w.f.scenes[o.A]
	if !ok {
		return
	}
	nid := o.A + "r"
	for w.used(nid) {
		nid += "r"
	}
	ns := stash.Scene{ID: nid, Files: slices.Clone(sc.Files)}
	delete(w.f.scenes, o.A)
	w.f.scenes[nid] = ns
	w.content[nid] = w.content[o.A]
	for _, fl := range sc.Files {
		if cp := w.copies[fl.ID]; cp != nil {
			cp.scene = nid
		}
		delete(w.compl, fl.ID)
	}
	w.counts["renew"]++
}

func (w *r19World) used(id string) bool {
	_, a := w.content[id]
	_, b := w.f.scenes[id]
	return a || b
}

// completeIfWholeIn: the operator follows a no-keeper message for g and marks
// a scene complete when its file is not short of any other copy in g.
func (w *r19World) completeIfWholeIn(sceneID string, g ledger.Group) {
	if os.Getenv("CUSTODIAN_OLD_ORACLE") != "" {
		w.completeIfWhole(sceneID)
		return
	}
	fid := w.primaryOf(sceneID)
	cp := w.copies[fid]
	if cp == nil || w.complTwin(fid) || w.eff(cp) <= 0 {
		return
	}
	fileScene, _, _, _, primary := w.snapshot()
	if keeper.Whole(w.eff(cp), nil, false, w.others(g, fid, fileScene, primary)) {
		w.exec(r19Op{Op: "complete", A: sceneID})
	}
}

// r21Scope is the scenes of the groups a copy belongs to, their usable
// runtimes, and (through othersAll) every file on them plus what was merged.
type r21Scope struct {
	scenes []string
	rts    []float64
}

func (w *r19World) scopeOf(gs []ledger.Group) r21Scope {
	var sc r21Scope
	for _, g := range gs {
		for _, id := range g.SceneIDs {
			if !slices.Contains(sc.scenes, id) {
				sc.scenes = append(sc.scenes, id)
			}
		}
	}
	sort.Strings(sc.scenes)
	sc.rts = w.rts(ledger.Group{SceneIDs: sc.scenes})
	return sc
}

func (w *r19World) othersAll(sc r21Scope, self string, fileScene map[string]string) []float64 {
	var ds []float64
	for _, id := range sc.scenes {
		ds = append(ds, w.st().carried[id])
	}
	for fid := range fileScene {
		// a live extra file is the multifile group's to judge; one in quarantine is a copy at stake
		if fid != self && (w.st().isPrim[fid] || w.st().inQ[fid]) && w.inScope(fid, sc, fileScene) && w.copies[fid] != nil {
			ds = append(ds, w.eff(w.copies[fid]))
		}
	}
	return ds
}

func (w *r19World) wholeAll(cp *r19Copy, d float64, sc r21Scope, fileScene map[string]string) bool {
	return d > 0 && keeper.Whole(d, sc.rts, w.complTwin(cp.file), w.othersAll(sc, cp.file, fileScene))
}

func (w *r19World) liveWholeAll(sc r21Scope, fileScene map[string]string, live map[string]bool) []string {
	var out []string
	for fid, s := range fileScene {
		_ = s
		if live[fid] && w.inScope(fid, sc, fileScene) && w.copies[fid] != nil && w.wholeAll(w.copies[fid], w.eff(w.copies[fid]), sc, fileScene) {
			out = append(out, fid)
		}
	}
	return out
}

// inScope: the file is on, or was once on, one of the scope's scenes.
func (w *r19World) inScope(fid string, sc r21Scope, fileScene map[string]string) bool {
	if slices.Contains(sc.scenes, fileScene[fid]) {
		return true
	}
	for old := range w.st().was[fid] {
		if slices.Contains(sc.scenes, old) {
			return true
		}
	}
	return false
}

// strandedIn: cp is whole in, and no live copy is whole in, every one of its
// groups (each judged on its own runtimes and copies).
func (w *r19World) strandedIn(cp *r19Copy, cands []ledger.Group, fileScene map[string]string, live map[string]bool) string {
	var why []string
	for _, g := range cands {
		sc := w.scopeOf([]ledger.Group{g})
		if !w.wholeAll(cp, w.eff(cp), sc, fileScene) || len(w.liveWholeAll(sc, fileScene, live)) > 0 {
			return ""
		}
		why = append(why, fmt.Sprintf("%v runtimes %v others %v", sc.scenes, sc.rts, w.othersAll(sc, cp.file, fileScene)))
	}
	return strings.Join(why, "; ")
}
