package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/shared/jobs"
	stash "github.com/Anastylosis/stash-go"
)

// memServer is a media server in memory whose library is a real folder, so
// that a whole run from sync to undo can be made through the tools.
type memServer struct {
	server.Server // nil: a call the fake does not know panics
	lib           string

	mu     sync.Mutex
	scenes map[string]stash.Scene
	writes []string
	// before runs ahead of every write, without the lock.
	before func(op string)
	down   error
	// onVersion is asked first by every tool that needs the server.
	onVersion func()
	urls      map[string]stash.ScrapedScene
	multi     map[string][]stash.ScrapedScene
	asked     int
	// hang leaves the stash-box silent until the caller gives up.
	hang bool
}

func (s *memServer) disk(p string) string {
	return filepath.Join(s.lib, filepath.FromSlash(strings.TrimPrefix(p, "/data")))
}

func (s *memServer) write(op string) {
	if s.before != nil {
		s.before(op)
	}
	s.mu.Lock()
	s.writes = append(s.writes, op)
	s.mu.Unlock()
}

func (s *memServer) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(s.scenes)
	return strings.ReplaceAll(string(b), ":[]", ":null")
}

func (s *memServer) edit(id string, change func(*stash.Scene)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scenes[id]
	change(&sc)
	s.scenes[id] = sc
}

func (s *memServer) ServerVersion(context.Context) (stash.ServerVersion, error) {
	if s.onVersion != nil {
		s.onVersion()
	}
	return stash.ServerVersion{Version: "v0.32.0"}, s.down
}

func (s *memServer) LibraryStats(context.Context) (stash.LibraryStats, error) {
	return stash.LibraryStats{SceneCount: len(s.scenes)}, nil
}

func (s *memServer) FindScene(_ context.Context, id string) (*stash.Scene, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	sc, ok := s.scenes[id]
	sc.Files = slices.Clone(sc.Files)
	sc.Tags = slices.Clone(sc.Tags)
	return &sc, ok, nil
}

func (s *memServer) FindScenes(_ context.Context, f stash.SceneFilter, page, perPage int) ([]stash.Scene, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []stash.Scene
	for _, sc := range s.scenes {
		if f.PathContains == "" || slices.ContainsFunc(sc.Files, func(x stash.File) bool { return strings.Contains(x.Path, f.PathContains) }) {
			sc.Files = slices.Clone(sc.Files)
			out = append(out, sc)
		}
	}
	slices.SortFunc(out, func(a, b stash.Scene) int { return cmp.Compare(a.ID, b.ID) })
	if page > 1 {
		return nil, len(out), nil
	}
	return out, len(out), nil
}

func (s *memServer) FindDuplicateScenes(context.Context, int, float64, *stash.SceneFilter) ([][]stash.Scene, error) {
	return nil, nil
}

func (s *memServer) FindPerformers(context.Context, stash.PerformerFilter, int, int) ([]stash.Performer, int, error) {
	return []stash.Performer{{ID: "p1", Name: "Hester Prynne"}}, 1, nil
}

func (s *memServer) FindStudios(context.Context, stash.StudioFilter, int, int) ([]stash.Studio, int, error) {
	return []stash.Studio{{ID: "s1", Name: "Scarlet"}}, 1, nil
}

func (s *memServer) MoveFiles(_ context.Context, ids []string, to stash.MoveTarget) error {
	s.write("move")
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sc := range s.scenes {
		sc.Files = slices.Clone(sc.Files)
		for i, f := range sc.Files {
			if !slices.Contains(ids, f.ID) {
				continue
			}
			name := cmp.Or(to.Basename, f.Basename)
			dst := path.Join(to.Folder, name)
			if _, err := os.Stat(s.disk(dst)); err == nil {
				return fmt.Errorf("%s exists", dst)
			}
			if err := os.MkdirAll(filepath.Dir(s.disk(dst)), 0o755); err != nil {
				return err
			}
			if err := os.Rename(s.disk(f.Path), s.disk(dst)); err != nil {
				return err
			}
			sc.Files[i].Path, sc.Files[i].Basename = dst, name
		}
		s.scenes[id] = sc
	}
	return nil
}

