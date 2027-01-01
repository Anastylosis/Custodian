// Package coveserver answers custodian's server.Server calls from a Cove
// server, translating Cove's videos into stash-go's scenes.
package coveserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Anastylosis/Custodian/internal/server"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

// MaxPhashDistance is the farthest Cove's duplicate search ever groups,
// whatever distance it is asked for.
const MaxPhashDistance = 16

// fullSyncReason is why every sync against Cove is full.
const fullSyncReason = "Cove does not count a file move as an update, so only a full sync sees one"

// ErrNotSupported is matched (errors.Is) by every call this backend cannot
// make.
var ErrNotSupported = errors.New("cove: not supported")

type notSupportedError struct{ op string }

func (e notSupportedError) Error() string        { return "cove: " + e.op + " is not supported" }
func (e notSupportedError) Is(target error) bool { return target == ErrNotSupported }

func notSupported(op string) error { return notSupportedError{op: op} }

// Options says how to reach and log in to Cove.
type Options struct {
	URL string
	// Username and Password log in for a session; without a username the
	// APIToken is used.
	Username, Password string
	APIToken           string
	Timeout            time.Duration
	// StaleWait is how long to wait before reading a video again that Cove
	// served from its one-second cache; 0 means 1.1 s.
	StaleWait time.Duration
}

// Server is a Cove server behind custodian's server.Server.
type Server struct {
	c *cove.Client
	// concurrency bounds the per-video GETs that fetch fingerprints.
	concurrency int
	poll        time.Duration
	// searchTimeout bounds the wait for a duplicate search.
	searchTimeout time.Duration
	staleWait     time.Duration
	followWait    time.Duration
	url           string
	recent        recent
	creators      creators
}

var (
	_ server.Server       = (*Server)(nil)
	_ server.FullSyncOnly = (*Server)(nil)
	_ server.Refresher    = (*Server)(nil)
)

// New returns a Server for o.
func New(o Options) *Server {
	opts := []cove.Option{}
	if o.Username != "" {
		opts = append(opts, cove.WithLogin(o.Username, o.Password))
	} else if o.APIToken != "" {
		opts = append(opts, cove.WithAPIToken(o.APIToken))
	}
	if o.Timeout > 0 {
		opts = append(opts, cove.WithHTTPClient(&http.Client{Timeout: o.Timeout}))
	}
	stale := o.StaleWait
	if stale <= 0 {
		stale = 1100 * time.Millisecond
	}
	return &Server{
		c:             cove.NewClient(o.URL, opts...),
		concurrency:   8,
		poll:          500 * time.Millisecond,
		searchTimeout: 30 * time.Minute,
		staleWait:     stale,
		followWait:    followWait,
		url:           strings.TrimRight(o.URL, "/"),
	}
}

// FullSyncOnly says why a sync from Cove is always full.
func (s *Server) FullSyncOnly() string { return fullSyncReason }

// ServerVersion is Cove's version, prefixed "cove " so a run record reads as Cove.
func (s *Server) ServerVersion(ctx context.Context) (stash.ServerVersion, error) {
	st, err := s.c.Status(ctx)
	if err != nil {
		return stash.ServerVersion{}, err
	}
	return stash.ServerVersion{Version: "cove " + st.Version}, nil
}

// LibraryStats maps Cove's library totals onto Stash's.
func (s *Server) LibraryStats(ctx context.Context) (stash.LibraryStats, error) {
	st, err := s.c.Stats(ctx)
	if err != nil {
		return stash.LibraryStats{}, err
	}
	return stash.LibraryStats{
		SceneCount:     st.VideoCount,
		ScenesSize:     float64(st.VideoFileSize),
		ScenesDuration: st.VideoDuration,
		PerformerCount: st.PerformerCount,
		StudioCount:    st.StudioCount,
		TagCount:       st.TagCount,
	}, nil
}

