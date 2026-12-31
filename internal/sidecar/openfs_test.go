package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	stash "github.com/Anastylosis/stash-go"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/fsplugin"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/stashfs"
	"github.com/Anastylosis/Custodian/internal/vfs"
	"github.com/Anastylosis/shared/sshconn"
)

// countDials swaps the SSH dialer for one that counts its calls and hands back
// an in-memory filesystem, so a test can tell "never dialled" from "dialled
// and failed" without a network.
func countDials(t *testing.T, fs vfs.FS, dialErr error) *int {
	t.Helper()
	var n int
	prev := dialSSH
	dialSSH = func(context.Context, sshconn.Config) (vfs.FS, error) {
		n++
		if dialErr != nil {
			return nil, dialErr
		}
		return fs, nil
	}
	t.Cleanup(func() { dialSSH = prev })
	return &n
}

// Every spelling a config file can hold has to mean the same thing to every
// command. The dispatcher is the only place that decides, so this table is the
// contract: normalised, "auto" resolved one way, anything else refused.
func TestOpenFSResolvesTheAccessMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		access   string
		sshHost  string
		describe string // "" when an error is expected
		wantOff  bool
		wantErr  string
	}{
		{name: "empty is auto", access: "", describe: "local filesystem"},
		{name: "auto without a host", access: "auto", describe: "local filesystem"},
		{name: "auto with a host", access: "auto", sshHost: "nas.invalid", describe: "ssh://me@nas.invalid:22"},
		{name: "empty with a host", access: "", sshHost: "nas.invalid", describe: "ssh://me@nas.invalid:22"},
		{name: "mixed-case auto with a host", access: " Auto ", sshHost: "nas.invalid", describe: "ssh://me@nas.invalid:22"},
		{name: "local", access: "local", describe: "local filesystem"},
		{name: "local wins over a configured host", access: "local", sshHost: "nas.invalid", describe: "local filesystem"},
		{name: "mixed-case local", access: " Local ", describe: "local filesystem"},
		{name: "ssh", access: "ssh", sshHost: "nas.invalid", describe: "ssh://me@nas.invalid:22"},
		{name: "upper-case ssh", access: "SSH", sshHost: "nas.invalid", describe: "ssh://me@nas.invalid:22"},
		{name: "off", access: "off", wantOff: true},
		{name: "none", access: "none", wantOff: true},
		{name: "mixed-case off", access: " OFF ", sshHost: "nas.invalid", wantOff: true},
		{name: "ssh without a host", access: "ssh", wantErr: "sidecars.ssh.host"},
		{name: "a typo", access: "lcoal", wantErr: `"lcoal"`},
		{name: "a typo next to a host", access: "shh", sshHost: "nas.invalid", wantErr: `"shh"`},
		{name: "a mode that does not exist", access: "carrier-pigeon", wantErr: "auto, local, ssh, stash, cove or off"},
		{name: "stash without a Stash connection", access: "stash", wantErr: "no Stash connection was given"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dials := countDials(t, vfs.NewMem(), nil)
			cfg := &config.Config{Sidecars: config.SidecarsConfig{
				Access: tc.access,
				SSH:    config.SidecarSSHConfig{Host: tc.sshHost, User: "me", Port: 22},
			}}
			fs, cleanup, err := OpenFS(context.Background(), cfg)
			defer cleanup()

			switch {
			case tc.wantOff:
				if !errors.Is(err, ErrAccessOff) || fs != nil {
					t.Fatalf("OpenFS(access=%q) = (%v, %v), want ErrAccessOff", tc.access, fs, err)
				}
			case tc.wantErr != "":
				if err == nil || errors.Is(err, ErrAccessOff) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("OpenFS(access=%q) error = %v, want one naming %s", tc.access, err, tc.wantErr)
				}
				if fs != nil {
					t.Errorf("OpenFS(access=%q) returned a filesystem alongside its error", tc.access)
				}
			default:
				if err != nil {
					t.Fatalf("OpenFS(access=%q): %v", tc.access, err)
				}
				if got := fs.Describe(); got != tc.describe {
					t.Errorf("Describe() = %q, want %q", got, tc.describe)
				}
			}
			if *dials != 0 {
				t.Errorf("OpenFS dialled %d time(s); opening is lazy and must not", *dials)
			}
		})
	}
}