func (s *memServer) SetPrimaryFile(_ context.Context, scene, file string) error {
	s.write("primary")
	s.edit(scene, func(sc *stash.Scene) {
		sc.Files = slices.Clone(sc.Files)
		i := slices.IndexFunc(sc.Files, func(f stash.File) bool { return f.ID == file })
		sc.Files[0], sc.Files[i] = sc.Files[i], sc.Files[0]
	})
	return nil
}

func (s *memServer) UpdateScene(_ context.Context, u stash.SceneUpdate) error {
	s.write("update")
	s.edit(u.ID, func(sc *stash.Scene) {
		for _, f := range []struct {
			to   *string
			from *string
		}{{&sc.Title, u.Title}, {&sc.Date, u.Date}, {&sc.Details, u.Details}, {&sc.Director, u.Director}, {&sc.Code, u.Code}} {
			if f.from != nil {
				*f.to = *f.from
			}
		}
		if u.URLs != nil {
			sc.URLs = u.URLs
		}
		if u.TagIDs != nil {
			sc.Tags = nil
			for _, id := range u.TagIDs {
				sc.Tags = append(sc.Tags, stash.Tag{ID: id, Name: strings.TrimPrefix(id, "tag:")})
			}
		}
		if u.PerformerIDs != nil {
			sc.Performers = nil
			for _, id := range u.PerformerIDs {
				name := "Pearl Prynne"
				if id == "p1" {
					name = "Hester Prynne"
				}
				sc.Performers = append(sc.Performers, stash.Performer{ID: id, Name: name})
			}
		}
		if u.StashIDs != nil {
			sc.StashIDs = u.StashIDs
		}
		if u.StudioID != nil {
			sc.Studio = &stash.Studio{ID: *u.StudioID, Name: "Scarlet"}
		}
	})
	return nil
}

func (s *memServer) ClearSceneFields(_ context.Context, id string, fields ...string) error {
	s.write("clear")
	s.edit(id, func(sc *stash.Scene) {
		for _, f := range fields {
			switch f {
			case "title":
				sc.Title = ""
			case "date":
				sc.Date = ""
			case "director":
				sc.Director = ""
			case "details":
				sc.Details = ""
			case "urls":
				sc.URLs = nil
			case "performer_ids":
				sc.Performers = nil
			case "stash_ids":
				sc.StashIDs = nil
			case "studio_id":
				sc.Studio = nil
			case "tag_ids":
				sc.Tags = nil
			}
		}
	})
	return nil
}

func (s *memServer) tag(op string, tags, scenes []string) error {
	s.write(op)
	for _, id := range scenes {
		s.edit(id, func(sc *stash.Scene) {
			sc.Tags = slices.DeleteFunc(slices.Clone(sc.Tags), func(t stash.Tag) bool { return slices.Contains(tags, t.ID) })
			if op == "tag" {
				for _, t := range tags {
					sc.Tags = append(sc.Tags, stash.Tag{ID: t, Name: strings.TrimPrefix(t, "tag:")})
				}
			}
		})
	}
	return nil
}

func (s *memServer) AddSceneTags(_ context.Context, tags []string, scenes ...string) error {
	return s.tag("tag", tags, scenes)
}

func (s *memServer) RemoveSceneTags(_ context.Context, tags []string, scenes ...string) error {
	return s.tag("untag", tags, scenes)
}

func (s *memServer) EnsureTag(_ context.Context, name string) (string, error) {
	return "tag:" + name, nil
}

func (s *memServer) FindTagIDByName(_ context.Context, name string) (string, bool, error) {
	return "tag:" + name, true, nil
}

func (s *memServer) FindTagIDByAlias(context.Context, string) (string, bool, error) {
	return "", false, nil
}

