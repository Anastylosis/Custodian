package config_test

// This file is package config_test (external), not config, solely so it can
// import internal/sidecar without an import cycle: package sidecar already
// imports internal/config for OpenFS's *config.Config parameter, so config
// itself must never import sidecar back.

import (
	"reflect"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/sidecar"
)

// TestDefaultExtensionsMatchSidecarPackage pins default.yaml's
// sidecars.extensions to sidecar.DefaultExtensions — the list
// internal/fsplugin's own test already pins its copy to. config.Validate
// refuses a customised sidecars.extensions under sidecars.access: stash by
// comparing it against a duplicate of this same list (config cannot import
// sidecar to compare directly, for the reason above); this test is what
// keeps that duplicate from silently drifting from the one the plugin
// actually enforces.
func TestDefaultExtensionsMatchSidecarPackage(t *testing.T) {
	cfg, err := config.Load("/this/file/does/not/exist")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Sidecars.Extensions, sidecar.DefaultExtensions) {
		t.Errorf("default.yaml sidecars.extensions = %v, sidecar.DefaultExtensions = %v: sidecars.access: stash's validation would drift from what the plugin accepts",
			cfg.Sidecars.Extensions, sidecar.DefaultExtensions)
	}
}