func TestOpenFSNilConfig(t *testing.T) {
	fs, cleanup, err := OpenFS(context.Background(), nil)
	defer cleanup()
	if err == nil || fs != nil {
		t.Fatalf("OpenFS(nil) = (%v, %v), want an error", fs, err)
	}
}

// The backend is dialled by the first call that needs it, once, and every
// vfs.FS method goes to the filesystem that dial produced.
func TestOpenFSDialsOnFirstUseAndOnlyOnce(t *testing.T) {
	ctx := context.Background()
	mem := vfs.NewMem("/lib/a/clip.mp4", "/lib/a/clip.en.srt")
	dials := countDials(t, mem, nil)

	fs, cleanup, err := OpenFS(ctx, sshCfg())
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	if *dials != 0 {
		t.Fatalf("dialled %d time(s) before anything was asked of the backend", *dials)
	}

	entries, err := fs.ReadDir(ctx, "/lib/a")
	if err != nil || len(entries) != 2 {
		t.Fatalf("ReadDir = (%v, %v), want 2 entries", entries, err)
	}
	if ok, err := fs.Exists(ctx, "/lib/a/clip.mp4"); err != nil || !ok {
		t.Errorf("Exists = (%v, %v), want true", ok, err)
	}
	if err := fs.MkdirAll(ctx, "/lib/b"); err != nil {
		t.Errorf("MkdirAll: %v", err)
	}
	if err := fs.Rename(ctx, "/lib/a/clip.en.srt", "/lib/b/clip.en.srt"); err != nil {
		t.Errorf("Rename: %v", err)
	}
	w, err := fs.Create(ctx, "/lib/b/new.srt")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Errorf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	r, err := fs.Open(ctx, "/lib/b/new.srt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = r.Close()
	if err := fs.Remove(ctx, "/lib/b/new.srt"); err != nil {
		t.Errorf("Remove: %v", err)
	}
	if !mem.Files["/lib/b/clip.en.srt"] || mem.Files["/lib/b/new.srt"] {
		t.Errorf("the calls did not reach the dialled filesystem:\n%s", mem)
	}
	if got := fs.Describe(); got != mem.Describe() {
		t.Errorf("Describe() after the dial = %q, want the backend's own %q", got, mem.Describe())
	}
	if *dials != 1 {
		t.Errorf("dialled %d times, want exactly 1", *dials)
	}

	cleanup()
	cleanup() // a second call must be harmless
}

// A dial that fails is a backend that is down: the run-wide Watch has to see
// it as such, so the video being planned is left alone and the run stops —
// the same outcome the eager dial gave by failing before the first video.
func TestOpenFSFailedDialIsABackendThatIsDownAndStaysDown(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("connection refused")
	dials := countDials(t, nil, boom)

	fs, cleanup, err := OpenFS(ctx, sshCfg())
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer cleanup()

	_, err = fs.ReadDir(ctx, "/lib/a")
	if !errors.Is(err, vfs.ErrBackendDown) || !errors.Is(err, boom) {
		t.Fatalf("ReadDir error = %v, want ErrBackendDown wrapping the dial error", err)
	}
	if !strings.Contains(err.Error(), "ssh://me@nas.invalid:22") {
		t.Errorf("error does not name the backend: %v", err)
	}
	if _, err := fs.Exists(ctx, "/lib/a/clip.mp4"); !errors.Is(err, vfs.ErrBackendDown) {
		t.Errorf("Exists error = %v, want ErrBackendDown", err)
	}
	if err := Connect(ctx, fs); !errors.Is(err, vfs.ErrBackendDown) {
		t.Errorf("Connect error = %v, want ErrBackendDown", err)
	}
	if *dials != 1 {
		t.Errorf("dialled %d times; a backend that failed to open is not retried", *dials)
	}

	var w Watch
	if !w.Observe(err) || w.Stopped() == nil {
		t.Error("a failed dial must leave the video alone and stop the run")
	}
}

func TestConnectDialsNowAndToleratesOtherFilesystems(t *testing.T) {
	ctx := context.Background()
	dials := countDials(t, vfs.NewMem(), nil)

	fs, cleanup, err := OpenFS(ctx, sshCfg())
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer cleanup()
	if err := Connect(ctx, fs); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if *dials != 1 {
		t.Errorf("Connect dialled %d times, want 1", *dials)
	}
	if err := Connect(ctx, vfs.NewMem()); err != nil {
		t.Errorf("Connect on a filesystem that is already open: %v", err)
	}
	if err := Connect(ctx, nil); err != nil {
		t.Errorf("Connect(nil): %v", err)
	}
}

// The secrets named in the config reach the dialer from the environment, and
// the cleanup closes what was dialled — and only if something was.
func TestOpenFSHandsTheSSHSettingsToTheDialerAndClosesIt(t *testing.T) {
	ctx := context.Background()
	t.Setenv("CUSTODIAN_TEST_SSH_PASSWORD", "hunter2")

	var got sshconn.Config
	var closed int
	prev := dialSSH
	dialSSH = func(_ context.Context, c sshconn.Config) (vfs.FS, error) {
		got = c
		return closeCounter{FS: vfs.NewMem(), n: &closed}, nil
	}
	t.Cleanup(func() { dialSSH = prev })

	cfg := sshCfg()
	cfg.Sidecars.SSH.KeyFile = "/keys/id"
	cfg.Sidecars.SSH.PasswordEnv = "CUSTODIAN_TEST_SSH_PASSWORD"
	cfg.Sidecars.SSH.KnownHostsFile = "/keys/known_hosts"
	cfg.Sidecars.SSH.AcceptNewHostKey = true

	_, unused, err := OpenFS(ctx, cfg)
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	unused()
	if closed != 0 {
		t.Errorf("cleanup closed a backend that was never opened")
	}

	fs, cleanup, err := OpenFS(ctx, cfg)
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	if err := Connect(ctx, fs); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	want := sshconn.Config{
		Host: "nas.invalid", Port: 22, User: "me", KeyFile: "/keys/id",
		Password: "hunter2", KnownHostsFile: "/keys/known_hosts", AcceptNewHostKey: true,
	}
	if got != want {
		t.Errorf("dialer got %+v, want %+v", got, want)
	}
	cleanup()
	if closed != 1 {
		t.Errorf("cleanup closed the backend %d times, want 1", closed)
	}
}

// closeCounter is a filesystem that counts how often it was closed.
type closeCounter struct {
	vfs.FS
	n *int
}

func (c closeCounter) Close() error { *c.n++; return nil }

func sshCfg() *config.Config {
	return &config.Config{Sidecars: config.SidecarsConfig{
		Enabled: true,
		Access:  "ssh",
		SSH:     config.SidecarSSHConfig{Host: "nas.invalid", User: "me", Port: 22},
	}}
}

// stashCfg is sidecars.access: stash with an empty path_map, the only shape
// it accepts.
func stashCfg() *config.Config {
	return &config.Config{Sidecars: config.SidecarsConfig{Enabled: true, Access: "stash"}}
}

// fakeStashClient stands in for the *stash.Client WithStash needs. Its value
// never matters here: every test below also swaps newExecuteRunner, so the
// client is never dialled through — only its non-nilness is asked of it, the
// same way a real one would be checked before use.
func fakeStashClient() *stash.Client { return stash.NewClient("http://stash.invalid") }

// scriptedStashRunner answers every call with a canned reply, for the probe
// outcomes that do not need a real plugin behind them: no answer at all, or
// one from a different protocol generation.
type scriptedStashRunner struct {
	reply string
	err   error
}

func (s scriptedStashRunner) RunPluginOperation(context.Context, string, map[string]any) (json.RawMessage, error) {
	if s.err != nil {
		return nil, s.err
	}
	return json.RawMessage(s.reply), nil
}

// pluginRunner is a Runner with the real plugin logic on the other end and no
// Stash in between — the same shape internal/stashfs's own end-to-end tests
// use, confined to a temp directory. It proves the "stash" case wires a real
// filesystem through, not just that it dispatches, and counts "version" calls
// so a test can check the probe happens once and lazily.
type pluginRunner struct {
	root   string
	probes *int
}

func (p pluginRunner) RunPluginOperation(ctx context.Context, _ string, args map[string]any) (json.RawMessage, error) {
	if args["op"] == "version" && p.probes != nil {
		*p.probes++
	}
	resp := fsplugin.NewHandler(fsplugin.StaticRoots{p.root}).Handle(ctx, args)
	return json.Marshal(resp)
}

// withRunner swaps newExecuteRunner for one that returns r regardless of the
// client it is given, and restores it after the test — dialSSH's trick,
// applied to the stash backend.
func withRunner(t *testing.T, r stashfs.Runner) {
	t.Helper()
	prev := newExecuteRunner
	newExecuteRunner = func(server.Server) stashfs.Runner { return r }
	t.Cleanup(func() { newExecuteRunner = prev })
}

func TestOpenFSStashRejectsAPathMap(t *testing.T) {
	withRunner(t, scriptedStashRunner{reply: `{"ok":true,"version":"0.1.0","protocol":1}`})
	cfg := stashCfg()
	cfg.Sidecars.PathMap = []config.PathMapRule{{Stash: "/data", Local: "/mnt/lib"}}

	fs, cleanup, err := OpenFS(context.Background(), cfg, WithStash(fakeStashClient()))
	defer cleanup()
	if err == nil || !strings.Contains(err.Error(), "path_map") {
		t.Fatalf("OpenFS(stash, path_map set) error = %v, want one naming path_map", err)
	}
	if fs != nil {
		t.Errorf("OpenFS returned a filesystem alongside its error")
	}
}

// A plugin that never answers, or answers a different protocol generation,
// must read exactly like a dead SSH connection: vfs.ErrBackendDown, cached,
// and enough for Watch to stop the run rather than fail one video at a time.
func TestOpenFSStashProbeFailureIsABackendThatIsDownAndStaysDown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		runner stashfs.Runner
	}{
		{"not installed", scriptedStashRunner{reply: "null"}},
		{"wrong protocol generation", scriptedStashRunner{reply: `{"ok":true,"version":"9.0.0","protocol":2}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRunner(t, tc.runner)
			ctx := context.Background()

			fs, cleanup, err := OpenFS(ctx, stashCfg(), WithStash(fakeStashClient()))
			if err != nil {
				t.Fatalf("OpenFS: %v", err)
			}
			defer cleanup()

			_, err = fs.Exists(ctx, "/data/lib/clip.en.srt")
			if !errors.Is(err, vfs.ErrBackendDown) {
				t.Fatalf("Exists error = %v, want ErrBackendDown", err)
			}
			// Not retried: a second call must not probe again.
			if _, err2 := fs.Exists(ctx, "/data/lib/clip.en.srt"); !errors.Is(err2, vfs.ErrBackendDown) || err2.Error() != err.Error() {
				t.Errorf("second call = %v, want the same cached error", err2)
			}

			var w Watch
			if !w.Observe(err) || w.Stopped() == nil {
				t.Error("a plugin that never answers must leave the video alone and stop the run")
			}
		})
	}
}

// The backend is opened (probed) on first use, and every vfs.FS method after
// that goes through the real plugin logic over a temp directory — proving
// the wiring end to end without a Stash server.
func TestOpenFSStashDialsOnFirstUseAndOnlyOnce(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "clip.en.srt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	var probes int
	withRunner(t, pluginRunner{root: root, probes: &probes})

	fs, cleanup, err := OpenFS(ctx, stashCfg(), WithStash(fakeStashClient()))
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer cleanup()
	if probes != 0 {
		t.Fatalf("probed %d time(s) before anything was asked of the backend", probes)
	}

	stashPath := filepath.Join(root, "a", "clip.en.srt")
	// stashfs paths are the server's own notation; this fake plugin runs on
	// this machine, so its notation is filepath's, same as the real plugin
	// would see them (package fsplugin's doc comment on why filepath is
	// right there, unlike everywhere else stash paths are handled).
	if ok, err := fs.Exists(ctx, stashPath); err != nil || !ok {
		t.Errorf("Exists = (%v, %v), want true", ok, err)
	}
	if got := fs.Describe(); got != "stash plugin custodian-fs" {
		t.Errorf("Describe() = %q", got)
	}
	if probes != 1 {
		t.Errorf("probed %d time(s), want exactly 1", probes)
	}

	cleanup()
	cleanup() // a second call must be harmless
}
