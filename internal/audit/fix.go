package audit

import (
	"slices"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Fix is what "custodian audit fix" would do about a finding: make the library
// agree with the other side.
type Fix struct {
	// Seen is the scene the finding is about, as the ledger has it.
	Seen        *ledger.AuditScene
	Add, Remove []ledger.AuditPerson
	Studio      *House
	Unlink      []ledger.StashIDRef
	// Doubt is why it is done only for a scene named by its id.
	Doubt string
	// Not says what of it cannot be done.
	Not string
}

const (
	doubtLink  = "which side is wrong takes a look at both"
	doubtEntry = "its length says the link may be wrong, and this comes from the linked scene"
)

// Empty reports whether nothing can be done.
func (f *Fix) Empty() bool {
	return f == nil || len(f.Add)+len(f.Remove)+len(f.Unlink) == 0 && f.Studio == nil
}

func (f *Fix) add(p ledger.AuditPerson, why string) {
	if why == "" {
		f.Add = append(f.Add, p)
		return
	}
	if f.Not != "" {
		f.Not += "; "
	}
	f.Not += why
}

func linkOf(e ledger.Entry) ledger.StashIDRef {
	return ledger.StashIDRef{Endpoint: e.Endpoint, StashID: e.EntryID}
}

func (r *run) damaged(sc *ledger.AuditScene) bool {
	return slices.ContainsFunc(sc.Files, func(f ledger.AuditFile) bool {
		return slices.ContainsFunc(r.Files[f.ID], func(c ledger.FileCheck) bool { return c.Result == ledger.FileDamaged })
	})
}

// linked compares a stash-box id with those an entity has: the same one, or
// another of the same box.
func linked(ids []ledger.StashIDRef, endpoint, id string) (same, other bool) {
	for _, x := range ids {
		if x.Endpoint == endpoint && id != "" {
			same, other = same || x.StashID == id, other || x.StashID != id
		}
	}
	return same, other && !same
}

// entryPerson is the library's performer for one an entry lists, by link, then
// by the server's match, then by a name only one performer has; or why not.
func (r *run) entryPerson(q ledger.EntryPerson, endpoint string) (ledger.AuditPerson, string) {
	var named []Person
	for _, p := range r.People {
		same, other := linked(p.StashIDs, endpoint, q.ID)
		if same {
			return ledger.AuditPerson{ID: p.ID, Name: p.Name}, ""
		}
		if !other && fold(p.Name) == fold(q.Name) {
			named = append(named, p)
		}
	}
	if p := r.people[q.LocalID]; p != nil {
		named = []Person{p.Person}
	}
	switch len(named) {
	case 0:
		return ledger.AuditPerson{}, q.Name + " is not in the library"
	case 1:
		return ledger.AuditPerson{ID: named[0].ID, Name: named[0].Name}, ""
	}
	return ledger.AuditPerson{}, "more than one performer is called " + q.Name
}

// house is the library's studio for an entry's, or why there is none.
func (r *run) house(e ledger.Entry) (House, string) {
	var named []House
	for _, h := range r.Studios {
		same, other := linked(h.StashIDs, e.Endpoint, e.StudioID)
		if same {
			return h, ""
		}
		if !other && squash(h.Name) == squash(e.Studio) {
			named = append(named, h)
		}
	}
	switch len(named) {
	case 0:
		return House{}, "the studio " + e.Studio + " is not in the library"
	case 1:
		return named[0], ""
	}
	return House{}, "more than one studio is called " + e.Studio
}
