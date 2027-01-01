package coveserver

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Anastylosis/Custodian/internal/server"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

// creators caches the performer and studio lists one paged read walks
// through: Cove hands them out whole, custodian asks page by page.
type creators struct {
	mu         sync.Mutex
	performers []stash.Performer
	studios    []stash.Studio
}

// FindPerformers pages through every performer, oldest first. The list is
// read from Cove on page 1 and served from it after. Only the empty filter
// is supported.
func (s *Server) FindPerformers(ctx context.Context, filter stash.PerformerFilter, page, perPage int) ([]stash.Performer, int, error) {
	if !reflect.ValueOf(filter).IsZero() {
		return nil, 0, errors.New("cove: a performer filter is not supported")
	}
	s.creators.mu.Lock()
	defer s.creators.mu.Unlock()
	if page <= 1 || s.creators.performers == nil {
		ps, err := s.c.FindAllPerformers(ctx, cove.PerformerFilter{})
		if err != nil {
			return nil, 0, err
		}
		all := make([]stash.Performer, 0, len(ps))
		for _, p := range ps {
			out := stash.Performer{ID: strconv.Itoa(p.ID), Name: p.Name, Disambiguation: deref(p.Disambiguation), Aliases: p.Aliases, StashIDs: stashIDs(p.RemoteIDs)}
			if p.Gender != nil {
				out.Gender = string(*p.Gender)
			}
			all = append(all, out)
		}
		s.creators.performers = all
	}
	return pageOf(s.creators.performers, page, perPage), len(s.creators.performers), nil
}

// FindStudios pages through every studio, as FindPerformers does.
func (s *Server) FindStudios(ctx context.Context, filter stash.StudioFilter, page, perPage int) ([]stash.Studio, int, error) {
	if !reflect.ValueOf(filter).IsZero() {
		return nil, 0, errors.New("cove: a studio filter is not supported")
	}
	s.creators.mu.Lock()
	defer s.creators.mu.Unlock()
	if page <= 1 || s.creators.studios == nil {
		ss, err := s.c.FindAllStudios(ctx, cove.StudioFilter{})
		if err != nil {
			return nil, 0, err
		}
		all := make([]stash.Studio, 0, len(ss))
		for _, st := range ss {
			out := stash.Studio{ID: strconv.Itoa(st.ID), Name: st.Name, Aliases: st.Aliases, StashIDs: stashIDs(st.RemoteIDs)}
			if st.ParentID != nil {
				out.ParentStudio = &stash.Studio{ID: strconv.Itoa(*st.ParentID), Name: deref(st.ParentName)}
			}
			all = append(all, out)
		}
		s.creators.studios = all
	}
	return pageOf(s.creators.studios, page, perPage), len(s.creators.studios), nil
}

func pageOf[T any](all []T, page, perPage int) []T {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		return slices.Clone(all)
	}
	start := (page - 1) * perPage
	if start >= len(all) {
		return nil
	}
	return slices.Clone(all[start:min(start+perPage, len(all))])
}

// metadataServer checks that Cove is configured for endpoint: Cove quietly
// answers "no match" for a server it does not have, which would read as an
// answer.
func (s *Server) metadataServer(ctx context.Context, endpoint string) error {
	ms, err := s.c.MetadataServers(ctx)
	if err != nil {
		return fmt.Errorf("cove: reading the metadata servers: %w", err)
	}
	if len(ms) == 0 {
		return errors.New("cove: Cove has no metadata server configured; add the stash-box (with its API key) to Cove's metadata servers")
	}
	var have []string
	for _, m := range ms {
		if m.Endpoint == endpoint {
			return nil
		}
		have = append(have, m.Endpoint)
	}
	return fmt.Errorf("cove: Cove has no metadata server %s (it has %s)", endpoint, strings.Join(have, ", "))
}

