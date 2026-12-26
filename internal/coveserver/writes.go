package coveserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/server"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

var (
	_ server.NoRename     = (*Server)(nil)
	_ server.ServerBackup = (*Server)(nil)
	_ server.DiskCheck    = (*Server)(nil)
)

// OnDisk looks for p on Cove's disk, not in its library.
func (s *Server) OnDisk(ctx context.Context, p string) (bool, error) {
	es, err := s.c.Browse(ctx, path.Dir(p))
	if err != nil {
		return false, fmt.Errorf("cove: looking for %s on disk: %w", p, err)
	}
	for _, e := range es {
		if !e.IsDirectory && path.Clean(e.Path) == path.Clean(p) {
			return true, nil
		}
	}
	return false, nil
}

// libraryRoots are Cove's library folders, cleaned.
func (s *Server) libraryRoots(ctx context.Context) ([]string, error) {
	fs, err := s.c.LibraryFolders(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("cove: reading the library folders: %w", err)
	}
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		if f.Path != "" {
			out = append(out, path.Clean(f.Path))
		}
	}
	return out, nil
}

func inside(p, dir string) bool {
	p, dir = path.Clean(p), path.Clean(dir)
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// UsableFolder says why dir cannot take a moved file: outside the library
// (Cove would move a file there all the same), or not there at all (Cove
// cannot create a folder). "" means it can.
func (s *Server) UsableFolder(ctx context.Context, dir string) (string, error) {
	clean := path.Clean(dir)
	if !path.IsAbs(clean) {
		return fmt.Sprintf("%s is not an absolute path on the Cove server", dir), nil
	}
	roots, err := s.libraryRoots(ctx)
	if err != nil {
		return "", err
	}
	in := false
	for _, r := range roots {
		if inside(clean, r) {
			in = true
			if clean == r {
				return "", nil
			}
		}
	}
	if !in {
		return fmt.Sprintf("%s is outside Cove's library folders (%s), and Cove would move files there without a word, so custodian does not",
			dir, strings.Join(roots, ", ")), nil
	}
	children, err := s.c.LibraryFolders(ctx, path.Dir(clean))
	var he *cove.HTTPError
	switch {
	case errors.As(err, &he) && he.StatusCode >= 400 && he.StatusCode < 500:
		return fmt.Sprintf("%s does not exist on the Cove server, and Cove cannot create a folder — create it there", dir), nil
	case err != nil:
		return "", fmt.Errorf("cove: looking for folder %s: %w", dir, err)
	}
	for _, c := range children {
		if path.Clean(c.Path) == clean {
			return "", nil
		}
	}
	return fmt.Sprintf("%s does not exist on the Cove server, and Cove cannot create a folder — create it there", dir), nil
}

// FolderNames lists the videos' and texts' files directly in dir.
func (s *Server) FolderNames(ctx context.Context, dir string) ([]string, error) {
	files, texts, err := s.folder(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(files)+len(texts))
	for _, f := range files {
		out = append(out, f.Basename)
	}
	for _, t := range texts {
		out = append(out, t.Basename)
	}
	return out, nil
}

// folderFile is a video file found in a folder, with its video.
type folderFile struct {
	cove.VideoFile
	videoID int
}

// folderText is a text file found in a folder, with its text item.
type folderText struct {
	cove.TextFile
	textID int
}

// folder lists the video files and text files directly in dir.
func (s *Server) folder(ctx context.Context, dir string) ([]folderFile, []folderText, error) {
	dir = path.Clean(dir)
	prefix := strings.TrimSuffix(dir, "/") + "/"
	vs, err := s.c.FindAllVideos(ctx, cove.VideoFilter{PathIncludes: prefix}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("cove: listing videos in %s: %w", dir, err)
	}
	var files []folderFile
	for _, v := range vs {
		for _, f := range v.Files {
			if path.Dir(f.Path) == dir {
				files = append(files, folderFile{VideoFile: f, videoID: v.ID})
			}
		}
	}
	ts, err := s.c.FindTextsByPath(ctx, prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("cove: listing texts in %s: %w", dir, err)
	}
	var texts []folderText
	for _, t := range ts {
		for _, f := range t.Files {
			if path.Dir(f.Path) == dir {
				texts = append(texts, folderText{TextFile: f, textID: t.ID})
			}
		}
	}
	return files, texts, nil
}

// MoveFiles moves files into to.Folder. Cove keeps a file's name, so a
// Basename other than the file's own is refused, as is a folder outside the
// library or not there. A file already in the folder counts as moved; one
// Cove would not move (a file of that name is there) is an error.
func (s *Server) MoveFiles(ctx context.Context, fileIDs []string, to stash.MoveTarget) error {
	ids, err := intIDs("file", fileIDs)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return errors.New("cove: move needs a file")
	}
	if to.FolderID != "" {
		return errors.New("cove: a move by folder id is not supported; give the folder path")
	}
	dir := path.Clean(to.Folder)
	reason, err := s.UsableFolder(ctx, dir)
	if err != nil {
		return err
	}
	if reason != "" {
		return fmt.Errorf("cove: not moved: %s", reason)
	}
	if to.Basename != "" {
		if len(ids) != 1 {
			return errors.New("cove: a move that names the file needs exactly one file")
		}
		cur, err := s.filePath(ctx, ids[0], to.Basename)
		if err != nil {
			return err
		}
		if path.Dir(cur) == dir {
			return nil
		}
	}
	defer s.wroteFiles(ids...)
	if _, err := s.c.MoveFiles(ctx, ids, dir); err != nil {
		if errors.Is(err, cove.ErrIncomplete) {
			return fmt.Errorf("cove: not moved into %s: Cove moved nothing — a file of the same name is there (Cove neither overwrites nor renames), or the file is missing on disk: %w", dir, err)
		}
		return fmt.Errorf("cove: moving file(s) %s into %s: %w", strings.Join(fileIDs, ", "), dir, err)
	}
	return nil
}

