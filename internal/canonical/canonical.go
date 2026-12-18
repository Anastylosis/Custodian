// Package canonical fetches a scene's true runtime from an authority
// outside the local library — a stash-box or an FSS catalogue — and stores
// it as a ledger.Canonical row for evidence.Rejudge to classify against
// (REBUILD.md §4.2's canonical_duration generator).
package canonical

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Source looks up canonical durations for a batch of scenes. A scene it
// cannot place a canonical for is simply absent from the result — that is
// not an error.
//
// Every row Lookup returns must be filed under Identity's (source, origin)
// and carry the LookupKey the ledger verifies for that source — a row
// without one is refused by the ledger, and one under another identity
// would escape the clean-up Fetch does for scenes that stopped matching.
type Source interface {
	Name() string
	Identity() (source, origin string)
	Lookup(ctx context.Context, scenes []ledger.SceneRef) ([]ledger.Canonical, error)
}

// ambiguityCounter is implemented by a Source that can tell "no candidate"
// apart from "found more than one and could not pick, skipped" — FSSSource
// is the one source where that distinction exists. Fetch reads it through
// this optional interface rather than widening Source, since every other
// source has no such state to report.
type ambiguityCounter interface {
	Ambiguous() int
}

// Options configures Fetch.
type Options struct {
	// Verdicts selects which live groups' scenes need a canonical. Empty
	// defaults to []string{ledger.VerdictConflicted}.
	Verdicts []string
	// Limit caps how many scenes are looked up (0 = no limit).
	Limit int
	// Refresh looks up scenes that already carry a good canonical row too,
	// and replaces it — or removes it, if the source no longer matches the
	// scene. Without it a scene is asked about again only when a row of its
	// has stopped describing it (its stash_id or title changed, or the row
	// predates lookup keys), so a runtime or release date the source has
	// since corrected goes unnoticed.
	Refresh bool
	// Complete: sources is the whole configured set, so leftover untrusted rows may be retired.
	Complete bool
}

// SourceReport is one source's tally from a Fetch run.
type SourceReport struct {
	Source    string
	LookedUp  int
	Matched   int
	Unmatched int
	Ambiguous int
	// Removed counts the rows dropped because the source, asked again, no
	// longer matched the scene they were filed under.
	Removed int
}

// Report is what Fetch found, one entry per source it ran.
type Report struct {
	Sources []SourceReport
	// Retired counts untrusted rows under a source no longer configured.
	Retired int
}

// Summary is the one-line form recorded as the canon run's notes.
func (r Report) Summary() string {
	if len(r.Sources) == 0 {
		return "nothing needed a canonical duration"
	}
	parts := make([]string, len(r.Sources))
	for i, s := range r.Sources {
		parts[i] = fmt.Sprintf("%s: matched %d/%d", s.Source, s.Matched, s.LookedUp)
	}
	return strings.Join(parts, "; ")
}

// String renders the report as the plain text `custodian canon` prints.
func (r Report) String() string {
	var b strings.Builder
	if len(r.Sources) == 0 {
		b.WriteString("canon: nothing needed a canonical duration\n")
		return b.String()
	}
	b.WriteString("canon\n")
	for _, s := range r.Sources {
		fmt.Fprintf(&b, "  %-12s looked up %d, matched %d, unmatched %d, ambiguous %d, removed %d\n",
			s.Source+":", s.LookedUp, s.Matched, s.Unmatched, s.Ambiguous, s.Removed)
	}
	if r.Retired > 0 {
		fmt.Fprintf(&b, "  retired %d answer(s) no configured source vouches for any more\n", r.Retired)
	}
	return b.String()
}