// ScrapeMultiScenes asks the metadata server Cove has configured for
// endpoint about each video, through Cove. A video linked to entries on that
// endpoint gets those entries, fetched by id; any other gets what a
// fingerprint search finds. A video Cove no longer has fails the call, as on
// Stash, with an error matching server.ErrSceneGone.
func (s *Server) ScrapeMultiScenes(ctx context.Context, endpoint string, sceneIDs []string) ([][]stash.ScrapedScene, error) {
	if err := s.metadataServer(ctx, endpoint); err != nil {
		return nil, err
	}
	ids, err := intIDs("video", sceneIDs)
	if err != nil {
		return nil, err
	}
	vs, err := s.videos(ctx, ids)
	if err != nil {
		return nil, err
	}
	var remote []string
	for i, v := range vs {
		if v == nil {
			return nil, fmt.Errorf("cove: scene with id %d not found: %w", ids[i], server.ErrSceneGone)
		}
		for _, r := range v.RemoteIDs {
			if r.Endpoint == endpoint && !slices.Contains(remote, r.RemoteID) {
				remote = append(remote, r.RemoteID)
			}
		}
	}
	byID := map[string]cove.MetadataServerVideo{}
	if len(remote) > 0 {
		ms, err := s.c.FetchMetadataServerVideos(ctx, endpoint, remote)
		if err != nil {
			return nil, fmt.Errorf("cove: looking up %d entries on %s: %w", len(remote), endpoint, err)
		}
		for _, m := range ms {
			byID[m.ID] = m
		}
	}
	out := make([][]stash.ScrapedScene, len(vs))
	for i, v := range vs {
		linked := false
		for _, r := range v.RemoteIDs {
			if r.Endpoint != endpoint {
				continue
			}
			linked = true
			if m, ok := byID[r.RemoteID]; ok {
				out[i] = append(out[i], scrapedFromMatch(m))
			}
		}
		if linked {
			continue
		}
		ms, err := s.c.SearchVideoMetadataServer(ctx, v.ID, cove.MetadataSearch{Endpoint: endpoint})
		if err != nil {
			return nil, fmt.Errorf("cove: searching %s for video %d: %w", endpoint, v.ID, err)
		}
		for _, m := range ms {
			out[i] = append(out[i], scrapedFromMatch(m))
		}
	}
	return out, nil
}

func scrapedFromMatch(m cove.MetadataServerVideo) stash.ScrapedScene {
	sc := stash.ScrapedScene{
		Title: deref(m.Title), Code: deref(m.Code), Date: deref(m.Date), Details: deref(m.Details),
		Director: deref(m.Director), Image: deref(m.ImageURL), URLs: m.URLs, RemoteSiteID: m.ID,
	}
	if m.Duration != nil {
		sc.Duration = *m.Duration
	}
	if n := deref(m.StudioName); n != "" {
		sc.Studio = &stash.ScrapedStudio{Name: n}
	}
	if st := m.StudioCandidate; st != nil && sc.Studio != nil {
		sc.Studio.RemoteSiteID, sc.Studio.StoredID = st.RemoteID, localID(st.LocalID)
	}
	if len(m.PerformerCandidates) > 0 {
		for _, p := range m.PerformerCandidates {
			sc.Performers = append(sc.Performers, stash.ScrapedPerformer{
				Name: p.Name, Disambiguation: deref(p.Disambiguation), Gender: deref(p.Gender),
				Aliases: strings.Join(p.Aliases, ", "), RemoteSiteID: p.RemoteID, StoredID: localID(p.LocalID),
			})
		}
	} else {
		for _, p := range m.PerformerNames {
			sc.Performers = append(sc.Performers, stash.ScrapedPerformer{Name: p})
		}
	}
	for _, f := range m.Fingerprints {
		if f.Duration != nil {
			out := stash.ScrapedFingerprint{Algorithm: f.Algorithm, Hash: f.Hash, Duration: *f.Duration, Submissions: 1}
			if f.Submissions != nil {
				out.Submissions = *f.Submissions
			}
			sc.Fingerprints = append(sc.Fingerprints, out)
		}
	}
	for _, t := range m.TagNames {
		sc.Tags = append(sc.Tags, stash.ScrapedTag{Name: t})
	}
	return sc
}

func localID(id *int) string {
	if id == nil {
		return ""
	}
	return strconv.Itoa(*id)
}

func stashIDs(rs []cove.RemoteID) []stash.StashID {
	var out []stash.StashID
	for _, r := range rs {
		out = append(out, stash.StashID{Endpoint: r.Endpoint, ID: r.RemoteID})
	}
	return out
}