// filePath finds video file id, which must be named basename: Cove cannot
// rename it on the way.
func (s *Server) filePath(ctx context.Context, id int, basename string) (string, error) {
	s.recent.mu.Lock()
	vid, known := s.recent.fileVideo[id]
	s.recent.mu.Unlock()
	if known {
		if err := s.settle(ctx, vid); err != nil {
			return "", err
		}
	}
	vs, err := s.c.FindAllVideos(ctx, cove.VideoFilter{PathIncludes: "/" + basename}, nil)
	if err != nil {
		return "", fmt.Errorf("cove: looking for file %d: %w", id, err)
	}
	for i := range vs {
		for _, f := range vs[i].Files {
			if f.ID == id && f.Basename == basename {
				s.saw(&vs[i])
				return f.Path, nil
			}
		}
	}
	return "", fmt.Errorf("cove: not moved: file %d is not a video file named %s, and Cove cannot rename a file as it moves it", id, basename)
}

// DeleteFiles deletes files from their videos and from disk. Cove refuses a
// video's primary or only file.
func (s *Server) DeleteFiles(ctx context.Context, fileIDs ...string) error {
	ids, err := intIDs("file", fileIDs)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	defer s.wroteFiles(ids...)
	n, err := s.c.DeleteFiles(ctx, ids)
	switch {
	case errors.Is(err, cove.ErrConflict):
		return fmt.Errorf("cove: nothing deleted: one of files %s is its video's primary or only file, which Cove does not delete on its own: %w", strings.Join(fileIDs, ", "), err)
	case errors.Is(err, cove.ErrIncomplete):
		return fmt.Errorf("cove: deleted %d of files %s: %w", n, strings.Join(fileIDs, ", "), err)
	case err != nil:
		return fmt.Errorf("cove: deleting files %s: %w", strings.Join(fileIDs, ", "), err)
	}
	return nil
}

