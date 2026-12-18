package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	stash "github.com/Anastylosis/stash-go"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/fsplugin"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// localSidecarsConfig maps Stash's /data onto a host directory, the way a
// mounted share is configured.
func localSidecarsConfig(root string) *config.Config {
	return &config.Config{Sidecars: config.SidecarsConfig{
		Enabled: true,
		Access:  "local",
		PathMap: []config.PathMapRule{{Stash: "/data", Local: root}},
	}}
}

// The promise MANUAL.md makes for doctor: a path_map that parses but points
// somewhere the library is not must fail here, not read as "no sidecars". The
// mapped root below exists and is readable — it just is not the library.
func TestDoctorSidecarsFailsWhenTheVideoIsNotVisible(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)
	flagDoctorPath = "/data/a/clip.mp4"

	for _, tc := range []struct {
		name string
		root func(t *testing.T) string
	}{
		{"the mapped root exists but holds no library", func(t *testing.T) string { return t.TempDir() }},
		{"nothing is mounted at the mapped root", func(t *testing.T) string { return filepath.Join(t.TempDir(), "not-mounted") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, out := newDoctorTestCmd("")
			failed := doctorSidecars(context.Background(), cmd, localSidecarsConfig(tc.root(t)), newDoctorTestLedger(t), nil)
			if failed == 0 {
				t.Fatalf("doctorSidecars passed a path this machine cannot see:\n%s", out)
			}
			for _, want := range []string{"FAIL /data/a/clip.mp4", "not visible", "readable 0, failed 1", "path_map"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output is missing %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestDoctorSidecarsPassesAVisibleVideoAndListsItsSidecars(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)
	flagDoctorPath = "/data/a/clip.mp4"

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clip.mp4", "clip.en.srt"} {
		if err := os.WriteFile(filepath.Join(root, "a", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cmd, out := newDoctorTestCmd("")
	if failed := doctorSidecars(context.Background(), cmd, localSidecarsConfig(root), newDoctorTestLedger(t), nil); failed != 0 {
		t.Fatalf("doctorSidecars failed a visible video:\n%s", out)
	}
	for _, want := range []string{"ok   /data/a/clip.mp4", "sidecar: clip.en.srt", "readable 1, failed 0, sidecars found 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

// The probe itself is backend-agnostic; this pins the mixed case and the
// advice that follows a failure, over the in-memory backend.
// stashSidecarsConfig is sidecars.access: stash — no path_map, since the
// plugin sees Stash's own paths directly.
func stashSidecarsConfig() *config.Config {
	return &config.Config{Sidecars: config.SidecarsConfig{Enabled: true, Access: "stash"}}
}

// pluginGraphQLStub stands in for Stash's /graphql, answering
// runPluginOperation by running the REAL plugin logic against root — the same
// double-encoding a real Stash call and a real plugin process would put the
// arguments and the answer through. Used for the "plugin is fine" cases,
// where the sample-path check must also pass through it.
func pluginGraphQLStub(t *testing.T, root string) *stash.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables struct {
				Args map[string]any `json:"args"`
			} `json:"variables"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := fsplugin.NewHandler(fsplugin.StaticRoots{root}).Handle(r.Context(), req.Variables.Args)
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"runPluginOperation": resp}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return stash.NewClient(srv.URL)
}

// pluginReplyStub answers runPluginOperation with one canned reply, for the
// probe outcomes that need no real plugin behind them — never answering, or
// answering a different protocol generation.
func pluginReplyStub(t *testing.T, reply string) *stash.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"runPluginOperation":`+reply+`}}`)
	}))
	t.Cleanup(srv.Close)
	return stash.NewClient(srv.URL)
}

// A plugin that never answers must be told apart from one that answered too
// old (or too new) a protocol — different fixes, and both would otherwise
// read as the same "library: cannot be opened" once the generic backend open
// got to them.
func TestDoctorStashPluginUnavailableAndIncompatible(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		want  []string
	}{
		{"not installed", "null", []string{"plugin:", "did not answer", "install it by hand"}},
		{"wrong protocol generation", `{"ok":true,"version":"9.0.0","protocol":2}`, []string{"plugin:", "incompatible"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			failed := doctorStashPlugin(context.Background(), &out, pluginReplyStub(t, tc.reply))
			if failed == 0 {
				t.Fatalf("doctorStashPlugin = 0 failures, want a failure:\n%s", out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output is missing %q:\n%s", want, out.String())
				}
			}
		})
	}
}

func TestDoctorStashPluginOK(t *testing.T) {
	var out strings.Builder
	client := pluginReplyStub(t, `{"ok":true,"version":"0.1.0","protocol":1}`)
	if failed := doctorStashPlugin(context.Background(), &out, client); failed != 0 {
		t.Fatalf("doctorStashPlugin = %d failures, want 0:\n%s", failed, out.String())
	}
	for _, want := range []string{"plugin:", "custodian-fs 0.1.0", "protocol 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, out.String())
		}
	}
}