// FindScene reads one video with its fingerprints.
func (s *Server) FindScene(ctx context.Context, id string) (*stash.Scene, bool, error) {
	n, err := strconv.Atoi(id)
	if err != nil {
		return nil, false, nil
	}
	v, err := s.getVideo(ctx, n)
	if errors.Is(err, cove.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	sc := sceneFromVideo(v)
	return &sc, true, nil
}

// FindScenes reads one page of videos, then each video on it for its
// fingerprints, which Cove leaves out of lists. A video deleted in between
// is left out of the page.
func (s *Server) FindScenes(ctx context.Context, filter stash.SceneFilter, page, perPage int) ([]stash.Scene, int, error) {
	f, err := videoFilter(filter)
	if err != nil {
		return nil, 0, err
	}
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		return nil, 0, fmt.Errorf("cove: per-page %d must be positive", perPage)
	}
	// Cove serves at most cove.MaxPerPage a page; a larger page is read as
	// whole sub-pages so that page boundaries stay where the caller put them.
	sub := subPageSize(perPage)
	if sub < min(perPage, 100) {
		return nil, 0, fmt.Errorf("cove: per-page %d cannot be read in pages Cove serves (at most %d); use %d or less", perPage, cove.MaxPerPage, cove.MaxPerPage)
	}
	per := perPage / sub
	var ids []int
	total := 0
	for i := range per {
		vs, t, err := s.c.FindVideos(ctx, f, cove.ListOptions{Page: (page-1)*per + i + 1, PerPage: sub})
		if err != nil {
			return nil, 0, fmt.Errorf("cove: listing videos: %w", err)
		}
		total = t
		for _, v := range vs {
			ids = append(ids, v.ID)
		}
		if len(vs) < sub {
			break
		}
	}
	scenes, err := s.scenes(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	return scenes, total, nil
}

// subPageSize is the largest page Cove serves that divides perPage.
func subPageSize(perPage int) int {
	for k := min(perPage, cove.MaxPerPage); k > 1; k-- {
		if perPage%k == 0 {
			return k
		}
	}
	return 1
}

// videoFilter translates the filters custodian uses. Any other is refused
// rather than dropped: an ignored filter would match the whole library.
func videoFilter(f stash.SceneFilter) (cove.VideoFilter, error) {
	if f.UpdatedAfter != "" {
		return cove.VideoFilter{}, errors.New("cove: an updated_at filter is not supported — " + fullSyncReason)
	}
	var refused []string
	for _, c := range []struct {
		name string
		set  bool
	}{
		{"organized", f.Organized != nil},
		{"performer", f.PerformerName != ""},
		{"studio", f.StudioName != ""},
		{"has date", f.HasDate != nil},
		{"multi-file", f.MultiFile != nil},
		{"tags", len(f.TagNames) > 0 || len(f.ExcludeTagNames) > 0},
		{"date range", f.DateBefore != "" || f.DateAfter != ""},
	} {
		if c.set {
			refused = append(refused, c.name)
		}
	}
	if len(refused) > 0 {
		return cove.VideoFilter{}, fmt.Errorf("cove: scene filter on %s is not supported yet", strings.Join(refused, ", "))
	}
	out := cove.VideoFilter{PathIncludes: f.PathContains, HasRemoteID: f.HasStashID}
	f.PathContains, f.HasStashID = "", nil
	if !reflect.ValueOf(f).IsZero() {
		return cove.VideoFilter{}, fmt.Errorf("cove: scene filter %+v is not supported", f)
	}
	return out, nil
}

// scenes reads the videos with ids concurrently, in order. One that Cove no
// longer has is skipped; any other error stops the rest.
func (s *Server) scenes(ctx context.Context, ids []int) ([]stash.Scene, error) {
	vs, err := s.videos(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]stash.Scene, 0, len(vs))
	for _, v := range vs {
		if v != nil {
			out = append(out, sceneFromVideo(v))
		}
	}
	return out, nil
}

func (s *Server) videos(ctx context.Context, ids []int) ([]*cove.Video, error) {
	return readEach(ctx, s.concurrency, "video", ids, s.getVideo)
}

