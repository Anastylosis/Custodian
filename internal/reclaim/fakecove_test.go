package reclaim

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/coveserver"
	"github.com/Anastylosis/Custodian/internal/server"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

// fakeCove serves Cove's REST API from fakeStash's scenes, so that a test
// (or a session generator) editing f.scenes by hand edits what Cove serves,
// and fakeStash's failOn, failNth and onCall hooks fire under the GraphQL
// operation names Cove's calls stand for. It models what the probes found:
// no rename, moved:0 on a name conflict or the same folder, a 400 for a
// folder that is not there and NO check that a destination is inside the
// library, a 409 on deleting a primary or only file, a merge that unions
// tags, performers, URLs and remote ids and fills the target's empty fields,
// and a set-primary that needs the expected current primary.
//
// Model ids are any strings ("f1", "1x", "tag-1"); Cove's are integers. The
// fake owns the bijection, and coveAdapter translates for the product, so
// the coveserver code in between sees only Cove's ids.
type fakeCove struct {
	f     *fakeStash
	ids   map[string]*idSpace
	dirs  map[string]bool
	roots []string
	// texts are the paths of text files (scanned subtitles) Cove holds; a
	// test may set it. textIDs are their file ids, kept by syncTexts.
	texts   []string
	textIDs []int
	nextTxt int
	// offDisk are paths Cove still lists that are gone from its disk: deleted
	// behind its back, kept until a clean.
	offDisk map[string]bool
	// tagNames is Cove's own tag registry, by model tag id.
	tagNames map[string]string
	nextTag  int
	backups  int
	// stale, when set, serves a video's state from before its last write to
	// a read within staleWindow of it, with that probability: Cove's read
	// cache, at test speed.
	stale     float64
	rng       *rand.Rand
	prev      map[int]staleCopy
	staleSeen int
	// fillOnTarget: a merge field pinned to "target" is still filled from a
	// source when the target's is empty. Cove 1.8.0 keeps it empty.
	fillOnTarget bool
	srv          *httptest.Server
}

// staleWindow is the fake's read cache; coveAdapter's coveserver waits it
// out after its own writes.
const staleWindow = 2 * time.Millisecond

type staleCopy struct {
	body []byte
	at   time.Time
}

type idSpace struct {
	toInt map[string]int
	toStr map[int]string
	next  int
}

func (s *idSpace) num(id string) int {
	if n, ok := s.toInt[id]; ok {
		return n
	}
	s.next++
	s.toInt[id], s.toStr[s.next] = s.next, id
	return s.next
}

func (s *idSpace) str(n int) string {
	if id, ok := s.toStr[n]; ok {
		return id
	}
	return fmt.Sprintf("unknown-%d", n)
}

func newFakeCove(t *testing.T, f *fakeStash, seed uint64) *fakeCove {
	t.Helper()
	fc := &fakeCove{
		f: f, ids: map[string]*idSpace{}, dirs: map[string]bool{}, roots: []string{"/data"},
		tagNames: map[string]string{}, prev: map[int]staleCopy{}, rng: rand.New(rand.NewPCG(seed, 5)),
	}
	for _, k := range []string{"video", "file", "tag", "performer", "studio"} {
		// Distinct starting points, so a video id never passes for a file's.
		fc.ids[k] = &idSpace{toInt: map[string]int{}, toStr: map[int]string{}, next: len(fc.ids) * 100000}
	}
	for _, d := range []string{"/data", DefaultQuarantineDir, r21Q2, "/tmp", "/etc"} {
		fc.dirs[d] = true
	}
	if os.Getenv("CUSTODIAN_COVE_STALE") != "" {
		fc.stale = 0.2
	}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.serve))
	t.Cleanup(fc.srv.Close)
	return fc
}

// client is the product's view: coveserver over this fake, behind the id
// translation.
func (fc *fakeCove) client() *coveAdapter {
	s := coveserver.New(coveserver.Options{URL: fc.srv.URL, APIToken: "tok", StaleWait: staleWindow})
	return &coveAdapter{s: s, fc: fc}
}

// observe learns every folder a model file sits in: folders exist once
// anything was there, and never go away.
func (fc *fakeCove) observe() {
	fc.syncTexts()
	for _, sc := range fc.f.scenes {
		for _, fl := range sc.Files {
			for d := path.Dir(fl.Path); d != "/" && d != "." && !fc.dirs[d]; d = path.Dir(d) {
				fc.dirs[d] = true
			}
		}
	}
}

func (fc *fakeCove) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(r.Body)
	op := coveOp(r.Method, r.URL.Path)
	var input map[string]any
	_ = json.Unmarshal(body, &input)

	f := fc.f
	f.mu.Lock()
	f.calls = append(f.calls, call{Op: op, Input: input})
	f.seen[op]++
	n := f.seen[op]
	msg, fail := f.failOn[op]
	if nth, ok := f.failNth[op]; ok && nth == n {
		msg, fail = fmt.Sprintf("call %d to %s failed", n, op), true
	}
	hook := f.onCall
	f.mu.Unlock()
	if hook != nil {
		hook(op, n)
	}
	if fail {
		http.Error(w, msg, http.StatusInternalServerError)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	fc.observe()
	status, out := fc.answer(r, body)
	switch v := out.(type) {
	case string:
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, v)
	case []byte:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(v)
	case nil:
		w.WriteHeader(status)
	default:
		b, _ := json.Marshal(v)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
	}
}

