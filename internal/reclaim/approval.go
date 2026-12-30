package reclaim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// Approval is one group's plan as a person saw it in a dry run.
type Approval struct {
	// Plan is the Plan of the group's report in that dry run.
	Plan string
	// Names is the name each file was to take in quarantine, by file id. A run
	// over fewer groups than the dry run saw would hand out other names.
	Names map[string]string
}

// ChangedReason is the reason given for leaving alone a group approved in a dry
// run that is not the same any more.
const ChangedReason = "it is not what the preview showed any more: something about the group, its scenes or its files has changed since — nothing was touched; preview it again"

// planDigest names a plan: two plans with the same digest do the same.
func planDigest(plan any) string {
	b, err := json.Marshal(plan)
	if err != nil {
		return "" // never equal to an approval (approves)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// skips reports whether a run over some groups only leaves this one out.
func (o Options) skips(signature string) bool {
	if o.Only != nil && !o.Only[signature] {
		return true
	}
	_, ok := o.Approved[signature]
	return o.Approved != nil && !ok
}

// differs reports whether a group's plan is not the one approved for it.
func (o Options) differs(signature, plan string) bool {
	return o.Approved != nil && (plan == "" || o.Approved[signature].Plan != plan)
}

type plannedFile struct {
	Scene, File, From, To string
	Bytes                 int64
	Sidecars              []sidecar.PlannedMove
}

// groupDigest covers everything apply does to a group of scenes.
func groupDigest(keeper *stash.Scene, u unionPlan, plans []loserPlan) string {
	pf := keeper.PrimaryFile()
	files := make([]plannedFile, 0, len(plans))
	for _, p := range plans {
		files = append(files, plannedFile{p.sceneID, p.fileID, p.from, p.report.To, p.report.Bytes, p.sidecars})
	}
	return planDigest([]any{"group", keeper.ID, pf.ID, pf.Path, pf.Size, u.untag, u.step, files})
}

// multifileDigest covers everything apply does to a multifile group.
func multifileDigest(sceneID string, chosen *stash.File, primary string, plans []filePlan) string {
	files := make([]plannedFile, 0, len(plans))
	for _, p := range plans {
		files = append(files, plannedFile{sceneID, p.file.ID, p.file.Path, p.report.To, p.file.Size, p.sidecars})
	}
	return planDigest([]any{"multifile", sceneID, chosen.ID, chosen.Path, chosen.Size, primary, files})
}

func mistagDigest(tag string, sceneIDs []string) string {
	return planDigest([]any{"mistag", tag, sceneIDs})
}

// Approval is what a dry run's report says a person approves of when they agree
// to this group; ok is false for a group apply would leave alone.
func (g GroupReport) Approval() (a Approval, ok bool) {
	a = Approval{Plan: g.Plan, Names: map[string]string{}}
	for _, l := range g.Losers {
		a.Names[l.FileID] = pathmap.Base(l.To)
	}
	return a, g.Plan != "" && !g.Skipped && len(g.Errs) == 0
}

// Approval is GroupReport.Approval for the multifile shape.
func (g MultifileReport) Approval() (a Approval, ok bool) {
	a = Approval{Plan: g.Plan, Names: map[string]string{}}
	for _, m := range g.Moved {
		a.Names[m.FileID] = pathmap.Base(m.To)
	}
	return a, g.Plan != "" && !g.Skipped && len(g.Errs) == 0
}

// Approval is GroupReport.Approval for a mistag group.
func (m MistagReport) Approval() (a Approval, ok bool) {
	return Approval{Plan: m.Plan}, m.Plan != "" && m.Err == ""
}

// FieldEdit is one field of a scene written by a union or its undo, in words.
// A list field has what is added and removed instead of From and To.
type FieldEdit struct {
	Field          string
	From, To       string
	Added, Removed []string
}

// labels are the names behind the ids a snapshot holds.
type labels map[string]string

func labelsOf(scenes ...*stash.Scene) labels {
	l := labels{}
	set := func(kind, id, name string) {
		if name != "" {
			l[kind+id] = name
		}
	}
	for _, sc := range scenes {
		if sc.Studio != nil {
			set("studio_id", sc.Studio.ID, sc.Studio.Name)
		}
		for _, t := range sc.Tags {
			set("tag_ids", t.ID, t.Name)
		}
		for _, p := range sc.Performers {
			set("performer_ids", p.ID, p.Name)
		}
		for _, g := range sc.Galleries {
			set("gallery_ids", g.ID, g.Title)
		}
		for _, g := range sc.Groups {
			set("groups", g.Group.ID, g.Group.Name)
		}
	}
	return l
}

func (l labels) of(kind, id string) string {
	if name := l[kind+id]; name != "" {
		return name + " (" + id + ")"
	}
	return id
}

// edits renders the change of the named fields from one snapshot to another.
func (l labels) edits(fields []string, from, to fieldSnapshot) []FieldEdit {
	out := make([]FieldEdit, 0, len(fields))
	for _, f := range fields {
		e := FieldEdit{Field: f}
		if a, b, ok := l.lists(f, from, to); ok {
			e.Added, e.Removed = without(b, a), without(a, b)
		} else {
			e.From, e.To = l.scalar(f, from), l.scalar(f, to)
		}
		out = append(out, e)
	}
	return out
}

func (l labels) scalar(field string, s fieldSnapshot) string {
	v := fieldValue(s, field)
	if v == nil {
		return ""
	}
	if id, ok := v.(string); ok {
		if field == "studio_id" && id != "" {
			return l.of(field, id)
		}
		return id
	}
	return fmt.Sprint(v)
}

func (l labels) lists(field string, from, to fieldSnapshot) (a, b []string, ok bool) {
	of := func(s fieldSnapshot) []string {
		var out []string
		switch field {
		case "urls":
			return s.URLs
		case "tag_ids", "performer_ids", "gallery_ids":
			ids, _ := fieldValue(s, field).([]string)
			for _, id := range ids {
				out = append(out, l.of(field, id))
			}
		case "stash_ids":
			for _, id := range s.StashIDs {
				out = append(out, id.Endpoint+" "+id.ID)
			}
		case "groups":
			for _, g := range s.Groups {
				text := l.of(field, g.GroupID)
				if g.SceneIndex != nil {
					text += fmt.Sprintf(" as number %d", *g.SceneIndex)
				}
				out = append(out, text)
			}
		case "custom_fields":
			for _, k := range slices.Sorted(maps.Keys(s.CustomFields)) {
				v, _ := json.Marshal(s.CustomFields[k])
				out = append(out, k+" = "+strings.Trim(string(v), `"`))
			}
		}
		return out
	}
	switch field {
	case "urls", "tag_ids", "performer_ids", "gallery_ids", "stash_ids", "groups", "custom_fields":
		return of(from), of(to), true
	}
	return nil, nil, false
}

func without(list, drop []string) []string {
	var out []string
	for _, v := range list {
		if !slices.Contains(drop, v) {
			out = append(out, v)
		}
	}
	return out
}
