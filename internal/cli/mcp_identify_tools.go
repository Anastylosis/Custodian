package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Anastylosis/Custodian/internal/identify"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/shared/jobs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *mcpServer) addIdentifyTools(s *mcp.Server) {
	addMCPTool(s, m, mcpTool{name: toolIdentifyPreview, title: "Preview an identification", network: true,
		description: "Asks the media server's scrapers what scenes without a stash-box link are. via url reads the page a scene has as its URL and says which empty fields it would fill; via stash-box looks the file's fingerprints up and picks a scene only when there is a single match of the same length. The scenes' URLs or fingerprints go to those sites, as when identifying in the server itself. Changes nothing. A match is no proof: say what it rests on." + untrustedNote + partNote + jobNote},
		m.identifyPreview)
	addMCPTool(s, m, mcpTool{name: toolIdentifyApply, title: "Identify scenes", network: true, writes: true, destructive: true, repeatable: true,
		description: "Fills the empty fields identify_preview showed and hands the matched scenes to the media server's own identify job, whose settings decide what else it sets. Then syncs the ledger. There is no undo, but the log keeps what was written." + askFirst + onlyNote + jobNote},
		m.identifyApply)
}

type mcpIdentifyArgs struct {
	Via   string `json:"via,omitempty" jsonschema:"url or stash-box; there is no default, so ask the user which"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many scenes to ask about, 50 by default and 500 at most"`
	Skip  int    `json:"skip,omitempty" jsonschema:"pass over this many scenes, to go on after the ones an earlier preview asked about"`
	mcpPage
}

type mcpMatch struct {
	Title      string   `json:"title,omitempty" show:"no"`
	Date       string   `json:"date,omitempty" show:"no"`
	Studio     string   `json:"studio,omitempty" show:"no"`
	Performers []string `json:"performers,omitempty" show:"no"`
	Length     string   `json:"length,omitempty" show:"yes"`
	ID         string   `json:"stash_box_id,omitempty" show:"no"`
}

type mcpIdentifyEntry struct {
	ID      string     `json:"id" show:"yes" jsonschema:"the scene's id"`
	Acts    bool       `json:"would_change" show:"yes"`
	Why     string     `json:"why_not,omitempty" show:"no"`
	Name    string     `json:"name,omitempty" show:"no" jsonschema:"its file"`
	Title   string     `json:"title,omitempty" show:"no" jsonschema:"what it is called now"`
	Date    string     `json:"date,omitempty" show:"no"`
	Length  string     `json:"length,omitempty" show:"yes"`
	URL     string     `json:"url,omitempty" show:"no"`
	Fills   []mcpEdit  `json:"fills,omitempty" jsonschema:"empty fields that get a value"`
	Matches []mcpMatch `json:"matches,omitempty" jsonschema:"what the site or stash-box says it is"`
	Links   bool       `json:"handed_to_identify,omitempty" show:"yes" jsonschema:"the server's own identify job gets it, which links it and may set more"`
}

type identifyPlan struct {
	via, endpoint string
	scenes        map[string]string
}

func (m *mcpServer) identifyPreview(ctx context.Context, in mcpIdentifyArgs) (mcpJobOf[mcpPreviewOf[mcpIdentifyEntry]], error) {
	none := mcpJobOf[mcpPreviewOf[mcpIdentifyEntry]]{}
	limit, err := checkLimit(in.Limit)
	if err != nil {
		return none, err
	}
	if in.Skip < 0 {
		return none, mcpInvalid("skip cannot be negative")
	}
	if in.PreviewID == "" && in.Via != "url" && in.Via != "stash-box" {
		return none, mcpInvalid("via must be url or stash-box; ask the user which")
	}
	return runPreview(ctx, m, toolIdentifyPreview, in.mcpPage, in.Via != "" || in.Limit != 0 || in.Skip != 0, func(ctx context.Context, j *jobs.Job) (*previewed[mcpIdentifyEntry], error) {
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		endpoint, err := identifyEndpoint(ctx, m.cfg, client, in.Via, "")
		if errors.Is(err, errNoDefaultBox) {
			return nil, &mcpError{Code: "not_configured", Message: "it is not known which stash-box to use: set sources.stash_box_endpoint in custodian's config, or have exactly one in the media server"}
		} else if err != nil {
			return nil, err
		}
		l, err := m.scratch(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = l.Close() }()
		rep, err := identify.Identify(ctx, client, l, identify.Options{Via: in.Via, Endpoint: endpoint, Limit: limit, Skip: in.Skip, Progress: func(done, of int) { j.Progress("", done, of) }})
		if err != nil {
			return nil, err
		}
		return m.identifyShown(ctx, l, in, endpoint, limit, rep)
	})
}

