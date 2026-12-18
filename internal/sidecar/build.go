package sidecar

import (
	"context"
	"errors"
	"fmt"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/pathmap"
)

// Build constructs a Mover from configuration.
//
// It returns (nil, noop, nil) when sidecar support is switched off — by
// sidecars.enabled or by sidecars.access — so callers can use the result
// unconditionally: every Mover method tolerates a nil receiver. The returned
// cleanup must always be called; it closes the SSH connection when one was
// opened.
//
// The backend comes from OpenFS, which is where sidecars.access is given its
// meaning. Build opens it at once unless Lazy is passed: a command that is
// about to take a backup and ask for a YES should hear that the NAS is
// unreachable before either.
func Build(ctx context.Context, cfg *config.Config, opts ...Option) (*Mover, func(), error) {
	noop := func() {}
	if cfg == nil || !cfg.Sidecars.Enabled {
		return nil, noop, nil
	}

	fs, cleanup, err := OpenFS(ctx, cfg, opts...)
	if errors.Is(err, ErrAccessOff) {
		return nil, noop, nil
	}
	if err != nil {
		return nil, noop, err
	}

	rules := make([]pathmap.Rule, 0, len(cfg.Sidecars.PathMap))
	for _, r := range cfg.Sidecars.PathMap {
		rules = append(rules, pathmap.Rule{StashPrefix: r.Stash, LocalPrefix: r.Local})
	}
	mp, err := pathmap.New(rules)
	if err != nil {
		cleanup()
		return nil, noop, fmt.Errorf("sidecars.path_map: %w", err)
	}

	mv, err := NewMover(fs, mp, cfg.Sidecars.Extensions)
	if err != nil {
		cleanup()
		return nil, noop, err
	}

	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if !o.lazy {
		if err := mv.Connect(ctx); err != nil {
			cleanup()
			return nil, noop, fmt.Errorf("sidecars: %w", err)
		}
	}
	return mv, cleanup, nil
}

// Connect opens the library backend now if it has not been opened yet. After
// Build with Lazy, call it once the run knows it has sidecar work and before
// it mutates anything. A nil Mover has nothing to connect.
func (mv *Mover) Connect(ctx context.Context) error {
	if mv == nil {
		return nil
	}
	return Connect(ctx, mv.fs)
}
