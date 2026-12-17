package cli

import (
	"context"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// buildMover is the one way a command builds its sidecar mover, so none can
// leave out the Stash client that sidecars.access: stash needs.
func buildMover(ctx context.Context, cfg *config.Config, client *stash.Client, opts ...sidecar.Option) (*sidecar.Mover, func(), error) {
	return sidecar.Build(ctx, cfg, append([]sidecar.Option{sidecar.WithStash(client)}, opts...)...)
}
