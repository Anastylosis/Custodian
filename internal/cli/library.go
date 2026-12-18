package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// This file holds the filesystem plumbing the commands that touch the library
// share: `captions`, which reads a folder of subtitles and moves them next to
// their videos, and `doctor`, which verifies that plumbing before anything
// relies on it.

// localDirCandidate reports whether the given path is a directory on this
// machine, expanding a leading ~.
func localDirCandidate(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		abs, err := filepath.Abs(p)
		if err != nil {
			return p, true
		}
		return abs, true
	}
	return "", false
}

// openLibraryFS opens the library backend for a command that reads the
// library itself rather than moving sidecars along with a video. It is
// sidecar.OpenFS — the one reading of sidecars.access — so it ignores
// sidecars.enabled: that switches off the automatic moving, and reading the
// library stays available without it. The backend is opened on first use.
//
// sidecars.access: off is a refusal here, not a fallback. It says custodian is
// not to touch the library's files, and a command whose whole job is to do so
// has nothing it may do; reading this machine's disk instead would look for a
// NAS's folders where they are not.
func openLibraryFS(ctx context.Context, cfg *config.Config, client server.Server) (vfs.FS, func(), error) {
	fs, cleanup, err := sidecar.OpenFS(ctx, cfg, sidecar.WithStash(client))
	if errors.Is(err, sidecar.ErrAccessOff) {
		return nil, cleanup, fmt.Errorf("%w, and this command has to reach the library's files — set it to auto, local, ssh or stash", err)
	}
	return fs, cleanup, err
}

// pathMapper builds the Stash-path → local-path translator from config.
func pathMapper(cfg *config.Config) (*pathmap.Mapper, error) {
	rules := make([]pathmap.Rule, 0, len(cfg.Sidecars.PathMap))
	for _, r := range cfg.Sidecars.PathMap {
		rules = append(rules, pathmap.Rule{StashPrefix: r.Stash, LocalPrefix: r.Local})
	}
	return pathmap.New(rules)
}

// trimExt drops a filename's extension without touching its directory.
func trimExt(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			return name[:i]
		}
	}
	return name
}