func (s *memServer) DownloadVerifiedBackup(_ context.Context, _ stash.BackupOptions, dir string) (stash.BackupManifest, error) {
	s.write("backup")
	name := "backup.sqlite"
	return stash.BackupManifest{File: name, Bytes: 1}, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600)
}

func (s *memServer) StashBoxes(context.Context) ([]stash.StashBox, error) {
	return []stash.StashBox{{Name: "box", Endpoint: "https://box.example/graphql"}}, nil
}

func (s *memServer) ScrapeSceneURL(_ context.Context, url string) (stash.ScrapedScene, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, ok := s.urls[url]
	return sc, ok, nil
}

func (s *memServer) ScrapeMultiScenes(ctx context.Context, _ string, ids []string) ([][]stash.ScrapedScene, error) {
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]stash.ScrapedScene
	for _, id := range ids {
		out = append(out, s.multi[id])
	}
	return out, nil
}

func (s *memServer) MetadataIdentify(_ context.Context, o stash.IdentifyOptions) (string, error) {
	s.write("identify")
	for _, id := range o.SceneIDs {
		s.edit(id, func(sc *stash.Scene) {
			sc.StashIDs = append(sc.StashIDs, stash.StashID{Endpoint: o.Sources[0], ID: "r" + id})
		})
	}
	return "7", nil
}

func (s *memServer) FindJob(context.Context, string) (*stash.Job, bool, error) {
	return &stash.Job{ID: "7", Status: stash.JobFinished}, true, nil
}

// memCove is the same as Cove would be: no renaming, folders that exist only,
// full syncs, and backups on its own disk.
type memCove struct{ *memServer }

func (s memCove) FullSyncOnly() string { return "Cove does not count a move as an update" }

func (s memCove) UsableFolder(_ context.Context, dir string) (string, error) {
	if _, err := os.Stat(s.disk(dir)); err != nil {
		return dir + " does not exist", nil
	}
	return "", nil
}

func (s memCove) FolderNames(_ context.Context, dir string) (names []string, _ error) {
	entries, err := os.ReadDir(s.disk(dir))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

func (s memCove) MoveFiles(ctx context.Context, ids []string, to stash.MoveTarget) error {
	if to.Basename != "" {
		s.mu.Lock()
		same := false
		for _, sc := range s.scenes {
			for _, f := range sc.Files {
				same = same || slices.Contains(ids, f.ID) && f.Basename == to.Basename
			}
		}
		s.mu.Unlock()
		if !same {
			return errors.New("Cove cannot rename")
		}
	}
	if _, err := os.Stat(s.disk(to.Folder)); err != nil {
		return errors.New("no such folder")
	}
	return s.memServer.MoveFiles(ctx, ids, to)
}

func (s memCove) DownloadVerifiedBackup(context.Context, stash.BackupOptions, string) (stash.BackupManifest, error) {
	return stash.BackupManifest{}, errors.New("Cove has no download")
}

func (s memCove) ServerBackup(context.Context) (server.BackupInfo, error) {
	s.write("backup")
	return server.BackupInfo{Path: "/config/backup.zip", Bytes: 9, Timestamp: "2026-01-01T00:00:00Z"}, nil
}

// put adds a scene with one file of size bytes, and the file itself.
func (s *memServer) put(t *testing.T, id, p string, size int, change func(*stash.Scene)) {
	t.Helper()
	s.file(t, p, strings.Repeat("x", size))
	sc := stash.Scene{ID: id, UpdatedAt: "2026-01-01T00:00:0" + id[:1] + "Z", Files: []stash.File{{
		ID: "f" + id, Path: p, Basename: path.Base(p), Size: int64(size), Width: 1920, Height: 1080, Duration: 600, BitRate: int64(size) * 1000, VideoCodec: "h264",
		Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "00000000000000" + id}},
	}}}
	if change != nil {
		change(&sc)
	}
	s.scenes[id] = sc
}