// End to end: doctorSidecars in stash mode reports path_map as ignored,
// probes the plugin, and then runs the ordinary sample-path check through it
// — all over one fake Stash, no mount and no SSH.
func TestDoctorSidecarsStashModeEndToEnd(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)

	// This fake plugin runs on this machine, confined to root, so — like
	// internal/stashfs's own end-to-end tests — the "Stash path" doctor is
	// given here has to be a real path under root in this machine's own
	// notation, not the /data/... a container's Stash would report.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clip.mp4", "clip.en.srt"} {
		if err := os.WriteFile(filepath.Join(root, "a", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	videoPath := filepath.Join(root, "a", "clip.mp4")
	flagDoctorPath = videoPath

	cmd, out := newDoctorTestCmd("")
	client := pluginGraphQLStub(t, root)
	failed := doctorSidecars(context.Background(), cmd, stashSidecarsConfig(), newDoctorTestLedger(t), client)
	if failed != 0 {
		t.Fatalf("doctorSidecars failed against a working plugin:\n%s", out)
	}
	for _, want := range []string{
		"path_map:  ignored",
		"plugin:    custodian-fs 0.1.0 (protocol 1)",
		"ok   " + videoPath,
		"sidecar: clip.en.srt",
		"readable 1, failed 0, sidecars found 1",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

// A stash-mode run stops at the plugin probe and never reaches the
// sample-path check — a second, confusing "cannot be opened" failure for the
// same root cause.
func TestDoctorSidecarsStashModeStopsAtAFailedProbe(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)

	cmd, out := newDoctorTestCmd("")
	client := pluginReplyStub(t, "null")
	failed := doctorSidecars(context.Background(), cmd, stashSidecarsConfig(), newDoctorTestLedger(t), client)
	if failed == 0 {
		t.Fatalf("doctorSidecars passed with no plugin answering:\n%s", out)
	}
	if strings.Contains(out.String(), "library:") || strings.Contains(out.String(), "paths:") {
		t.Errorf("doctorSidecars ran the sample-path check after a failed probe:\n%s", out)
	}
}

func TestDoctorProbeCountsEachPathSeparately(t *testing.T) {
	mp, err := pathmap.New([]pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	if err != nil {
		t.Fatal(err)
	}
	mover, err := sidecar.NewMover(vfs.NewMem("/mnt/lib/a/clip.mp4"), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd, out := newDoctorTestCmd("")
	bad := doctorProbe(context.Background(), cmd.OutOrStdout(), mover, []string{"/data/a/clip.mp4", "/data/b/gone.mp4", "/elsewhere/c.mp4"})
	if bad != 2 {
		t.Fatalf("doctorProbe = %d failures, want 2:\n%s", bad, out)
	}
	for _, want := range []string{
		"ok   /data/a/clip.mp4", "FAIL /data/b/gone.mp4", "FAIL /elsewhere/c.mp4",
		"readable 1, failed 2", "custodian sync",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

// apply, prune and undo build their mover through buildMover, which hands the
// Stash client to sidecars.access: stash.
func TestBuildMoverReachesTheStashPlugin(t *testing.T) {
	mover, cleanup, err := buildMover(context.Background(), stashSidecarsConfig(), pluginGraphQLStub(t, t.TempDir()))
	if err != nil {
		t.Fatalf("buildMover(access: stash): %v", err)
	}
	defer cleanup()
	if mover == nil {
		t.Fatal("buildMover returned no mover")
	}
}

// A plugin that answers but cannot read the library roots is reported at the
// probe, with what to check, before any sample path.
func TestDoctorSidecarsStashModeReportsAPluginWithNoRoots(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables struct {
				Args map[string]any `json:"args"`
			} `json:"variables"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		resp := fsplugin.NewHandler(fsplugin.StaticRoots{}).Handle(r.Context(), req.Variables.Args)
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"runPluginOperation": resp}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)

	cmd, out := newDoctorTestCmd("")
	failed := doctorSidecars(context.Background(), cmd, stashSidecarsConfig(), newDoctorTestLedger(t), stash.NewClient(srv.URL))
	if failed == 0 {
		t.Fatalf("doctorSidecars passed with a plugin that cannot read the roots:\n%s", out)
	}
	if !strings.Contains(out.String(), "cannot read Stash's library roots") || !strings.Contains(out.String(), "library paths set") {
		t.Errorf("output does not say what is wrong and what to check:\n%s", out)
	}
	if strings.Contains(out.String(), "library:") {
		t.Errorf("doctorSidecars ran the sample-path check after a failed probe:\n%s", out)
	}
}
