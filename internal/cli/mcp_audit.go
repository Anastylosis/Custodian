package cli

import (
	"context"
	"encoding/json"

	"github.com/Anastylosis/Custodian/internal/audit"
)

type mcpAuditArgs struct {
	Check      string   `json:"check,omitempty" jsonschema:"only these checks, comma-separated: damaged, link, length, studio, performer-extra, performer-missing, name-says, same-person, bare"`
	Performer  string   `json:"performer,omitempty" jsonschema:"only videos listing this performer, by name or alias"`
	Genders    []string `json:"genders,omitempty" jsonschema:"only performers of these genders: male, female, transgender_male, transgender_female, intersex, non_binary, unknown, or all; without it as the config says"`
	NotGenders []string `json:"not_genders,omitempty" jsonschema:"all performers but those of these genders"`
	Limit      int      `json:"limit,omitempty" jsonschema:"how many findings, 25 by default and 100 at most"`
	Offset     int      `json:"offset,omitempty" jsonschema:"where to go on, from next_offset"`
}

type mcpFinding struct {
	Check  string `json:"check" show:"yes"`
	ID     string `json:"id" show:"yes" jsonschema:"the scene's id on the media server, or p1+p2 for two performers"`
	Title  string `json:"title,omitempty" show:"no"`
	Path   string `json:"path,omitempty" show:"no"`
	Here   string `json:"here,omitempty" show:"no" jsonschema:"what the library says"`
	There  string `json:"there,omitempty" show:"no" jsonschema:"what the source says"`
	Source string `json:"source,omitempty" show:"no"`
	Note   string `json:"note,omitempty" show:"no"`
}

type mcpAuditCount struct {
	Check string `json:"check" show:"yes"`
	What  string `json:"what" show:"yes"`
	Found int    `json:"found" show:"yes"`
}

type mcpAuditOut struct {
	Total        int             `json:"total" show:"yes" jsonschema:"findings that match, over all parts"`
	Counts       []mcpAuditCount `json:"counts"`
	Findings     []mcpFinding    `json:"findings"`
	NextOffset   int             `json:"next_offset,omitempty" show:"yes"`
	Scenes       int             `json:"scenes" show:"yes"`
	Linked       int             `json:"linked" show:"yes" jsonschema:"scenes linked to a stash-box"`
	Compared     int             `json:"compared" show:"yes" jsonschema:"of those, held against their entry"`
	NotAskedYet  int             `json:"not_asked_yet,omitempty" show:"yes" jsonschema:"linked scenes that need custodian audit --lookup"`
	NoAnswer     int             `json:"no_answer,omitempty" show:"yes"`
	Files        int             `json:"files" show:"yes"`
	FilesChecked int             `json:"files_checked" show:"yes" jsonschema:"checked for damage by custodian audit --files"`
	Settled      int             `json:"settled,omitempty" show:"yes" jsonschema:"findings the person has called right, left out here"`
}

func (m *mcpServer) audit(ctx context.Context, in mcpAuditArgs) (mcpAuditOut, error) {
	only, err := auditChecks(in.Check)
	if err != nil {
		return mcpAuditOut{}, mcpInvalid("%v", err)
	}
	if in.Limit < 0 || in.Offset < 0 {
		return mcpAuditOut{}, mcpInvalid("limit and offset cannot be negative")
	}
	genders, err := gendersOf(m.cfg, in.Genders, in.NotGenders)
	if err != nil {
		return mcpAuditOut{}, mcpInvalid("%v", err)
	}
	l, err := m.open()
	if err != nil {
		return mcpAuditOut{}, err
	}
	defer func() { _ = l.Close() }()
	srv, err := m.server()
	if err != nil {
		return mcpAuditOut{}, err
	}
	world, err := auditWorld(ctx, m.cfg, l, srv)
	if err != nil {
		return mcpAuditOut{}, err
	}
	world.Only, world.Performer, world.Genders = only, in.Performer, genders
	rep := audit.Run(world)

	out := mcpAuditOut{
		Total: len(rep.Findings), Counts: []mcpAuditCount{}, Findings: []mcpFinding{},
		Scenes: rep.Scenes, Linked: rep.Linked, Compared: rep.Answered, NotAskedYet: rep.Unasked, NoAnswer: rep.Silent,
		Files: rep.AllFiles, FilesChecked: rep.Files, Settled: rep.Settled,
	}
	found := map[string]int{}
	for _, f := range rep.Findings {
		found[f.Check]++
	}
	for _, c := range audit.Checks {
		if found[c.Name] > 0 {
			out.Counts = append(out.Counts, mcpAuditCount{c.Name, c.What, found[c.Name]})
		}
	}
	limit := mcpGroups
	if in.Limit > 0 {
		limit = min(in.Limit, mcpMostGroups)
	}
	page := firstN(rep.Findings[min(in.Offset, len(rep.Findings)):], limit)
	if in.Offset+len(page) < len(rep.Findings) && len(page) > 0 {
		out.NextOffset = in.Offset + len(page)
	}
	size := 0
	for i, f := range page {
		row := mcpFinding{Check: f.Check, ID: f.ID}
		if !m.hideNames {
			row.Title, row.Path = clipText(f.Title, mcpText), clipText(f.Path, 2*mcpText)
			row.Here, row.There = clipText(f.Here, mcpText), clipText(f.There, mcpText)
			row.Source, row.Note = clipText(f.Source, mcpText), clipText(f.Note, mcpText)
		}
		b, _ := json.Marshal(row)
		if size += len(b); size > mcpAnswer && i > 0 {
			out.NextOffset = in.Offset + i
			break
		}
		out.Findings = append(out.Findings, row)
	}
	return out, nil
}
