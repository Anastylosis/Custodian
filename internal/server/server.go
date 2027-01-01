// Package server is the media server custodian talks to: the calls it makes,
// which *stash.Client answers for Stash and a Cove client answers for Cove.
package server

import (
	"context"
	"encoding/json"
	"errors"

	stash "github.com/Anastylosis/stash-go"
)

// Server is every call custodian makes on its media server, in stash-go's
// shapes.
type Server interface {
	ServerVersion(ctx context.Context) (stash.ServerVersion, error)
	LibraryStats(ctx context.Context) (stash.LibraryStats, error)

	FindScene(ctx context.Context, id string) (*stash.Scene, bool, error)
	FindScenes(ctx context.Context, filter stash.SceneFilter, page, perPage int) ([]stash.Scene, int, error)
	FindDuplicateScenes(ctx context.Context, distance int, durationDiff float64, filter *stash.SceneFilter) ([][]stash.Scene, error)
	FindPerformers(ctx context.Context, filter stash.PerformerFilter, page, perPage int) ([]stash.Performer, int, error)
	FindStudios(ctx context.Context, filter stash.StudioFilter, page, perPage int) ([]stash.Studio, int, error)

	MoveFiles(ctx context.Context, fileIDs []string, to stash.MoveTarget) error
	DeleteFiles(ctx context.Context, fileIDs ...string) error
	MergeScenes(ctx context.Context, destinationID string, sourceIDs []string, values *stash.SceneUpdate, opts stash.MergeOptions) error
	SetPrimaryFile(ctx context.Context, sceneID, fileID string) error
	UpdateScene(ctx context.Context, update stash.SceneUpdate) error
	ClearSceneFields(ctx context.Context, id string, fields ...string) error

	AddSceneTags(ctx context.Context, tagIDs []string, sceneIDs ...string) error
	RemoveSceneTags(ctx context.Context, tagIDs []string, sceneIDs ...string) error
	EnsureTag(ctx context.Context, name string) (string, error)
	FindTagIDByName(ctx context.Context, name string) (string, bool, error)
	FindTagIDByAlias(ctx context.Context, alias string) (string, bool, error)

	StashBoxes(ctx context.Context) ([]stash.StashBox, error)
	ScrapeMultiScenes(ctx context.Context, endpoint string, sceneIDs []string) ([][]stash.ScrapedScene, error)
	ScrapeSceneURL(ctx context.Context, url string) (stash.ScrapedScene, bool, error)

	MetadataIdentify(ctx context.Context, opts stash.IdentifyOptions) (string, error)
	MetadataGenerate(ctx context.Context, opts stash.GenerateOptions) (string, error)
	FindJob(ctx context.Context, id string) (*stash.Job, bool, error)

	DownloadVerifiedBackup(ctx context.Context, opts stash.BackupOptions, dir string) (stash.BackupManifest, error)
	RunPluginOperation(ctx context.Context, pluginID string, args map[string]any) (json.RawMessage, error)
}

var _ Server = (*stash.Client)(nil)

// ErrSceneGone is matched (errors.Is) by a scrape that names a scene the
// server no longer has; Stash says so in its own words, which callers match
// as well.
var ErrSceneGone = errors.New("scene not found")

// ErrBusy is a server at work on something else for so long that waiting for
// it makes no sense.
var ErrBusy = errors.New("the server is busy with another job")

// FingerprintSubmitter is a Server that tells a stash-box the fingerprints of
// every file of a scene, for the entry the scene is linked to there.
type FingerprintSubmitter interface {
	SubmitFingerprints(ctx context.Context, endpoint string, sceneIDs ...string) (bool, error)
}

var _ FingerprintSubmitter = (*stash.Client)(nil)

// FullSyncOnly is a Server that cannot be mirrored incrementally; the
// string says why, for the operator.
type FullSyncOnly interface {
	FullSyncOnly() string
}

// NoRename is a Server whose file moves keep the file's name and land only
// in a folder that already exists inside its library (Cove). Custodian checks
// both itself before it moves anything, and skips what would need a rename.
type NoRename interface {
	// UsableFolder says why files cannot be moved into dir, or "" when they can.
	UsableFolder(ctx context.Context, dir string) (string, error)
	// FolderNames is the basename of every file the server knows directly in
	// dir, videos and sidecars alike.
	FolderNames(ctx context.Context, dir string) ([]string, error)
}

// FollowsDisk is a NoRename Server that recognises a file renamed on its disk
// and keeps its video (Cove). With access to the disk custodian renames the
// file there and has the server look, one file at a time: a name another file
// takes before the server looked would mix the two up.
type FollowsDisk interface {
	// FollowsInto says why a file renamed into dir would not be followed, or
	// "" when it would. dir need not exist.
	FollowsInto(ctx context.Context, dir string) (string, error)
	// SmallestFollowed is the size in bytes below which a file is not
	// recognised under another name.
	SmallestFollowed() int64
	// Follow has the server look for fileID at its new path. An error means it
	// does not have the file there; ErrBusy, that it did not get to look.
	Follow(ctx context.Context, fileID, to string) error
	// Recaption has the server read the subtitles beside fileID again.
	Recaption(ctx context.Context, fileID string) error
}

// Refresher is a Server that remembers what it read (Cove). Whoever keeps one for
// longer than one command calls Refresh before each piece of work.
type Refresher interface {
	Refresh()
}

// DiskCheck is a Server that can tell whether a file it lists is on its disk
// (Cove keeps a file deleted behind its back until a clean): prune asks it
// before deleting a keeper's losers.
type DiskCheck interface {
	OnDisk(ctx context.Context, path string) (bool, error)
}

// ServerBackup is a Server that backs its database up to its own disk and
// offers no download (Cove): custodian checks what it reports and records
// where the backup is, rather than keeping a copy.
type ServerBackup interface {
	ServerBackup(ctx context.Context) (BackupInfo, error)
}

// BackupInfo is a backup the server wrote.
type BackupInfo struct {
	// Path is on the server's own filesystem.
	Path      string
	Bytes     int64
	Timestamp string
}
