package audit

import (
	"cmp"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// maxLengths is how many of the submitted lengths are kept.
const maxLengths = 8

// EntryOf is what a stash-box's answers about a scene say of the entry the
// scene is linked to.
func EntryOf(sceneID, endpoint, entryID string, answers []stash.ScrapedScene) ledger.Entry {
	e := ledger.Entry{SceneID: sceneID, Endpoint: endpoint, EntryID: entryID}
	i := slices.IndexFunc(answers, func(a stash.ScrapedScene) bool { return a.RemoteSiteID == entryID })
	if i < 0 {
		if len(answers) > 0 {
			e.Title = cmp.Or(answers[0].Title, answers[0].RemoteSiteID)
		}
		return e
	}
	a := answers[i]
	e.Found, e.Title, e.Date, e.Duration = true, a.Title, a.Date, float64(a.Duration)
	if st := a.Studio; st != nil {
		e.StudioID, e.Studio = st.RemoteSiteID, st.Name
		if st.Parent != nil {
			e.ParentID, e.Parent = st.Parent.RemoteSiteID, st.Parent.Name
		}
	}
	for _, p := range a.Performers {
		out := ledger.EntryPerson{ID: p.RemoteSiteID, Name: p.Name, Gender: p.Gender, LocalID: p.StoredID}
		for _, al := range strings.Split(p.Aliases, ",") {
			if al = strings.TrimSpace(al); al != "" {
				out.Aliases = append(out.Aliases, al)
			}
		}
		e.Performers = append(e.Performers, out)
	}
	e.Lengths = lengths(a.Fingerprints)
	return e
}

// lengths adds up the submissions of each length. A copy has a fingerprint of
// each kind, so only the kind with the most submissions counts.
func lengths(fps []stash.ScrapedFingerprint) []ledger.EntryLength {
	by, total := map[string]map[int]int{}, map[string]int{}
	for _, f := range fps {
		if f.Duration <= 0 {
			continue
		}
		if by[f.Algorithm] == nil {
			by[f.Algorithm] = map[int]int{}
		}
		n := max(f.Submissions, 1)
		by[f.Algorithm][f.Duration] += n
		total[f.Algorithm] += n
	}
	kind := ""
	for k, n := range total {
		if kind == "" || n > total[kind] || n == total[kind] && k < kind {
			kind = k
		}
	}
	var out []ledger.EntryLength
	for s, n := range by[kind] {
		out = append(out, ledger.EntryLength{Seconds: s, Submissions: n})
	}
	slices.SortFunc(out, func(a, b ledger.EntryLength) int {
		return cmp.Or(b.Submissions-a.Submissions, a.Seconds-b.Seconds)
	})
	return out[:min(len(out), maxLengths)]
}
