package sidecar

import (
	"context"
	"errors"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

func baseCfg(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("/this/file/does/not/exist")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestBuild_NilConfig(t *testing.T) {
	mv, cleanup, err := Build(context.Background(), nil)
	if mv != nil || err != nil {
		t.Fatalf("Build(nil) = (%v, %v), want (nil, nil)", mv, err)
	}
	cleanup() // must not panic
}

func TestBuild_Disabled(t *testing.T) {
	cfg := baseCfg(t)
	cfg.Sidecars.Enabled = false
	mv, cleanup, err := Build(context.Background(), cfg)
	if mv != nil || err != nil {
		t.Fatalf("Build(disabled) = (%v, %v), want (nil, nil)", mv, err)
	}
	cleanup()
}

func TestBuild_AccessOff(t *testing.T) {
	for _, access := range []string{"off", "none", " OFF "} {
		t.Run(access, func(t *testing.T) {
			cfg := baseCfg(t)
			cfg.Sidecars.Enabled = true
			cfg.Sidecars.Access = access
			mv, cleanup, err := Build(context.Background(), cfg)
			if mv != nil || err != nil {
				t.Fatalf("Build(access=%q) = (%v, %v), want (nil, nil)", access, mv, err)
			}
			cleanup()
		})
	}
}

func TestBuild_LocalMode(t *testing.T) {
	for _, access := range []string{"local", "", "auto", " Local "} {
		t.Run(access, func(t *testing.T) {
			cfg := baseCfg(t)
			cfg.Sidecars.Enabled = true
			cfg.Sidecars.Access = access
			mv, cleanup, err := Build(context.Background(), cfg)
			defer cleanup()
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if mv == nil {
				t.Fatal("expected a non-nil Mover for local mode")
			}
			if mv.Describe() != "local filesystem" && mv.Describe() == "" {
				t.Errorf("unexpected Describe(): %q", mv.Describe())
			}
		})
	}
}

func TestBuild_AutoPicksSSHWhenHostSet(t *testing.T) {
	cfg := baseCfg(t)
	cfg.Sidecars.Enabled = true
	cfg.Sidecars.Access = "auto"
	cfg.Sidecars.SSH.Host = "127.0.0.1"
	cfg.Sidecars.SSH.User = "nobody"
	cfg.Sidecars.SSH.Port = 1 // nothing listens here; dial fails fast

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // avoid depending on real network timing/availability

	mv, cleanup, err := Build(ctx, cfg)
	defer cleanup()
	if err == nil {
		t.Fatal("expected an error connecting over ssh")
	}
	if mv != nil {
		t.Errorf("expected nil Mover on ssh failure, got %v", mv)
	}
}

func TestBuild_UnknownAccessMode(t *testing.T) {
	cfg := baseCfg(t)
	cfg.Sidecars.Enabled = true
	cfg.Sidecars.Access = "carrier-pigeon"
	mv, cleanup, err := Build(context.Background(), cfg)
	defer cleanup()
	if err == nil {
		t.Fatal("expected an error for an unknown access mode")
	}
	if mv != nil {
		t.Errorf("expected nil Mover, got %v", mv)
	}
}

func TestBuild_BadPathMapRule(t *testing.T) {
	cfg := baseCfg(t)
	cfg.Sidecars.Enabled = true
	cfg.Sidecars.Access = "local"
	cfg.Sidecars.PathMap = []config.PathMapRule{{Stash: "", Local: "/mnt/lib"}}
	mv, cleanup, err := Build(context.Background(), cfg)
	defer cleanup()
	if err == nil {
		t.Fatal("expected an error for an invalid path_map rule")
	}
	if mv != nil {
		t.Errorf("expected nil Mover, got %v", mv)
	}
}

func TestEnvOrEmpty(t *testing.T) {
	if got := envOrEmpty(""); got != "" {
		t.Errorf("envOrEmpty(\"\") = %q, want \"\"", got)
	}
	t.Setenv("CUSTODIAN_TEST_ENVOREMPTY", "secret")
	if got := envOrEmpty("CUSTODIAN_TEST_ENVOREMPTY"); got != "secret" {
		t.Errorf("envOrEmpty = %q, want %q", got, "secret")
	}
	if got := envOrEmpty("CUSTODIAN_TEST_ENVOREMPTY_UNSET"); got != "" {
		t.Errorf("envOrEmpty(unset) = %q, want \"\"", got)
	}
}

// Build opens the backend at once, so apply and prune hear about an
// unreachable NAS before the backup and the YES prompt; Lazy leaves it for a
// command that may have nothing to move.
func TestBuild_OpensNowUnlessLazy(t *testing.T) {
	ctx := context.Background()

	t.Run("eager", func(t *testing.T) {
		dials := countDials(t, vfs.NewMem(), nil)
		mv, cleanup, err := Build(ctx, sshCfg())
		defer cleanup()
		if err != nil || mv == nil {
			t.Fatalf("Build = (%v, %v), want a Mover", mv, err)
		}
		if *dials != 1 {
			t.Errorf("dialled %d times, want 1", *dials)
		}
	})

	t.Run("eager, unreachable", func(t *testing.T) {
		boom := errors.New("connection refused")
		countDials(t, nil, boom)
		mv, cleanup, err := Build(ctx, sshCfg())
		defer cleanup()
		if mv != nil || !errors.Is(err, boom) {
			t.Fatalf("Build = (%v, %v), want the dial error and no Mover", mv, err)
		}
	})

	t.Run("lazy", func(t *testing.T) {
		dials := countDials(t, vfs.NewMem("/lib/a/clip.mp4"), nil)
		mv, cleanup, err := Build(ctx, sshCfg(), Lazy(), WithStash(nil))
		defer cleanup()
		if err != nil || mv == nil {
			t.Fatalf("Build = (%v, %v), want a Mover", mv, err)
		}
		if got := mv.Describe(); got != "ssh://me@nas.invalid:22" {
			t.Errorf("Describe() = %q before the dial", got)
		}
		if *dials != 0 {
			t.Fatalf("a lazy Build dialled %d time(s)", *dials)
		}
		if err := mv.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if _, err := mv.Plan(ctx, "/lib/a/clip.mp4", "/lib/b/clip.mp4"); err != nil {
			t.Errorf("Plan: %v", err)
		}
		if *dials != 1 {
			t.Errorf("dialled %d times, want 1", *dials)
		}
	})

	t.Run("a nil Mover has nothing to connect", func(t *testing.T) {
		var mv *Mover
		if err := mv.Connect(ctx); err != nil {
			t.Errorf("Connect on a nil Mover: %v", err)
		}
	})
}

func TestOpenFSUsedAfterItsCleanupIsDown(t *testing.T) {
	ctx := context.Background()
	dials := countDials(t, vfs.NewMem(), nil)
	fs, cleanup, err := OpenFS(ctx, sshCfg())
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	cleanup()
	if _, err := fs.ReadDir(ctx, "/lib"); !errors.Is(err, vfs.ErrBackendDown) {
		t.Errorf("ReadDir after cleanup = %v, want ErrBackendDown", err)
	}
	if *dials != 0 {
		t.Errorf("dialled %d time(s) after cleanup", *dials)
	}
}