func (m *mcpServer) identifyShown(ctx context.Context, l *ledger.Ledger, in mcpIdentifyArgs, endpoint string, limit int, rep identify.Report) (*previewed[mcpIdentifyEntry], error) {
	var asked []string
	for _, r := range rep.URLResults {
		asked = append(asked, r.SceneID)
	}
	for _, r := range rep.Screened {
		asked = append(asked, r.SceneID)
	}
	files, err := l.PrimaryFiles(ctx, asked)
	if err != nil {
		return nil, err
	}
	out, keep := &previewed[mcpIdentifyEntry]{}, identifyPlan{in.Via, endpoint, map[string]string{}}
	out.Entries = []mcpIdentifyEntry{}
	var idle []mcpIdentifyEntry
	links := 0
	put := func(e mcpIdentifyEntry, plan, why string) {
		if e.Acts = plan != ""; e.Acts {
			if e.Links {
				links++
			}
			out.ids = append(out.ids, e.ID)
			keep.scenes[e.ID] = plan
			out.Entries = append(out.Entries, e)
			return
		}
		e.Why, e.Fills, e.Links = m.text(why, mcpLongText), nil, false
		idle = append(idle, e)
	}
	row := func(id string) mcpIdentifyEntry {
		f := files[id]
		return mcpIdentifyEntry{ID: id, Name: clipText(f.Basename, mcpText), Length: durationText(f.Duration)}
	}
	for _, r := range rep.URLResults {
		e := row(r.SceneID)
		e.Title, e.Date, e.URL, e.Links = m.text(r.Current.Title, 2*mcpText), r.Current.Date, m.text(r.URL, 2*mcpText), r.Identified
		for _, f := range r.Wrote {
			e.Fills = append(e.Fills, mcpEdit{Field: f, To: m.text(r.Scraped.Field(f), mcpLongText)})
		}
		why := r.Err
		if r.Found {
			e.Matches = []mcpMatch{{Title: m.text(r.Scraped.Title, 2*mcpText), Date: r.Scraped.Date, Studio: m.text(r.Studio, mcpText), Performers: m.names(r.Performers), ID: m.text(r.RemoteSiteID, mcpText)}}
			why = pick(why, "every field the page has is filled already, and it names no stash-box entry")
		}
		put(e, r.Plan, pick(why, "nothing was found at its URL"))
	}
	for _, r := range rep.Screened {
		e := row(r.SceneID)
		e.Links = r.Selected
		for _, c := range firstN(r.Candidates, 5) {
			row := mcpMatch{Title: m.text(c.Title, 2*mcpText), Date: c.Date, Length: durationText(float64(c.Duration)), ID: m.text(c.RemoteSiteID, mcpText)}
			if c.Studio != nil {
				row.Studio = m.text(c.Studio.Name, mcpText)
			}
			for _, p := range c.Performers {
				row.Performers = append(row.Performers, m.text(p.Name, mcpText))
			}
			e.Matches = append(e.Matches, row)
		}
		plan := r.Plan
		if !r.Selected {
			plan = ""
		}
		put(e, plan, pick(r.Reason, "it was not picked"))
	}
	out.Entries = append(out.Entries, idle...)
	out.plan = keep
	if rep.Considered >= limit {
		out.Notes = append(out.Notes, fmt.Sprintf("%d scenes were asked about and there may be more: skip %d goes on after them", limit, in.Skip+limit))
	}
	if len(out.ids) > 0 {
		out.Also = append(out.Also, noUndoNote)
		if links > 0 {
			out.Also = append(out.Also, fmt.Sprintf("%d scene(s) go to %s's own identify job with %s, whose settings decide which tags, performers and other fields it sets or replaces", links, serverName(m.cfg), m.text(endpoint, mcpText)))
		}
		out.Also = append(out.Also, "the ledger is synced afterwards")
		command := "custodian identify --commit --via " + in.Via
		if rep.Considered >= limit {
			command += fmt.Sprintf(" --limit %d", in.Skip+limit)
		}
		out.Apply = m.how(toolIdentifyApply, command, "does it")
	}
	return out, nil
}

func (m *mcpServer) names(list []string) []string {
	var out []string
	for _, s := range list {
		out = append(out, m.text(s, mcpText))
	}
	return out
}

func (m *mcpServer) identifyApply(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolIdentifyApply, toolIdentifyPreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		keep := kept.(identifyPlan)
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		l, done, err := m.forWriting(false)
		if err != nil {
			return nil, err
		}
		defer done()
		if err := j.Begin(); err != nil {
			return nil, err
		}
		approved := map[string]string{}
		for _, id := range chosen {
			approved[id] = keep.scenes[id]
		}
		rep, _, gained, err := identifyAndSync(ctx, client, l, identify.Options{
			Via: keep.via, Endpoint: keep.endpoint, Commit: true, Approved: approved, Progress: func(done, of int) { j.Progress("", done, of) },
		})
		out := &mcpChanges{Run: rep.RunID}
		handed := 0
		one := func(id, problem string, wrote []string, link bool) {
			var did []string
			if len(wrote) > 0 {
				did = append(did, "filled "+strings.Join(wrote, ", "))
			}
			if link && rep.JobID != "" {
				handed++
				did = append(did, "handed to the server's identify job")
			}
			outcome := didIt
			switch {
			case problem == identify.ChangedReason:
				outcome = didChange
			case (problem != "" || link && (rep.JobID == "" || rep.JobErr != "")) && len(did) > 0:
				outcome = didPart
			case problem != "" || len(did) == 0:
				outcome = didNot
			}
			var problems []string
			if problem != "" {
				problems = []string{m.text(problem, mcpLongText)}
			}
			out.add(id, outcome, strings.Join(did, "; "), problems...)
		}
		for _, r := range rep.URLResults {
			problem := r.Err
			if !r.Found && problem == "" {
				problem = identify.ChangedReason
			}
			one(r.SceneID, problem, r.Wrote, r.Identified)
		}
		for _, r := range rep.Screened {
			problem := ""
			if !r.Selected {
				problem = pick(r.Reason, identify.ChangedReason)
			}
			one(r.SceneID, problem, nil, r.Selected)
		}
		if handed > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("the server's job %s ended as %s", rep.JobID, pick(rep.JobStatus, "unknown")))
			if rep.JobSummary != "" {
				out.Notes = append(out.Notes, "it says: "+m.text(rep.JobSummary, 1000))
			}
			if err == nil {
				out.Notes = append(out.Notes, fmt.Sprintf("%d scene(s) have a stash-box link now that had none", gained))
			}
		}
		if rep.JobErr != "" {
			out.Notes = append(out.Notes, "the server's job: "+m.text(rep.JobErr, 1000))
		}
		return out, err
	})
}