// MergeScenes merges the sources into destination, their files attached to
// it, and leaves destination's metadata as it was (then applies values), as
// Stash's merge does: Cove's own merge would union the sources' tags (such
// as custodian's quarantine tag) and fill empty fields.
func (s *Server) MergeScenes(ctx context.Context, destinationID string, sourceIDs []string, values *stash.SceneUpdate, _ stash.MergeOptions) error {
	dest, err := intID("video", destinationID)
	if err != nil {
		return err
	}
	srcs, err := intIDs("video", sourceIDs)
	if err != nil {
		return err
	}
	if len(srcs) == 0 {
		return errors.New("cove: merge needs a source")
	}
	if values != nil {
		if err := refuseUnrepresentable(*values); err != nil {
			return err
		}
		if values.PrimaryFileID != nil {
			return errors.New("cove: a merge that also sets the primary file is not supported; set it afterwards")
		}
	}
	before, err := s.getVideo(ctx, dest)
	if err != nil {
		return fmt.Errorf("cove: reading video %d before the merge: %w", dest, err)
	}
	want := stateOf(before)
	if values != nil {
		if want, err = want.with(*values); err != nil {
			return err
		}
	}
	merged, err := s.c.MergeVideos(ctx, dest, srcs, cove.MergeOptions{FileHandling: cove.MergeAttach, Metadata: pinned(want)})
	s.wrote(append([]int{dest}, srcs...)...)
	// The merge cannot be taken back, and may have gone through even when its
	// answer did not arrive: what Cove unioned onto the keeper (the losers'
	// quarantine tag among it, when the keeper has no tags to pin) is put back
	// whatever became of the caller's context.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restoreTimeout)
	defer cancel()
	if err != nil {
		if now, gerr := s.getVideo(rctx, dest); gerr == nil {
			_ = s.reach(rctx, dest, now, want)
		}
		return fmt.Errorf("cove: merging videos %s into %d: %w", strings.Join(sourceIDs, ", "), dest, err)
	}
	s.saw(merged)
	if err := s.reach(rctx, dest, merged, want); err != nil {
		return fmt.Errorf("cove: videos %s are merged into %d, but its metadata could not be put back (it may carry their tags, the quarantine tag among them): %w", strings.Join(sourceIDs, ", "), dest, err)
	}
	return nil
}

// restoreTimeout bounds putting a keeper's metadata back after a merge.
const restoreTimeout = 2 * time.Minute

// pinned asks the merge to keep the target's value of every field.
func pinned(w videoState) *cove.MergeMetadata {
	m := &cove.MergeMetadata{Fields: map[string]string{}}
	for _, f := range []string{"title", "code", "details", "director", "date", "studioId", "organized"} {
		m.Fields[f] = "target"
	}
	// Set even when empty: an empty list pins "none" where nil would union.
	m.TagIDs = append([]int{}, w.tags...)
	m.PerformerIDs = append([]int{}, w.performers...)
	m.URLs = append([]string{}, w.urls...)
	m.RemoteIDs = append([]cove.RemoteID{}, w.remoteIDs...)
	return m
}

// SetPrimaryFile makes fileID the video's primary file; Cove wants the
// primary the caller last saw, so it is read first.
func (s *Server) SetPrimaryFile(ctx context.Context, sceneID, fileID string) error {
	vid, err := intID("video", sceneID)
	if err != nil {
		return err
	}
	fid, err := intID("file", fileID)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		v, err := s.getVideo(ctx, vid)
		if err != nil {
			return fmt.Errorf("cove: reading video %d: %w", vid, err)
		}
		cur := v.PrimaryFile()
		if cur == nil {
			return fmt.Errorf("cove: video %d has no file", vid)
		}
		if cur.ID == fid {
			return nil
		}
		err = s.c.SetPrimaryFile(ctx, vid, fid, cur.ID)
		s.wrote(vid)
		if err == nil {
			return nil
		}
		// A stale read gives a stale expected primary: read again once.
		if !errors.Is(err, cove.ErrConflict) || attempt > 0 {
			return fmt.Errorf("cove: setting file %d as video %d's primary: %w", fid, vid, err)
		}
		if err := s.waitStale(ctx); err != nil {
			return err
		}
	}
}

// UpdateScene sets the fields update names, as Stash's sceneUpdate does:
// lists are replaced whole. A field Cove has no place for is refused.
func (s *Server) UpdateScene(ctx context.Context, update stash.SceneUpdate) error {
	if err := refuseUnrepresentable(update); err != nil {
		return err
	}
	vid, err := intID("video", update.ID)
	if err != nil {
		return err
	}
	if update.PrimaryFileID != nil {
		if err := s.SetPrimaryFile(ctx, update.ID, *update.PrimaryFileID); err != nil {
			return err
		}
	}
	cur, err := s.getVideo(ctx, vid)
	if err != nil {
		return fmt.Errorf("cove: reading video %d: %w", vid, err)
	}
	want, err := stateOf(cur).with(update)
	if err != nil {
		return err
	}
	return s.reach(ctx, vid, cur, want)
}