// Fetch finds the scenes needing a canonical (belonging to a live group
// with one of opts.Verdicts, default `conflicted`, and carrying no canonical
// row the ledger will still read back, or belonging to any group open to
// judgement and carrying a row it will not), asks every source for them,
// stores what each source found, and removes that source's earlier row for a
// scene it no longer matches. Sources run in order; a scene already matched by an
// earlier source is still offered to later ones, since a stash-box match
// and an FSS match are different rows (source, origin) and
// evidence.Rejudge is what decides whether they agree.
func Fetch(ctx context.Context, l *ledger.Ledger, sources []Source, opts Options) (Report, error) {
	verdicts := opts.Verdicts
	if len(verdicts) == 0 {
		verdicts = []string{ledger.VerdictConflicted}
	}

	seen := map[string]bool{}
	var sceneIDs []string
	for _, v := range verdicts {
		scenesFor := l.ScenesNeedingCanonical
		if opts.Refresh {
			scenesFor = l.ScenesInLiveGroups
		}
		ids, err := scenesFor(ctx, v)
		if err != nil {
			return Report{}, fmt.Errorf("canonical: %w", err)
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				sceneIDs = append(sceneIDs, id)
			}
		}
	}
	if !opts.Refresh {
		ids, err := l.ScenesHoldingUntrustedCanonical(ctx)
		if err != nil {
			return Report{}, fmt.Errorf("canonical: %w", err)
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				sceneIDs = append(sceneIDs, id)
			}
		}
	}
	if opts.Limit > 0 && len(sceneIDs) > opts.Limit {
		sceneIDs = sceneIDs[:opts.Limit]
	}

	var rep Report
	if len(sceneIDs) == 0 || len(sources) == 0 {
		return rep, nil
	}

	scenes, err := l.SceneRefs(ctx, sceneIDs)
	if err != nil {
		return Report{}, fmt.Errorf("canonical: %w", err)
	}

	runID, err := l.BeginRun(ctx, "canon", "")
	if err != nil {
		return Report{}, fmt.Errorf("canonical: beginning run: %w", err)
	}

	for _, src := range sources {
		canons, err := src.Lookup(ctx, scenes)
		unasked := map[string]bool{}
		var sg *ScenesGone
		if errors.As(err, &sg) {
			for _, id := range sg.IDs {
				unasked[id] = true
			}
			err = nil
		}
		if err != nil {
			// What came back before the failure is still an answer: kept, so
			// the next run starts past it. Nothing is cleared — not every
			// scene was answered.
			for _, c := range canons {
				c.FetchedRun = runID
				if perr := l.PutCanonical(ctx, c); perr != nil {
					return rep, fmt.Errorf("canonical: %w", perr)
				}
			}
			return rep, fmt.Errorf("canonical: %s (%d answers kept): %w", src.Name(), len(canons), err)
		}

		sr := SourceReport{Source: src.Name(), LookedUp: len(scenes) - len(unasked), Matched: len(canons)}
		if ac, ok := src.(ambiguityCounter); ok {
			sr.Ambiguous = ac.Ambiguous()
		}
		sr.Unmatched = sr.LookedUp - sr.Matched - sr.Ambiguous
		if sr.Unmatched < 0 {
			sr.Unmatched = 0
		}

		matched := make(map[string]bool, len(canons))
		for _, c := range canons {
			c.FetchedRun = runID
			if err := l.PutCanonical(ctx, c); err != nil {
				return rep, fmt.Errorf("canonical: %w", err)
			}
			matched[c.SceneID] = true
		}

		// The source answered for every scene it was offered, so no match
		// is an answer: whatever it said about such a scene before — for a
		// stash_id since corrected, a title since changed, an entry since
		// withdrawn — it does not say now. Left in place, a stale row keeps
		// its scene on every later run's list and is never replaced.
		var unmatched []string
		for _, sc := range scenes {
			if !matched[sc.ID] && !unasked[sc.ID] {
				unmatched = append(unmatched, sc.ID)
			}
		}
		source, origin := src.Identity()
		sr.Removed, err = l.DeleteCanonicals(ctx, source, origin, unmatched)
		if err != nil {
			return rep, fmt.Errorf("canonical: %w", err)
		}
		rep.Sources = append(rep.Sources, sr)
	}

	if opts.Complete {
		var kinds []string
		for _, src := range sources {
			kind, _ := src.Identity()
			kinds = append(kinds, kind)
		}
		rep.Retired, err = l.DeleteUntrustedCanonicals(ctx, sceneIDs, kinds)
		if err != nil {
			return rep, fmt.Errorf("canonical: %w", err)
		}
	}

	if err := l.FinishRun(ctx, runID, ledger.RunSummary{Notes: rep.Summary()}); err != nil {
		return rep, fmt.Errorf("canonical: finishing run: %w", err)
	}
	return rep, nil
}
