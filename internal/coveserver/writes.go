package coveserver

import (
	"context"
	"encoding/json"

	stash "github.com/Anastylosis/stash-go"
)

// The calls below come to Cove in later waves.

func (s *Server) MoveFiles(context.Context, []string, stash.MoveTarget) error {
	return notSupported("moving files")
}

func (s *Server) DeleteFiles(context.Context, ...string) error {
	return notSupported("deleting files")
}

func (s *Server) MergeScenes(context.Context, string, []string, *stash.SceneUpdate, stash.MergeOptions) error {
	return notSupported("merging scenes")
}

func (s *Server) SetPrimaryFile(context.Context, string, string) error {
	return notSupported("setting the primary file")
}

func (s *Server) UpdateScene(context.Context, stash.SceneUpdate) error {
	return notSupported("updating a scene")
}

func (s *Server) ClearSceneFields(context.Context, string, ...string) error {
	return notSupported("clearing scene fields")
}

func (s *Server) AddSceneTags(context.Context, []string, ...string) error {
	return notSupported("tagging scenes")
}

func (s *Server) RemoveSceneTags(context.Context, []string, ...string) error {
	return notSupported("untagging scenes")
}

func (s *Server) EnsureTag(context.Context, string) (string, error) {
	return "", notSupported("creating a tag")
}

func (s *Server) ScrapeMultiScenes(context.Context, string, []string) ([][]stash.ScrapedScene, error) {
	return nil, notSupported("scraping a stash-box")
}

func (s *Server) ScrapeSceneURL(context.Context, string) (stash.ScrapedScene, bool, error) {
	return stash.ScrapedScene{}, false, notSupported("scraping a URL")
}

func (s *Server) MetadataIdentify(context.Context, stash.IdentifyOptions) (string, error) {
	return "", notSupported("identify")
}

func (s *Server) MetadataGenerate(context.Context, stash.GenerateOptions) (string, error) {
	return "", notSupported("generating phashes")
}

func (s *Server) FindJob(context.Context, string) (*stash.Job, bool, error) {
	return nil, false, notSupported("reading a job")
}

func (s *Server) DownloadVerifiedBackup(context.Context, stash.BackupOptions, string) (stash.BackupManifest, error) {
	return stash.BackupManifest{}, notSupported("the database backup")
}

func (s *Server) RunPluginOperation(context.Context, string, map[string]any) (json.RawMessage, error) {
	return nil, notSupported("running a plugin")
}