// ClearSceneFields empties the named fields (Stash's field names).
func (s *Server) ClearSceneFields(ctx context.Context, id string, fields ...string) error {
	if len(fields) == 0 {
		return nil
	}
	vid, err := intID("video", id)
	if err != nil {
		return err
	}
	cur, err := s.getVideo(ctx, vid)
	if err != nil {
		return fmt.Errorf("cove: reading video %d: %w", vid, err)
	}
	want := stateOf(cur)
	for _, f := range fields {
		switch f {
		case "title":
			want.title = ""
		case "code":
			want.code = ""
		case "details":
			want.details = ""
		case "director":
			want.director = ""
		case "date":
			want.date = ""
		case "studio_id":
			want.studio = 0
		case "urls":
			want.urls = nil
		case "tag_ids":
			want.tags = nil
		case "performer_ids":
			want.performers = nil
		case "stash_ids":
			want.remoteIDs = nil
		default:
			return fmt.Errorf("cove: clearing %s is not supported: Cove has no such field", f)
		}
	}
	return s.reach(ctx, vid, cur, want)
}

// AddSceneTags adds tags to each video.
func (s *Server) AddSceneTags(ctx context.Context, tagIDs []string, sceneIDs ...string) error {
	return s.eachVideo(tagIDs, sceneIDs, func(id int, tags []int) error { return s.c.AddVideoTags(ctx, id, tags...) })
}

// RemoveSceneTags removes tags from each video.
func (s *Server) RemoveSceneTags(ctx context.Context, tagIDs []string, sceneIDs ...string) error {
	return s.eachVideo(tagIDs, sceneIDs, func(id int, tags []int) error { return s.c.RemoveVideoTags(ctx, id, tags...) })
}

func (s *Server) eachVideo(tagIDs, sceneIDs []string, do func(int, []int) error) error {
	tags, err := intIDs("tag", tagIDs)
	if err != nil {
		return err
	}
	vids, err := intIDs("video", sceneIDs)
	if err != nil {
		return err
	}
	for _, v := range vids {
		err := do(v, tags)
		s.wrote(v)
		if err != nil {
			return fmt.Errorf("cove: tagging video %d: %w", v, err)
		}
	}
	return nil
}

// EnsureTag finds a tag by name, then by alias, and creates it if neither
// finds one.
func (s *Server) EnsureTag(ctx context.Context, name string) (string, error) {
	for range 2 {
		if id, ok, err := s.FindTagIDByName(ctx, name); err != nil || ok {
			return id, err
		}
		if id, ok, err := s.FindTagIDByAlias(ctx, name); err != nil || ok {
			return id, err
		}
		t, err := s.c.CreateTag(ctx, cove.TagCreate{Name: name})
		if err == nil {
			return strconv.Itoa(t.ID), nil
		}
		// Created meanwhile by someone else: find it again.
		if !errors.Is(err, cove.ErrConflict) {
			return "", err
		}
	}
	return "", fmt.Errorf("cove: tag %q could neither be found nor created", name)
}

// minBackupBytes is the least a real backup weighs: a pg_dump's header and
// schema alone are tens of KiB.
const minBackupBytes = 4 << 10

// ServerBackup has Cove dump its database on its own disk. A dump Cove
// reports as empty, or without a path, is not a backup.
func (s *Server) ServerBackup(ctx context.Context) (server.BackupInfo, error) {
	b, err := s.c.Backup(ctx)
	if err != nil {
		return server.BackupInfo{}, fmt.Errorf("cove: database backup: %w", err)
	}
	if b.Path == "" || b.SizeBytes < minBackupBytes {
		return server.BackupInfo{}, fmt.Errorf("cove: database backup reported %d bytes at %q; a pg_dump of even an empty library is several KiB, so custodian wants at least %d", b.SizeBytes, b.Path, minBackupBytes)
	}
	return server.BackupInfo{Path: b.Path, Bytes: b.SizeBytes, Timestamp: b.Timestamp}, nil
}

// DownloadVerifiedBackup is not possible: Cove writes its backup on its own
// disk and serves no download (see ServerBackup).
func (s *Server) DownloadVerifiedBackup(context.Context, stash.BackupOptions, string) (stash.BackupManifest, error) {
	return stash.BackupManifest{}, errors.New("cove: Cove has no backup download; its backup is taken on the server (ServerBackup)")
}