// coveOp names a request after the GraphQL operation it stands for, so the
// fakeStash hooks keyed on those names fire.
func coveOp(method, p string) string {
	switch {
	case p == "/api/files/move":
		return "moveFiles"
	case p == "/api/files/delete":
		return "deleteFiles"
	case p == "/api/videos/merge":
		return "sceneMerge"
	case p == "/api/videos/bulk":
		return "bulkSceneUpdate"
	case strings.HasSuffix(p, "/alignments/apply"):
		return "sceneUpdate"
	case strings.HasPrefix(p, "/api/videos/") && method == http.MethodPut:
		return "sceneUpdate"
	case p == "/api/tags" && method == http.MethodPost:
		return "tagCreate"
	case p == "/api/tags/find":
		return "findTags"
	case p == "/api/database/backup":
		return "backupDatabase"
	case p == "/api/videos/find":
		return "findScenes"
	case strings.HasPrefix(p, "/api/videos/") && method == http.MethodGet:
		return "findScene"
	}
	return "cove:" + method + " " + p
}

func problem404() (int, any) {
	return http.StatusNotFound, []byte(`{"title":"Not Found","status":404}`)
}

//nolint:gocyclo // one case per endpoint
func (fc *fakeCove) answer(r *http.Request, body []byte) (int, any) {
	p := r.URL.Path
	switch {
	case p == "/api/system/status":
		return 200, map[string]any{"version": "1.8.0", "authEnabled": true}
	case p == "/api/videos/find":
		return fc.find(body)
	case p == "/api/videos/merge":
		return fc.merge(body)
	case p == "/api/videos/bulk":
		return fc.bulk(body)
	case p == "/api/files/move":
		return fc.move(body)
	case p == "/api/files/delete":
		return fc.del(body)
	case p == "/api/tags/find":
		return fc.findTags(body)
	case p == "/api/tags" && r.Method == http.MethodPost:
		return fc.createTag(body)
	case p == "/api/texts/find":
		return fc.findTexts(body)
	case p == "/api/files/browse":
		return fc.browse(r.URL.Query().Get("path"))
	case p == "/api/metadata/library-folders":
		return fc.libraryFolders(r.URL.Query().Get("path"))
	case p == "/api/database/backup":
		fc.backups++
		return 200, map[string]any{"backupPath": fmt.Sprintf("/backups/cove_backup_%d_manual.sql", fc.backups), "sizeBytes": 355000, "timestamp": "2026-12-17T18:50:21Z"}
	case strings.HasPrefix(p, "/api/jobs/"):
		return 200, map[string]any{"id": strings.TrimPrefix(p, "/api/jobs/"), "status": "completed", "progress": 1}
	case strings.HasPrefix(p, "/api/videos/"):
		rest := strings.TrimPrefix(p, "/api/videos/")
		idStr, tail, _ := strings.Cut(rest, "/")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return 400, "bad id"
		}
		model := fc.ids["video"].str(id)
		sc, ok := fc.f.scenes[model]
		if !ok {
			return problem404()
		}
		switch {
		case tail == "" && r.Method == http.MethodGet:
			if c, ok := fc.prev[id]; ok && time.Since(c.at) < staleWindow && fc.rng.Float64() < fc.stale {
				fc.staleSeen++
				return 200, c.body
			}
			return 200, fc.video(sc)
		case tail == "" && r.Method == http.MethodPut:
			return fc.put(id, sc, body)
		case tail == "alignments/apply":
			return fc.setPrimary(id, sc, body)
		case tail == "rescan":
			return 200, map[string]any{"jobId": ""}
		}
	}
	return 404, "no such endpoint in the fake: " + r.Method + " " + p
}

