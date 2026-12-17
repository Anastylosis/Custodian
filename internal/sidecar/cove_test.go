package sidecar

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

type coveServer struct {
	server.Server
	fs vfs.FS
}

func (c coveServer) SidecarFS() vfs.FS { return c.fs }

func TestAutoAccessOnCoveIsCove(t *testing.T) {
	cfg := &config.Config{Cove: config.Cove{URL: "http://cove.invalid"}}
	cfg.Sidecars = config.SidecarsConfig{Enabled: true, Access: "auto"}
	cfg.Sidecars.SSH.Host = "nas.invalid"
	if got := ResolvedAccessMode(cfg); got != "cove" {
		t.Fatalf("mode = %q", got)
	}
	mem := vfs.NewMem()
	fs, cleanup, err := OpenFS(context.Background(), cfg, WithStash(coveServer{fs: mem}))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if fs.Describe() != mem.Describe() {
		t.Errorf("backend = %s", fs.Describe())
	}

	if _, _, err := OpenFS(context.Background(), cfg, WithStash(nil)); err == nil || !strings.Contains(err.Error(), "needs the server to be Cove") {
		t.Errorf("without Cove: %v", err)
	}
	cfg.Sidecars.PathMap = []config.PathMapRule{{Stash: "/data", Local: "/mnt"}}
	if _, _, err := OpenFS(context.Background(), cfg, WithStash(coveServer{fs: mem})); err == nil || !strings.Contains(err.Error(), "path_map") {
		t.Errorf("with a path_map: %v", err)
	}
}