// waitStale outlasts Cove's one-second read cache.
func (s *Server) waitStale(ctx context.Context) error {
	t := time.NewTimer(s.staleWait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// videoState is the part of a video custodian writes.
type videoState struct {
	title, code, details, director, date string
	studio                               int
	organized                            bool
	urls                                 []string
	tags, performers                     []int
	remoteIDs                            []cove.RemoteID
}

func stateOf(v *cove.Video) videoState {
	st := videoState{
		title: deref(v.Title), code: deref(v.Code), details: deref(v.Details),
		director: deref(v.Director), date: deref(v.Date), organized: v.Organized,
		urls: slices.Clone(v.URLs), tags: tagIDsOf(v), remoteIDs: slices.Clone(v.RemoteIDs),
	}
	if v.StudioID != nil {
		st.studio = *v.StudioID
	}
	for _, p := range v.Performers {
		st.performers = append(st.performers, p.ID)
	}
	return st
}

func tagIDsOf(v *cove.Video) []int {
	out := make([]int, 0, len(v.Tags))
	for _, t := range v.Tags {
		out = append(out, t.ID)
	}
	return out
}

// refuseUnrepresentable refuses what Cove has no field for, rather than
// dropping it.
func refuseUnrepresentable(u stash.SceneUpdate) error {
	switch {
	case u.Rating100 != nil:
		return errors.New("cove: a rating is not supported: Cove keeps ratings per user")
	case len(u.GalleryIDs) > 0:
		return errors.New("cove: galleries are not supported")
	case u.CoverImage != nil:
		return errors.New("cove: setting a cover image is not supported")
	case u.ProductionDate != nil, u.Groups != nil, u.CustomFields != nil, u.PlayDuration != nil:
		return errors.New("cove: production date, groups, custom fields and play duration are not supported")
	}
	return nil
}

// with is st with update's fields set; lists replace, an empty string
// clears.
func (st videoState) with(u stash.SceneUpdate) (videoState, error) {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	set(&st.title, u.Title)
	set(&st.code, u.Code)
	set(&st.details, u.Details)
	set(&st.director, u.Director)
	set(&st.date, u.Date)
	if u.Organized != nil {
		st.organized = *u.Organized
	}
	if u.StudioID != nil {
		st.studio = 0
		if *u.StudioID != "" {
			n, err := intID("studio", *u.StudioID)
			if err != nil {
				return st, err
			}
			st.studio = n
		}
	}
	if u.URLs != nil {
		st.urls = slices.Clone(u.URLs)
	}
	if u.TagIDs != nil {
		ids, err := intIDs("tag", u.TagIDs)
		if err != nil {
			return st, err
		}
		st.tags = ids
	}
	if u.PerformerIDs != nil {
		ids, err := intIDs("performer", u.PerformerIDs)
		if err != nil {
			return st, err
		}
		st.performers = ids
	}
	if u.StashIDs != nil {
		st.remoteIDs = nil
		for _, x := range u.StashIDs {
			st.remoteIDs = append(st.remoteIDs, cove.RemoteID{Endpoint: x.Endpoint, RemoteID: x.ID})
		}
	}
	return st, nil
}

// diff names what differs between st and want, and is empty when nothing
// does; lists compare as sets.
func (st videoState) diff(want videoState) []string {
	var out []string
	for _, f := range []struct {
		name     string
		cur, new string
	}{
		{"title", st.title, want.title}, {"code", st.code, want.code}, {"details", st.details, want.details},
		{"director", st.director, want.director}, {"date", st.date, want.date},
	} {
		if f.cur != f.new {
			out = append(out, f.name)
		}
	}
	if st.studio != want.studio {
		out = append(out, "studio")
	}
	if st.organized != want.organized {
		out = append(out, "organized")
	}
	if !sameSet(st.urls, want.urls) {
		out = append(out, "urls")
	}
	if !sameSet(st.tags, want.tags) {
		out = append(out, "tags")
	}
	if !sameSet(st.performers, want.performers) {
		out = append(out, "performers")
	}
	if !sameSet(st.remoteIDs, want.remoteIDs) {
		out = append(out, "remote ids")
	}
	return out
}

func sameSet[T comparable](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	count := map[T]int{}
	for _, x := range a {
		count[x]++
	}
	for _, x := range b {
		count[x]--
		if count[x] < 0 {
			return false
		}
	}
	return true
}

// reach writes what it takes to bring video id from cur to want, then reads
// it back; a read Cove served from its cache is read again.
func (s *Server) reach(ctx context.Context, id int, cur *cove.Video, want videoState) error {
	for attempt := 0; ; attempt++ {
		have := stateOf(cur)
		if len(have.diff(want)) == 0 {
			return nil
		}
		if attempt == 3 {
			return fmt.Errorf("cove: video %d still differs after writing it (%s)", id, strings.Join(have.diff(want), ", "))
		}
		if attempt > 0 {
			if err := s.waitStale(ctx); err != nil {
				return err
			}
		}
		if err := s.write(ctx, id, have, want); err != nil {
			return err
		}
		v, err := s.getVideo(ctx, id)
		if err != nil {
			return fmt.Errorf("cove: reading video %d back: %w", id, err)
		}
		cur = v
	}
}

func (s *Server) write(ctx context.Context, id int, have, want videoState) error {
	defer s.wrote(id)
	// First: cove-go edits URLs by reading the video, which must not be stale.
	if add, rm := setDiff(have.urls, want.urls); len(add)+len(rm) > 0 {
		if err := s.settle(ctx, id); err != nil {
			return err
		}
		if len(add) > 0 {
			if err := s.c.AddVideoURLs(ctx, id, add...); err != nil {
				return fmt.Errorf("cove: adding urls to video %d: %w", id, err)
			}
		}
		if len(rm) > 0 {
			if err := s.c.RemoveVideoURLs(ctx, id, rm...); err != nil {
				return fmt.Errorf("cove: removing urls from video %d: %w", id, err)
			}
		}
	}
	var u cove.VideoUpdate
	var cleared []cove.VideoField
	str := func(field cove.VideoField, cur, w string, dst **string) {
		switch {
		case cur == w:
		case w == "":
			cleared = append(cleared, field)
		default:
			v := w
			*dst = &v
		}
	}
	str(cove.FieldTitle, have.title, want.title, &u.Title)
	str(cove.FieldCode, have.code, want.code, &u.Code)
	str(cove.FieldDetails, have.details, want.details, &u.Details)
	str(cove.FieldDirector, have.director, want.director, &u.Director)
	str(cove.FieldDate, have.date, want.date, &u.Date)
	if have.studio != want.studio {
		if want.studio == 0 {
			cleared = append(cleared, cove.FieldStudio)
		} else {
			n := want.studio
			u.StudioID = &n
		}
	}
	if have.organized != want.organized {
		o := want.organized
		u.Organized = &o
	}
	if !reflect.ValueOf(u).IsZero() {
		if _, err := s.c.UpdateVideo(ctx, id, u); err != nil {
			return fmt.Errorf("cove: updating video %d: %w", id, err)
		}
	}
	if len(cleared) > 0 {
		if _, err := s.c.ClearVideoFields(ctx, id, cleared...); err != nil {
			return fmt.Errorf("cove: clearing fields of video %d: %w", id, err)
		}
	}
	if add, rm := setDiff(have.tags, want.tags); len(add)+len(rm) > 0 {
		if err := s.c.AddVideoTags(ctx, id, add...); err != nil {
			return fmt.Errorf("cove: tagging video %d: %w", id, err)
		}
		if err := s.c.RemoveVideoTags(ctx, id, rm...); err != nil {
			return fmt.Errorf("cove: untagging video %d: %w", id, err)
		}
	}
	if add, rm := setDiff(have.performers, want.performers); len(add)+len(rm) > 0 {
		if err := s.c.AddVideoPerformers(ctx, id, add...); err != nil {
			return fmt.Errorf("cove: adding performers to video %d: %w", id, err)
		}
		if err := s.c.RemoveVideoPerformers(ctx, id, rm...); err != nil {
			return fmt.Errorf("cove: removing performers from video %d: %w", id, err)
		}
	}
	if !sameSet(have.remoteIDs, want.remoteIDs) {
		if _, err := s.c.UpdateVideo(ctx, id, cove.VideoUpdate{RemoteIDs: append([]cove.RemoteID{}, want.remoteIDs...)}); err != nil {
			return fmt.Errorf("cove: setting the remote ids of video %d: %w", id, err)
		}
	}
	return nil
}

// setDiff is what to add to have, and remove from it, to get want.
func setDiff[T comparable](have, want []T) (add, rm []T) {
	for _, w := range want {
		if !slices.Contains(have, w) && !slices.Contains(add, w) {
			add = append(add, w)
		}
	}
	for _, h := range have {
		if !slices.Contains(want, h) && !slices.Contains(rm, h) {
			rm = append(rm, h)
		}
	}
	return add, rm
}

func intID(kind, id string) (int, error) {
	n, err := strconv.Atoi(id)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("cove: %q is not a Cove %s id", id, kind)
	}
	return n, nil
}

func intIDs(kind string, ids []string) ([]int, error) {
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		n, err := intID(kind, id)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// RunPluginOperation: Cove has no plugin operations custodian uses; it moves
// sidecars through its own API (SidecarFS).
func (s *Server) RunPluginOperation(context.Context, string, map[string]any) (json.RawMessage, error) {
	return nil, notSupported("running a Stash plugin")
}