func (s *memServer) file(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.disk(p)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.disk(p), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const boxEndpoint = "https://box.example/graphql"

func sameEntry(sc *stash.Scene) {
	sc.StashIDs = []stash.StashID{{Endpoint: boxEndpoint, ID: "market-day"}}
}

// newMCPWorld is a library with two pairs of duplicates, on Stash or on Cove,
// and a server that is allowed the groups named.
func newMCPWorld(t *testing.T, cove bool, change func(*mcpConfig), allow ...string) (*mcpLab, *memServer) {
	t.Helper()
	dir := t.TempDir()
	s := &memServer{lib: filepath.Join(dir, "lib"), scenes: map[string]stash.Scene{}, urls: map[string]stash.ScrapedScene{}, multi: map[string][]stash.ScrapedScene{}}
	s.put(t, "10", "/data/keep/Market Day.mp4", 900, sameEntry)
	s.put(t, "11", "/data/tmp/market-small.mp4", 400, func(sc *stash.Scene) {
		sameEntry(sc)
		sc.Title, sc.Director = "Market Day", "Hester Prynne"
		sc.URLs = []string{"https://shop.example/market-day"}
	})
	s.file(t, "/data/tmp/market-small.en.srt", "1\n00:00:01,000 --> 00:00:02,000\nhello\n")
	s.put(t, "20", "/data/keep/Pier.mp4", 800, func(sc *stash.Scene) {
		sc.StashIDs = []stash.StashID{{Endpoint: boxEndpoint, ID: "pier"}}
	})
	s.put(t, "21", "/data/tmp/pier-small.mp4", 300, func(sc *stash.Scene) {
		sc.StashIDs = []stash.StashID{{Endpoint: boxEndpoint, ID: "pier"}}
	})
	if err := os.MkdirAll(s.disk("/data/quarantine"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Stash:      config.Stash{URL: "http://stash.test"},
		Quarantine: config.Quarantine{Dir: "/data/quarantine", Tag: "to-delete", MistagTag: "check", BackupDir: filepath.Join(dir, "backups")},
		Sidecars:   config.SidecarsConfig{Enabled: true, Access: "local", Extensions: []string{"srt"}, PathMap: []config.PathMapRule{{Stash: "/data", Local: s.lib}}},
		MCP:        config.MCP{Allow: allow},
	}
	var srv server.Server = s
	if cove {
		cfg.Stash, cfg.Cove = config.Stash{}, config.Cove{URL: "http://cove.test"}
		srv = memCove{s}
	}
	lab := &mcpLab{cfg: mcpConfig{cfg: cfg, ledger: filepath.Join(dir, "data", "l.sqlite"), version: "test",
		connect: func(*config.Config) (server.Server, error) { return srv, nil }}}
	if change != nil {
		change(&lab.cfg)
	}
	lab.session = connectMCP(t, lab.cfg)
	return lab, s
}

// run calls a tool that answers with a job and wants it done.
func run[T any](t *testing.T, l *mcpLab, name string, args toolArgs) T {
	t.Helper()
	out := callInto[mcpJobOf[T]](t, l, name, args)
	if out.State != string(jobs.Done) || out.Result == nil {
		t.Fatalf("%s: %s", name, mustJSON(out))
	}
	return *out.Result
}

// ready syncs, scans and plans, by the tools.
func (l *mcpLab) ready(t *testing.T) {
	t.Helper()
	if s := run[mcpSynced](t, l, toolSync, toolArgs{}); s.Kind != "full" || s.Scenes == 0 {
		t.Fatalf("%+v", s)
	}
	if s := run[mcpScanned](t, l, toolScan, toolArgs{}); s.Verdicts["certain"].Groups != 2 {
		t.Fatalf("%+v", s)
	}
	if p := run[mcpPlan](t, l, toolPlan, toolArgs{}); !p.Stored || p.WithKeeper != 2 {
		t.Fatalf("%+v", p)
	}
}