// ScrapeSceneURL has Cove scrape a page with the first of its video scrapers
// that takes the URL. No scraper, or nothing read, is not found.
func (s *Server) ScrapeSceneURL(ctx context.Context, url string) (stash.ScrapedScene, bool, error) {
	v, err := s.c.ScrapeVideoURL(ctx, url)
	if errors.Is(err, cove.ErrNotFound) {
		return stash.ScrapedScene{}, false, nil
	}
	if err != nil {
		return stash.ScrapedScene{}, false, err
	}
	sc := stash.ScrapedScene{
		Title: v.Title, Code: v.Code, Date: v.Date, Details: v.Details, Director: v.Director,
		URLs: v.URLs, RemoteSiteID: v.RemoteSiteID,
	}
	if v.StudioName != "" {
		sc.Studio = &stash.ScrapedStudio{Name: v.StudioName}
	}
	for _, p := range v.PerformerNames {
		sc.Performers = append(sc.Performers, stash.ScrapedPerformer{Name: p})
	}
	for _, t := range v.TagNames {
		sc.Tags = append(sc.Tags, stash.ScrapedTag{Name: t})
	}
	return sc, true, nil
}

// MetadataIdentify starts Cove's identify job for the videos, against the
// given metadata server endpoints. Cove's own identify settings decide what
// counts as a match and what is written.
func (s *Server) MetadataIdentify(ctx context.Context, opts stash.IdentifyOptions) (string, error) {
	if len(opts.Paths) > 0 {
		return "", errors.New("cove: identify by path is not supported; name the videos")
	}
	if len(opts.Sources) == 0 {
		return "", errors.New("cove: identify needs a metadata server endpoint as its source")
	}
	for _, src := range opts.Sources {
		if err := s.metadataServer(ctx, src); err != nil {
			return "", err
		}
	}
	ids, err := intIDs("video", opts.SceneIDs)
	if err != nil {
		return "", err
	}
	job, err := s.c.StartIdentify(ctx, cove.IdentifyOptions{VideoIDs: ids, Sources: opts.Sources})
	if err != nil {
		return "", err
	}
	s.wrote(ids...)
	return job, nil
}

// MetadataGenerate generates phashes for the videos; nothing else custodian
// asks of Stash's generate task is supported.
func (s *Server) MetadataGenerate(ctx context.Context, opts stash.GenerateOptions) (string, error) {
	other := opts
	other.Phashes, other.SceneIDs = false, nil
	if !opts.Phashes || !generateEmpty(other) {
		return "", errors.New("cove: only generating phashes for given videos is supported")
	}
	ids, err := intIDs("video", opts.SceneIDs)
	if err != nil {
		return "", err
	}
	job, err := s.c.StartGenerate(ctx, cove.GenerateOptions{VideoIDs: ids, Phashes: true})
	if err != nil {
		return "", err
	}
	s.wrote(ids...)
	return job, nil
}

func generateEmpty(o stash.GenerateOptions) bool {
	return !o.Covers && !o.Sprites && !o.Previews && !o.ImagePreviews && !o.Markers && !o.Transcodes &&
		!o.ForceTranscodes && !o.InteractiveHeatmapsSpeeds && !o.ImagePhashes && !o.ImageThumbnails &&
		!o.ClipPreviews && !o.Overwrite && len(o.Paths) == 0
}

func stamp(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(time.RFC3339)
	return &s
}

// FindJob reads a Cove job in Stash's terms. The description carries Cove's
// summary of the outcome ("Researched 2 videos: 1 applied, …").
func (s *Server) FindJob(ctx context.Context, id string) (*stash.Job, bool, error) {
	j, err := s.c.GetJob(ctx, id)
	if errors.Is(err, cove.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := &stash.Job{ID: j.ID, Description: j.Description, Error: j.Error, StartTime: stamp(j.StartedAt), EndTime: stamp(j.CompletedAt)}
	if j.SubTask != "" {
		out.Description = strings.TrimSpace(strings.TrimSuffix(j.Description, ":") + ": " + j.SubTask)
	}
	p := j.Progress
	out.Progress = &p
	switch j.Status {
	case "completed":
		out.Status = stash.JobFinished
	case "failed":
		out.Status = stash.JobFailed
	case "cancelled":
		out.Status = stash.JobCancelled
	case "running":
		out.Status = stash.JobRunning
	default:
		out.Status = stash.JobReady
	}
	return out, true, nil
}