// remember keeps video id's state before a write, for one stale read.
func (fc *fakeCove) remember(id int) {
	if fc.stale == 0 {
		return
	}
	if c, ok := fc.prev[id]; ok && time.Since(c.at) < staleWindow {
		fc.prev[id] = staleCopy{c.body, time.Now()} // still the cached one
		return
	}
	if sc, ok := fc.f.scenes[fc.ids["video"].str(id)]; ok {
		b, _ := json.Marshal(fc.video(sc))
		fc.prev[id] = staleCopy{b, time.Now()}
	}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// video is a scene as Cove's VideoDto. The primary is not always listed
// first: Cove orders files as it likes and names the primary apart.
func (fc *fakeCove) video(sc stash.Scene) cove.Video {
	v := cove.Video{
		ID: fc.ids["video"].num(sc.ID), Title: nonEmpty(sc.Title), Code: nonEmpty(sc.Code), Date: nonEmpty(sc.Date),
		Details: nonEmpty(sc.Details), Director: nonEmpty(sc.Director), Organized: sc.Organized, URLs: slices.Clone(sc.URLs),
	}
	if v.URLs == nil {
		v.URLs = []string{}
	}
	if sc.Studio != nil {
		n := fc.ids["studio"].num(sc.Studio.ID)
		v.StudioID = &n
	}
	for _, t := range sc.Tags {
		name := fc.tagNames[t.ID]
		if name == "" {
			name = t.Name
		}
		v.Tags = append(v.Tags, cove.TagRef{ID: fc.ids["tag"].num(t.ID), Name: name, Aliases: []string{}})
	}
	for _, pf := range sc.Performers {
		v.Performers = append(v.Performers, cove.PerformerRef{ID: fc.ids["performer"].num(pf.ID), Name: pf.Name})
	}
	for _, s := range sc.StashIDs {
		v.RemoteIDs = append(v.RemoteIDs, cove.RemoteID{Endpoint: s.Endpoint, RemoteID: s.ID})
	}
	for _, fl := range sc.Files {
		cf := cove.VideoFile{
			// Cove's basename is its path's, whatever the model's field says.
			ID: fc.ids["file"].num(fl.ID), Path: fl.Path, Basename: path.Base(fl.Path), Format: "mp4", Size: fl.Size,
			Duration: fl.Duration, Width: fl.Width, Height: fl.Height, BitRate: fl.BitRate, FrameRate: fl.FrameRate,
			Fingerprints: []cove.Fingerprint{}, Captions: fc.captionsBeside(fl.Path),
		}
		for _, fp := range fl.Fingerprints {
			cf.Fingerprints = append(cf.Fingerprints, cove.Fingerprint{Type: fp.Type, Value: fp.Value})
		}
		v.Files = append(v.Files, cf)
	}
	if len(v.Files) > 0 {
		p := v.Files[0].ID
		v.PrimaryFileID = &p
		if v.ID%2 == 0 {
			slices.Reverse(v.Files)
		}
	}
	return v
}

// syncTexts gives every text a file id that stays with it as it moves.
func (fc *fakeCove) syncTexts() {
	for len(fc.textIDs) < len(fc.texts) {
		fc.nextTxt++
		fc.textIDs = append(fc.textIDs, 900000+fc.nextTxt)
	}
}

// text finds a text by file id.
func (fc *fakeCove) text(fileID int) (int, bool) {
	i := slices.Index(fc.textIDs, fileID)
	return i, i >= 0 && i < len(fc.texts)
}

// captionsBeside are the texts beside a video file named for its stem: the
// captions a rescan would have attached.
func (fc *fakeCove) captionsBeside(p string) []cove.Caption {
	stem := strings.ToLower(strings.TrimSuffix(path.Base(p), path.Ext(p))) + "."
	out := []cove.Caption{}
	for i, t := range fc.texts {
		if path.Dir(t) == path.Dir(p) && strings.HasPrefix(strings.ToLower(path.Base(t)), stem) {
			out = append(out, cove.Caption{ID: i + 1, Filename: path.Base(t), CaptionType: "srt"})
		}
	}
	return out
}

// locate finds a model file by Cove id: its scene and index.
func (fc *fakeCove) locate(fileID int) (string, int, bool) {
	model := fc.ids["file"].str(fileID)
	for id, sc := range fc.f.scenes {
		for i, fl := range sc.Files {
			if fl.ID == model {
				return id, i, true
			}
		}
	}
	return "", 0, false
}

func (fc *fakeCove) pathTaken(p string) bool {
	if slices.Contains(fc.texts, p) {
		return true
	}
	for _, sc := range fc.f.scenes {
		for _, fl := range sc.Files {
			if fl.Path == p {
				return true
			}
		}
	}
	return false
}

func (fc *fakeCove) find(body []byte) (int, any) {
	var q struct {
		FindFilter struct {
			Page, PerPage int
		} `json:"findFilter"`
		ObjectFilter struct {
			PathCriterion *struct{ Value, Modifier string } `json:"pathCriterion"`
		} `json:"objectFilter"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		return 400, err.Error()
	}
	ids := make([]string, 0, len(fc.f.scenes))
	for id := range fc.f.scenes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return fc.ids["video"].num(ids[i]) < fc.ids["video"].num(ids[j]) })
	var items []cove.Video
	for _, id := range ids {
		sc := fc.f.scenes[id]
		if c := q.ObjectFilter.PathCriterion; c != nil {
			if !slices.ContainsFunc(sc.Files, func(fl stash.File) bool {
				return strings.Contains(strings.ToLower(fl.Path), strings.ToLower(c.Value))
			}) {
				continue
			}
		}
		v := fc.video(sc)
		for i := range v.Files {
			v.Files[i].Fingerprints = []cove.Fingerprint{} // lists carry none
		}
		items = append(items, v)
	}
	total := len(items)
	per, page := max(q.FindFilter.PerPage, 1), max(q.FindFilter.Page, 1)
	lo := min((page-1)*per, total)
	hi := min(lo+per, total)
	return 200, map[string]any{"totalCount": total, "items": items[lo:hi], "page": page, "perPage": per}
}

func (fc *fakeCove) put(id int, sc stash.Scene, body []byte) (int, any) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(body, &in); err != nil {
		return 400, err.Error()
	}
	fc.remember(id)
	str := func(key string, dst *string) {
		if raw, ok := in[key]; ok {
			var v *string
			_ = json.Unmarshal(raw, &v)
			if v == nil {
				return
			}
			*dst = strings.TrimSpace(*v)
		}
	}
	str("title", &sc.Title)
	str("code", &sc.Code)
	str("details", &sc.Details)
	str("director", &sc.Director)
	str("date", &sc.Date)
	if raw, ok := in["organized"]; ok {
		_ = json.Unmarshal(raw, &sc.Organized)
	}
	if raw, ok := in["studioId"]; ok {
		var n int
		_ = json.Unmarshal(raw, &n)
		sc.Studio = &stash.Studio{ID: fc.ids["studio"].str(n)}
	}
	if raw, ok := in["clearFields"]; ok {
		var fields []string
		_ = json.Unmarshal(raw, &fields)
		for _, f := range fields {
			switch f {
			case "studioId":
				sc.Studio = nil
			case "date":
				sc.Date = ""
			}
		}
	}
	if raw, ok := in["urls"]; ok {
		var urls []string
		_ = json.Unmarshal(raw, &urls)
		sc.URLs = urls
	}
	if raw, ok := in["remoteIds"]; ok {
		var rs []cove.RemoteID
		_ = json.Unmarshal(raw, &rs)
		sc.StashIDs = nil
		for _, r := range rs {
			sc.StashIDs = append(sc.StashIDs, stash.StashID{Endpoint: r.Endpoint, ID: r.RemoteID})
		}
	}
	fc.f.scenes[sc.ID] = sc
	return 200, fc.video(sc)
}

func (fc *fakeCove) setPrimary(id int, sc stash.Scene, body []byte) (int, any) {
	var in struct {
		FileID                int  `json:"fileId"`
		ExpectedPrimaryFileID *int `json:"expectedPrimaryFileId"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return 400, err.Error()
	}
	if len(sc.Files) == 0 || in.ExpectedPrimaryFileID == nil || fc.ids["file"].num(sc.Files[0].ID) != *in.ExpectedPrimaryFileID {
		return 409, "The video's primary file changed; reload and try again."
	}
	model := fc.ids["file"].str(in.FileID)
	if !slices.ContainsFunc(sc.Files, func(fl stash.File) bool { return fl.ID == model }) {
		return 400, "The file is not attached to this video."
	}
	fc.remember(id)
	sc.Files = slices.Clone(sc.Files)
	reorderPrimary(&sc, model)
	fc.f.scenes[sc.ID] = sc
	return 200, map[string]any{"primaryFileId": in.FileID, "mapped": 0, "deleted": 0}
}

func (fc *fakeCove) bulk(body []byte) (int, any) {
	var in struct {
		IDs           []int  `json:"ids"`
		TagIDs        []int  `json:"tagIds"`
		TagMode       string `json:"tagMode"`
		PerformerIDs  []int  `json:"performerIds"`
		PerformerMode string `json:"performerMode"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return 400, err.Error()
	}
	updated := 0
	for _, id := range in.IDs {
		sc, ok := fc.f.scenes[fc.ids["video"].str(id)]
		if !ok {
			continue
		}
		fc.remember(id)
		updated++
		for _, t := range in.TagIDs {
			model := fc.ids["tag"].str(t)
			switch in.TagMode {
			case "add":
				if !hasTagID(sc.Tags, model) {
					sc.Tags = append(slices.Clone(sc.Tags), stash.Tag{ID: model, Name: fc.tagName(model)})
				}
			case "remove":
				sc.Tags = withoutTagIDs(sc.Tags, []string{model})
			}
		}
		for _, pid := range in.PerformerIDs {
			model := fc.ids["performer"].str(pid)
			has := slices.ContainsFunc(sc.Performers, func(p stash.Performer) bool { return p.ID == model })
			switch {
			case in.PerformerMode == "add" && !has:
				sc.Performers = append(slices.Clone(sc.Performers), stash.Performer{ID: model})
			case in.PerformerMode == "remove":
				sc.Performers = slices.DeleteFunc(slices.Clone(sc.Performers), func(p stash.Performer) bool { return p.ID == model })
			}
		}
		fc.f.scenes[sc.ID] = sc
	}
	return 200, map[string]any{"updated": updated}
}

// merge is Cove's merge with files attached: the sources' files go onto the
// target after its own (its primary never changes) and the sources are
// deleted; a scalar the target has stays, one it lacks comes from a source;
// organized is OR-ed; lists are unioned unless the request gives one.
//
//nolint:gocyclo // one rule per field, as Cove merges them
func (fc *fakeCove) merge(body []byte) (int, any) {
	var in struct {
		TargetID  int   `json:"targetId"`
		SourceIDs []int `json:"sourceIds"`
		Metadata  *struct {
			Fields       map[string]string `json:"fields"`
			TagIDs       []int             `json:"tagIds"`
			PerformerIDs []int             `json:"performerIds"`
			URLs         []string          `json:"urls"`
			RemoteIDs    []cove.RemoteID   `json:"remoteIds"`
		} `json:"metadata"`
		FileHandling struct {
			Mode string `json:"mode"`
		} `json:"fileHandling"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return 400, err.Error()
	}
	if in.FileHandling.Mode != "attach" {
		return 400, "the fake merges with attach only"
	}
	k, ok := fc.f.scenes[fc.ids["video"].str(in.TargetID)]
	if !ok {
		return problem404()
	}
	var srcs []stash.Scene
	for _, id := range in.SourceIDs {
		s, ok := fc.f.scenes[fc.ids["video"].str(id)]
		if !ok || id == in.TargetID {
			return problem404()
		}
		srcs = append(srcs, s)
	}
	fields := map[string]string{}
	if in.Metadata != nil && in.Metadata.Fields != nil {
		fields = in.Metadata.Fields
	}
	scalar := func(name string, get func(*stash.Scene) *string) {
		dst := get(&k)
		for i := range srcs {
			v := *get(&srcs[i])
			switch {
			case fields[name] == "source" && v != "":
				*dst = v
			case *dst == "" && (fields[name] != "target" || fc.fillOnTarget):
				*dst = v
			}
		}
	}
	scalar("title", func(s *stash.Scene) *string { return &s.Title })
	scalar("code", func(s *stash.Scene) *string { return &s.Code })
	scalar("details", func(s *stash.Scene) *string { return &s.Details })
	scalar("director", func(s *stash.Scene) *string { return &s.Director })
	scalar("date", func(s *stash.Scene) *string { return &s.Date })
	for _, s := range srcs {
		if k.Studio == nil && s.Studio != nil && (fields["studioId"] != "target" || fc.fillOnTarget) {
			k.Studio = s.Studio
		}
		if fields["organized"] != "target" {
			k.Organized = k.Organized || s.Organized
		}
		for _, t := range s.Tags {
			if !hasTagID(k.Tags, t.ID) {
				k.Tags = append(slices.Clone(k.Tags), t)
			}
		}
		for _, p := range s.Performers {
			if !slices.ContainsFunc(k.Performers, func(x stash.Performer) bool { return x.ID == p.ID }) {
				k.Performers = append(slices.Clone(k.Performers), p)
			}
		}
		for _, u := range s.URLs {
			if !slices.Contains(k.URLs, u) {
				k.URLs = append(slices.Clone(k.URLs), u)
			}
		}
		for _, x := range s.StashIDs {
			if !slices.Contains(k.StashIDs, x) {
				k.StashIDs = append(slices.Clone(k.StashIDs), x)
			}
		}
		k.Files = append(slices.Clone(k.Files), s.Files...)
	}
	if m := in.Metadata; m != nil {
		if len(m.TagIDs) > 0 {
			names := map[string]string{}
			for _, t := range k.Tags {
				names[t.ID] = t.Name
			}
			k.Tags = nil
			for _, t := range m.TagIDs {
				model := fc.ids["tag"].str(t)
				name := names[model]
				if name == "" {
					name = fc.tagName(model)
				}
				k.Tags = append(k.Tags, stash.Tag{ID: model, Name: name})
			}
		}
		if len(m.PerformerIDs) > 0 {
			k.Performers = nil
			for _, p := range m.PerformerIDs {
				k.Performers = append(k.Performers, stash.Performer{ID: fc.ids["performer"].str(p)})
			}
		}
		if len(m.URLs) > 0 {
			k.URLs = slices.Clone(m.URLs)
		}
		if len(m.RemoteIDs) > 0 {
			k.StashIDs = nil
			for _, r := range m.RemoteIDs {
				k.StashIDs = append(k.StashIDs, stash.StashID{Endpoint: r.Endpoint, ID: r.RemoteID})
			}
		}
	}
	fc.remember(in.TargetID)
	for _, s := range srcs {
		delete(fc.f.scenes, s.ID)
	}
	fc.f.scenes[k.ID] = k
	return 200, fc.video(k)
}

func (fc *fakeCove) dirExists(d string) bool { return fc.dirs[path.Clean(d)] }

func (fc *fakeCove) move(body []byte) (int, any) {
	var in struct {
		FileIDs         []int  `json:"fileIds"`
		DestinationPath string `json:"destinationPath"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return 400, err.Error()
	}
	dest := path.Clean(in.DestinationPath)
	if in.DestinationPath == "" || !fc.dirExists(dest) {
		return 400, "Destination directory does not exist"
	}
	moved, known := 0, 0
	for _, fid := range in.FileIDs {
		if _, ok := fc.text(fid); ok {
			known++
		} else if _, _, ok := fc.locate(fid); ok {
			known++
		}
		if ti, ok := fc.text(fid); ok {
			to := path.Join(dest, path.Base(fc.texts[ti]))
			if path.Dir(fc.texts[ti]) != dest && !fc.pathTaken(to) {
				fc.texts[ti] = to
				moved++
			}
			continue
		}
		sid, i, ok := fc.locate(fid)
		if !ok {
			continue
		}
		sc := fc.f.scenes[sid]
		fl := sc.Files[i]
		to := path.Join(dest, path.Base(fl.Path))
		if path.Dir(fl.Path) == dest || fc.pathTaken(to) {
			continue
		}
		fc.remember(fc.ids["video"].num(sid))
		sc.Files = slices.Clone(sc.Files)
		sc.Files[i].Path = to
		sc.Files[i].Basename = path.Base(to)
		fc.f.scenes[sid] = sc
		moved++
	}
	// Cove counts only the ids it knows in total.
	return 200, map[string]any{"moved": moved, "total": known}
}

// del refuses the whole request when one file is its video's primary or
// only one, before deleting any.
func (fc *fakeCove) del(body []byte) (int, any) {
	var in struct {
		FileIDs []int `json:"fileIds"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return 400, err.Error()
	}
	for _, fid := range in.FileIDs {
		if _, i, ok := fc.locate(fid); ok && i == 0 {
			return 409, "Set another file as primary before deleting the current primary file"
		}
	}
	deleted := 0
	for _, fid := range in.FileIDs {
		if ti, ok := fc.text(fid); ok {
			fc.texts = slices.Delete(fc.texts, ti, ti+1)
			fc.textIDs = slices.Delete(fc.textIDs, ti, ti+1)
			deleted++
			continue
		}
		sid, i, ok := fc.locate(fid)
		if !ok {
			continue
		}
		fc.remember(fc.ids["video"].num(sid))
		sc := fc.f.scenes[sid]
		sc.Files = slices.Delete(slices.Clone(sc.Files), i, i+1)
		fc.f.scenes[sid] = sc
		deleted++
	}
	return 200, map[string]any{"deleted": deleted}
}

func (fc *fakeCove) findTexts(body []byte) (int, any) {
	var q struct {
		ObjectFilter struct {
			PathCriterion *struct{ Value string } `json:"pathCriterion"`
		} `json:"objectFilter"`
	}
	_ = json.Unmarshal(body, &q)
	items := []cove.Text{}
	for i, p := range fc.texts {
		if c := q.ObjectFilter.PathCriterion; c == nil || strings.Contains(strings.ToLower(p), strings.ToLower(c.Value)) {
			items = append(items, cove.Text{ID: fc.textIDs[i], Files: []cove.TextFile{{ID: fc.textIDs[i], Path: p, Basename: path.Base(p)}}})
		}
	}
	return 200, map[string]any{"totalCount": len(items), "items": items}
}

// tagName is what Cove calls a tag: its own registry's name, else the name a
// scene carries it under.
func (fc *fakeCove) tagName(model string) string {
	if n := fc.tagNames[model]; n != "" {
		return n
	}
	for _, sc := range fc.f.scenes {
		for _, t := range sc.Tags {
			if t.ID == model && t.Name != "" {
				return t.Name
			}
		}
	}
	return ""
}

func (fc *fakeCove) findTags(body []byte) (int, any) {
	var q struct {
		ObjectFilter struct {
			Name string `json:"name"`
		} `json:"objectFilter"`
	}
	_ = json.Unmarshal(body, &q)
	var items []cove.Tag
	for model, name := range fc.tagNames {
		if q.ObjectFilter.Name != "" && strings.EqualFold(name, q.ObjectFilter.Name) {
			items = append(items, cove.Tag{ID: fc.ids["tag"].num(model), Name: name, Aliases: []string{}})
		}
	}
	return 200, map[string]any{"totalCount": len(items), "items": items}
}

func (fc *fakeCove) createTag(body []byte) (int, any) {
	var in struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &in)
	for _, name := range fc.tagNames {
		if strings.EqualFold(name, in.Name) {
			return 409, "A tag with that name already exists."
		}
	}
	fc.nextTag++
	model := fmt.Sprintf("ct%d", fc.nextTag)
	fc.tagNames[model] = in.Name
	return 200, cove.Tag{ID: fc.ids["tag"].num(model), Name: in.Name, Aliases: []string{}}
}

