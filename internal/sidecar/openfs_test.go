package sidecar

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// countDials swaps the SSH dialer for one that counts its calls and hands back
// an in-memory filesystem, so a test can tell "never dialled" from "dialled
// and failed" without a network.
func countDials(t *testing.T, fs vfs.FS, dialErr error) *int {
	t.Helper()
	var n int
	prev := dialSSH
	dialSSH = func(context.Context, vfs.SSHConfig) (vfs.FS, error) {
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
		{name: "a mode that does not exist", access: "carrier-pigeon", wantErr: "auto, local, ssh or off"},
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

	var got vfs.SSHConfig
	var closed int
	prev := dialSSH
	dialSSH = func(_ context.Context, c vfs.SSHConfig) (vfs.FS, error) {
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
	want := vfs.SSHConfig{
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
