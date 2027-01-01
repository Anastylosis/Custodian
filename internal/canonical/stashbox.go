package canonical

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// stashBoxChunkSize is the number of scene ids sent per scrapeMultiScenes
// call — REBUILD.md's "chunks of ≤ 25 scene ids".
const stashBoxChunkSize = 25

// stashBoxDelay is the pause between chunks when Delay is unset.
const stashBoxDelay = 200 * time.Millisecond

// StashBoxSource looks up canonical durations from one stash-box, matching
// scrapeMultiScenes' answer for a scene against the stash_id the scene
// already carries for this endpoint — anything else returned for that scene
// is a different candidate the operator hasn't linked, not the canonical.
type StashBoxSource struct {
	Client   server.Server
	Endpoint string
	// Delay overrides the pause between chunks. Zero uses stashBoxDelay;
	// set to a negative value in tests to skip the wait entirely.
	Delay time.Duration
}

// Name identifies this source in a Fetch report.
func (s StashBoxSource) Name() string { return "stash-box:" + s.Endpoint }

// Identity is the (source, origin) every row from this endpoint is filed
// under.
func (s StashBoxSource) Identity() (source, origin string) { return "stash-box", s.Endpoint }

// Lookup asks the endpoint about scenes in chunks of stashBoxChunkSize,
// pausing between chunks and honouring ctx cancellation.
func (s StashBoxSource) Lookup(ctx context.Context, scenes []ledger.SceneRef) ([]ledger.Canonical, error) {
	var out []ledger.Canonical
	byID := make(map[string]ledger.SceneRef, len(scenes))
	ids := make([]string, len(scenes))
	for i, sc := range scenes {
		ids[i], byID[sc.ID] = sc.ID, sc
	}
	gone, err := s.Each(ctx, ids, func(id string, results []stash.ScrapedScene) error {
		if c, ok := matchStashBox(byID[id], s.Endpoint, results); ok {
			out = append(out, c)
		}
		return nil
	})
	if err == nil && len(gone) > 0 {
		err = &ScenesGone{IDs: gone}
	}
	return out, err
}

// Each asks the endpoint about the scenes, a chunk at a time, and hands each
// one's answers to f. It returns the scenes the server no longer has, which
// the stash-box was never asked about.
func (s StashBoxSource) Each(ctx context.Context, sceneIDs []string, f func(id string, results []stash.ScrapedScene) error) (gone []string, err error) {
	for i := 0; i < len(sceneIDs); i += stashBoxChunkSize {
		end := min(i+stashBoxChunkSize, len(sceneIDs))
		ids := sceneIDs[i:end]
		missing := map[string]bool{}
		results, err := s.Client.ScrapeMultiScenes(ctx, s.Endpoint, ids)
		if sceneNotFound(err) {
			// One scene gone from Stash fails the whole call: ask for each
			// alone, and leave out the ones Stash no longer has.
			var g []string
			results, g, err = s.oneByOne(ctx, ids)
			for _, id := range g {
				missing[id] = true
			}
			gone = append(gone, g...)
		}
		if err != nil {
			return gone, fmt.Errorf("stash-box %s: %w", s.Endpoint, err)
		}
		for j, id := range ids {
			if j >= len(results) || missing[id] {
				continue
			}
			if err := f(id, results[j]); err != nil {
				return gone, err
			}
		}
		if end >= len(sceneIDs) {
			break
		}
		if err := s.wait(ctx); err != nil {
			return gone, err
		}
	}
	return gone, nil
}

// ScenesGone names scenes the server did not have: the stash-box was never asked
// about them, so their earlier answers are not withdrawn.
type ScenesGone struct{ IDs []string }

func (e *ScenesGone) Error() string {
	return fmt.Sprintf("%d scene(s) gone from the server", len(e.IDs))
}

func (s StashBoxSource) wait(ctx context.Context) error {
	delay := s.Delay
	if delay == 0 {
		delay = stashBoxDelay
	}
	if delay < 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// richness scores how much metadata a stash-box entry carries, so that two
// entries for one scene can be ranked when their release dates tie. The
// weights are deliberately flat — this only has to separate a fleshed-out
// entry from a thin one, and an entry a stash-box merged away comes back
// with none of these at all.
func richness(r stash.ScrapedScene) int {
	n := len(r.Performers) + len(r.Tags) + len(r.URLs)
	for _, s := range []string{r.Details, r.Code, r.Director, r.Image} {
		if s != "" {
			n++
		}
	}
	if r.Studio != nil && r.Studio.Name != "" {
		n++
	}
	return n
}

// matchStashBox reports the one scraped candidate whose remote id equals
// the scene's own stash_id for endpoint — that equality is what makes it
// the canonical rather than merely a search hit. The stash_id goes on the
// row as its LookupKey, so the ledger can tell when the scene has since been
// linked to a different entry and stop reading this one back.
func matchStashBox(sc ledger.SceneRef, endpoint string, results []stash.ScrapedScene) (ledger.Canonical, bool) {
	var want string
	for _, id := range sc.StashIDs {
		if id.Endpoint == endpoint {
			want = id.StashID
			break
		}
	}
	if want == "" {
		return ledger.Canonical{}, false
	}
	for _, r := range results {
		if r.RemoteSiteID == want {
			return ledger.Canonical{
				SceneID: sc.ID, Source: "stash-box", Origin: endpoint,
				Duration: float64(r.Duration), Title: r.Title, MatchedBy: "stash_id",
				ReleaseDate: r.Date, Richness: richness(r), LookupKey: want,
			}, true
		}
	}
	return ledger.Canonical{}, false
}

// oneByOne scrapes ids singly; one Stash no longer has gets no result.
func (s StashBoxSource) oneByOne(ctx context.Context, ids []string) ([][]stash.ScrapedScene, []string, error) {
	out := make([][]stash.ScrapedScene, len(ids))
	var gone []string
	for i, id := range ids {
		r, err := s.Client.ScrapeMultiScenes(ctx, s.Endpoint, []string{id})
		if err != nil {
			if sceneNotFound(err) {
				gone = append(gone, id)
				continue
			}
			return nil, nil, err
		}
		if len(r) > 0 {
			out[i] = r[0]
		}
	}
	return out, gone, nil
}

// notFoundRe is Stash's error for a scene id it does not have — not "stash
// box not found", which is an endpoint it does not know.
var notFoundRe = regexp.MustCompile(`scene with id \S+ not found`)

func sceneNotFound(err error) bool {
	return err != nil && (errors.Is(err, server.ErrSceneGone) || notFoundRe.MatchString(err.Error()))
}