// browse lists the disk: every file Cove lists there, but those gone from it.
func (fc *fakeCove) browse(dir string) (int, any) {
	dir = path.Clean(dir)
	out := []cove.DirEntry{}
	add := func(p string) {
		if path.Dir(p) == dir && !fc.offDisk[p] {
			out = append(out, cove.DirEntry{Path: p})
		}
	}
	for _, sc := range fc.f.scenes {
		for _, fl := range sc.Files {
			add(fl.Path)
		}
	}
	for _, t := range fc.texts {
		add(t)
	}
	return 200, out
}

func (fc *fakeCove) libraryFolders(p string) (int, any) {
	type folder struct {
		Name        string `json:"name"`
		Path        string `json:"path"`
		HasChildren bool   `json:"hasChildren"`
	}
	if p == "" {
		var out []folder
		for _, r := range fc.roots {
			out = append(out, folder{Name: path.Base(r), Path: r, HasChildren: true})
		}
		return 200, out
	}
	p = path.Clean(p)
	if !slices.ContainsFunc(fc.roots, func(r string) bool { return insideDir(p, r) || p == r }) {
		return 403, []byte(`{"code":"OUTSIDE_LIBRARY","message":"Path is not within a configured library folder."}`)
	}
	out := []folder{} // Cove lists a folder that is not there as empty
	for d := range fc.dirs {
		if path.Dir(d) == p && d != p {
			out = append(out, folder{Name: path.Base(d), Path: d})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return 200, out
}

// coveAdapter is coveserver behind the fake's id translation: the product
// sees the model's ids, coveserver and the fake see Cove's.
type coveAdapter struct {
	s  *coveserver.Server
	fc *fakeCove
}

var (
	_ server.Server       = (*coveAdapter)(nil)
	_ server.FullSyncOnly = (*coveAdapter)(nil)
	_ server.NoRename     = (*coveAdapter)(nil)
	_ server.ServerBackup = (*coveAdapter)(nil)
)

func (a *coveAdapter) num(kind, id string) string {
	a.fc.f.mu.Lock()
	defer a.fc.f.mu.Unlock()
	return strconv.Itoa(a.fc.ids[kind].num(id))
}

func (a *coveAdapter) nums(kind string, ids []string) []string {
	if ids == nil {
		return nil
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = a.num(kind, id)
	}
	return out
}

func (a *coveAdapter) model(kind, id string) string {
	n, err := strconv.Atoi(id)
	if err != nil {
		return id
	}
	a.fc.f.mu.Lock()
	defer a.fc.f.mu.Unlock()
	return a.fc.ids[kind].str(n)
}

func (a *coveAdapter) back(sc stash.Scene) stash.Scene {
	sc.ID = a.model("video", sc.ID)
	sc.Files = slices.Clone(sc.Files)
	for i := range sc.Files {
		sc.Files[i].ID = a.model("file", sc.Files[i].ID)
	}
	sc.Tags = slices.Clone(sc.Tags)
	for i := range sc.Tags {
		sc.Tags[i].ID = a.model("tag", sc.Tags[i].ID)
	}
	sc.Performers = slices.Clone(sc.Performers)
	for i := range sc.Performers {
		sc.Performers[i].ID = a.model("performer", sc.Performers[i].ID)
	}
	if sc.Studio != nil {
		st := *sc.Studio
		st.ID = a.model("studio", st.ID)
		sc.Studio = &st
	}
	return sc
}

func (a *coveAdapter) update(u *stash.SceneUpdate) *stash.SceneUpdate {
	if u == nil {
		return nil
	}
	out := *u
	out.ID = a.num("video", u.ID)
	out.TagIDs = a.nums("tag", u.TagIDs)
	out.PerformerIDs = a.nums("performer", u.PerformerIDs)
	if u.StudioID != nil && *u.StudioID != "" {
		s := a.num("studio", *u.StudioID)
		out.StudioID = &s
	}
	if u.PrimaryFileID != nil {
		s := a.num("file", *u.PrimaryFileID)
		out.PrimaryFileID = &s
	}
	return &out
}

func (a *coveAdapter) FullSyncOnly() string { return a.s.FullSyncOnly() }

func (a *coveAdapter) UsableFolder(ctx context.Context, dir string) (string, error) {
	return a.s.UsableFolder(ctx, dir)
}

func (a *coveAdapter) FolderNames(ctx context.Context, dir string) ([]string, error) {
	return a.s.FolderNames(ctx, dir)
}

func (a *coveAdapter) OnDisk(ctx context.Context, p string) (bool, error) { return a.s.OnDisk(ctx, p) }

func (a *coveAdapter) ServerBackup(ctx context.Context) (server.BackupInfo, error) {
	return a.s.ServerBackup(ctx)
}

func (a *coveAdapter) ServerVersion(ctx context.Context) (stash.ServerVersion, error) {
	return a.s.ServerVersion(ctx)
}

func (a *coveAdapter) LibraryStats(ctx context.Context) (stash.LibraryStats, error) {
	return a.s.LibraryStats(ctx)
}

func (a *coveAdapter) FindScene(ctx context.Context, id string) (*stash.Scene, bool, error) {
	sc, ok, err := a.s.FindScene(ctx, a.num("video", id))
	if sc != nil {
		b := a.back(*sc)
		sc = &b
	}
	return sc, ok, err
}

func (a *coveAdapter) FindScenes(ctx context.Context, filter stash.SceneFilter, page, perPage int) ([]stash.Scene, int, error) {
	scs, n, err := a.s.FindScenes(ctx, filter, page, perPage)
	for i := range scs {
		scs[i] = a.back(scs[i])
	}
	return scs, n, err
}

func (a *coveAdapter) FindDuplicateScenes(ctx context.Context, distance int, durationDiff float64, filter *stash.SceneFilter) ([][]stash.Scene, error) {
	gs, err := a.s.FindDuplicateScenes(ctx, distance, durationDiff, filter)
	for _, g := range gs {
		for i := range g {
			g[i] = a.back(g[i])
		}
	}
	return gs, err
}

func (a *coveAdapter) FindPerformers(ctx context.Context, f stash.PerformerFilter, page, perPage int) ([]stash.Performer, int, error) {
	return a.s.FindPerformers(ctx, f, page, perPage)
}

func (a *coveAdapter) FindStudios(ctx context.Context, f stash.StudioFilter, page, perPage int) ([]stash.Studio, int, error) {
	return a.s.FindStudios(ctx, f, page, perPage)
}

func (a *coveAdapter) MoveFiles(ctx context.Context, fileIDs []string, to stash.MoveTarget) error {
	return a.s.MoveFiles(ctx, a.nums("file", fileIDs), to)
}

func (a *coveAdapter) DeleteFiles(ctx context.Context, fileIDs ...string) error {
	return a.s.DeleteFiles(ctx, a.nums("file", fileIDs)...)
}

func (a *coveAdapter) MergeScenes(ctx context.Context, dest string, sources []string, values *stash.SceneUpdate, opts stash.MergeOptions) error {
	return a.s.MergeScenes(ctx, a.num("video", dest), a.nums("video", sources), a.update(values), opts)
}

func (a *coveAdapter) SetPrimaryFile(ctx context.Context, sceneID, fileID string) error {
	return a.s.SetPrimaryFile(ctx, a.num("video", sceneID), a.num("file", fileID))
}

func (a *coveAdapter) UpdateScene(ctx context.Context, u stash.SceneUpdate) error {
	return a.s.UpdateScene(ctx, *a.update(&u))
}

func (a *coveAdapter) ClearSceneFields(ctx context.Context, id string, fields ...string) error {
	return a.s.ClearSceneFields(ctx, a.num("video", id), fields...)
}

func (a *coveAdapter) AddSceneTags(ctx context.Context, tagIDs []string, sceneIDs ...string) error {
	return a.s.AddSceneTags(ctx, a.nums("tag", tagIDs), a.nums("video", sceneIDs)...)
}

func (a *coveAdapter) RemoveSceneTags(ctx context.Context, tagIDs []string, sceneIDs ...string) error {
	return a.s.RemoveSceneTags(ctx, a.nums("tag", tagIDs), a.nums("video", sceneIDs)...)
}

func (a *coveAdapter) EnsureTag(ctx context.Context, name string) (string, error) {
	id, err := a.s.EnsureTag(ctx, name)
	return a.model("tag", id), err
}

func (a *coveAdapter) FindTagIDByName(ctx context.Context, name string) (string, bool, error) {
	id, ok, err := a.s.FindTagIDByName(ctx, name)
	return a.model("tag", id), ok, err
}

func (a *coveAdapter) FindTagIDByAlias(ctx context.Context, alias string) (string, bool, error) {
	id, ok, err := a.s.FindTagIDByAlias(ctx, alias)
	return a.model("tag", id), ok, err
}

func (a *coveAdapter) StashBoxes(ctx context.Context) ([]stash.StashBox, error) {
	return a.s.StashBoxes(ctx)
}

func (a *coveAdapter) ScrapeMultiScenes(ctx context.Context, endpoint string, ids []string) ([][]stash.ScrapedScene, error) {
	return a.s.ScrapeMultiScenes(ctx, endpoint, a.nums("video", ids))
}

func (a *coveAdapter) ScrapeSceneURL(ctx context.Context, url string) (stash.ScrapedScene, bool, error) {
	return a.s.ScrapeSceneURL(ctx, url)
}

func (a *coveAdapter) MetadataIdentify(ctx context.Context, o stash.IdentifyOptions) (string, error) {
	return a.s.MetadataIdentify(ctx, o)
}

func (a *coveAdapter) MetadataGenerate(ctx context.Context, o stash.GenerateOptions) (string, error) {
	return a.s.MetadataGenerate(ctx, o)
}

func (a *coveAdapter) FindJob(ctx context.Context, id string) (*stash.Job, bool, error) {
	return a.s.FindJob(ctx, id)
}

func (a *coveAdapter) DownloadVerifiedBackup(ctx context.Context, o stash.BackupOptions, dir string) (stash.BackupManifest, error) {
	return a.s.DownloadVerifiedBackup(ctx, o, dir)
}

func (a *coveAdapter) RunPluginOperation(ctx context.Context, id string, args map[string]any) (json.RawMessage, error) {
	return a.s.RunPluginOperation(ctx, id, args)
}

// sessionsOnCove makes the session generators run the product on the fake
// Cove; CUSTODIAN_SESSIONS_COVE does the same from the environment.
var sessionsOnCove bool

// sessionServer is the server the product talks to in a session: fakeStash
// itself, or the fake Cove serving its scenes.
func sessionServer(t *testing.T, f *fakeStash, c *stash.Client, seed uint64) server.Server {
	if !sessionsOnCove && os.Getenv("CUSTODIAN_SESSIONS_COVE") == "" {
		return c
	}
	return newFakeCove(t, f, seed).client()
}