// readEach reads things one by one, several at a time; one that is gone is nil.
func readEach[T any](ctx context.Context, concurrency int, kind string, ids []int, read func(context.Context, int) (*T, error)) ([]*T, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := make([]*T, len(ids))
	next := make(chan int)
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	workers := max(1, min(concurrency, len(ids)))
	for range workers {
		wg.Go(func() {
			for i := range next {
				v, err := read(ctx, ids[i])
				switch {
				case err == nil:
					out[i] = v
				case errors.Is(err, cove.ErrNotFound):
				default:
					once.Do(func() {
						firstErr = fmt.Errorf("cove: reading %s %d: %w", kind, ids[i], err)
						cancel()
					})
				}
			}
		})
	}
feed:
	for i := range ids {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// FindDuplicateScenes runs Cove's phash duplicate search, waits for it and
// returns its groups, each video read in full. Cove groups transitively and
// never farther apart than MaxPhashDistance. Only the whole library can be
// searched: a filter is refused.
func (s *Server) FindDuplicateScenes(ctx context.Context, distance int, durationDiff float64, filter *stash.SceneFilter) (_ [][]stash.Scene, err error) {
	if filter != nil {
		return nil, errors.New("cove: a duplicate search over a scene filter is not supported")
	}
	if distance < 0 || distance > MaxPhashDistance {
		return nil, fmt.Errorf("cove: phash distance %d is outside what Cove's duplicate search allows (0 to %d)", distance, MaxPhashDistance)
	}
	switch {
	case durationDiff < 0:
		// Stash's "leave duration out"; Cove has no such switch.
		durationDiff = 1e6
	}
	started, err := s.c.StartDuplicateSearch(ctx, cove.DuplicateSearchOptions{
		MatchType:    cove.MatchPhash,
		Distance:     distance,
		DurationDiff: durationDiff,
	})
	if err != nil {
		return nil, fmt.Errorf("cove: starting the duplicate search: %w", err)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = s.c.DeleteDuplicateSearch(dctx, started.SearchID)
	}()

	wctx, cancel := context.WithTimeout(ctx, s.searchTimeout)
	defer cancel()
	if _, err := s.c.WaitJob(wctx, started.JobID, s.poll); err != nil {
		return nil, fmt.Errorf("cove: waiting for the duplicate search: %w", err)
	}
	groups, err := s.c.DuplicateGroups(ctx, started.SearchID, "")
	if err != nil {
		return nil, fmt.Errorf("cove: reading duplicate groups: %w", err)
	}

	var ids []int
	for _, g := range groups {
		ids = append(ids, g.VideoIDs()...)
	}
	vs, err := s.videos(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out [][]stash.Scene
	i := 0
	for _, g := range groups {
		var cluster []stash.Scene
		for range g.Videos {
			if vs[i] != nil {
				cluster = append(cluster, sceneFromVideo(vs[i]))
			}
			i++
		}
		if len(cluster) >= 2 {
			out = append(out, cluster)
		}
	}
	return out, nil
}

// FindTagIDByName finds a tag by name, case-insensitively.
func (s *Server) FindTagIDByName(ctx context.Context, name string) (string, bool, error) {
	return tagID(s.c.FindTagByName(ctx, name))
}

// FindTagIDByAlias finds the tag carrying alias.
func (s *Server) FindTagIDByAlias(ctx context.Context, alias string) (string, bool, error) {
	return tagID(s.c.FindTagByAlias(ctx, alias))
}

func tagID(t *cove.Tag, err error) (string, bool, error) {
	if errors.Is(err, cove.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strconv.Itoa(t.ID), true, nil
}

// SubmitFingerprints sends the videos' fingerprints to a metadata server.
func (s *Server) SubmitFingerprints(ctx context.Context, endpoint string, sceneIDs ...string) (bool, error) {
	ids, err := intIDs("video", sceneIDs)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if err := s.c.SubmitVideoFingerprints(ctx, id, endpoint); err != nil {
			return false, err
		}
	}
	return len(ids) > 0, nil
}

// StashBoxes are the metadata servers Cove is configured with.
func (s *Server) StashBoxes(ctx context.Context) ([]stash.StashBox, error) {
	ms, err := s.c.MetadataServers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]stash.StashBox, len(ms))
	for i, m := range ms {
		out[i] = stash.StashBox{Endpoint: m.Endpoint, Name: m.Name}
	}
	return out, nil
}
