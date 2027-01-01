package cli

import (
	"context"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
)

// buildMover is the one way a command builds its sidecar mover, so none can
// leave out the Stash client that sidecars.access: stash needs.
func buildMover(ctx context.Context, cfg *config.Config, client server.Server, opts ...sidecar.Option) (*sidecar.Mover, func(), error) {
	mover, cleanup, err := sidecar.Build(ctx, cfg, append([]sidecar.Option{sidecar.WithStash(client)}, opts...)...)
	if disk := followsDisk(cfg, client); disk != nil {
		mover = mover.WithRecaption(disk.Recaption)
	}
	return mover, cleanup, err
}

// followsDisk is the server when it cannot rename a file, follows one renamed
// on its disk, and custodian reaches that disk; nil otherwise.
func followsDisk(cfg *config.Config, client server.Server) server.FollowsDisk {
	disk, ok := client.(server.FollowsDisk)
	if !ok || !sidecar.ReachesVideos(cfg) {
		return nil
	}
	return disk
}
