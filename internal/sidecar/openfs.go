package sidecar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/stashfs"
	"github.com/Anastylosis/Custodian/internal/vfs"
	"github.com/Anastylosis/shared/sshconn"
)

// ErrAccessOff is returned by OpenFS when sidecars.access says custodian must
// not reach the library's files at all. It is a sentinel rather than a nil
// filesystem so that a caller cannot mistake "off" for a backend: Build turns
// it into a nil Mover, and a command that cannot work without the files says
// so instead of quietly reading this machine's disk.
var ErrAccessOff = errors.New("sidecars.access is off")

// Option adjusts how OpenFS and Build open the library backend.
type Option func(*options)

type options struct {
	stash server.Server
	lazy  bool
}

// WithStash hands over the Stash client the run already holds, for a backend
// that reaches the files through Stash itself rather than beside it.
func WithStash(c server.Server) Option {
	return func(o *options) { o.stash = c }
}

// Lazy makes Build leave the backend unopened until something is asked of it,
// for a command that does not yet know whether it has any sidecar work. The
// caller then owes the run a Connect before anything is mutated — see
// Mover.Connect. OpenFS is always lazy and ignores this.
func Lazy() Option {
	return func(o *options) { o.lazy = true }
}

// backend is one way of reaching the library: what to call it before it is
// open, and how to open it.
type backend struct {
	label string
	open  func(ctx context.Context) (vfs.FS, error)
	// keepsNames: the backend moves files but cannot rename them.
	keepsNames bool
	// videos: the backend reaches the videos too, and can rename them.
	videos bool
}

// dialSSH opens the SFTP backend. It is a variable so tests can prove a run
// never dialled, which no assertion on a real connection attempt could.
var dialSSH = func(ctx context.Context, c sshconn.Config) (vfs.FS, error) {
	conn, err := vfs.NewSSH(ctx, c)
	if err != nil {
		// Not "return conn, err": a nil *vfs.SSH in a vfs.FS is not nil.
		return nil, err
	}
	return conn, nil
}

// newExecuteRunner builds the Runner behind sidecars.access: stash. Like
// dialSSH, it is a variable so tests can hand the dispatcher a fake Runner —
// one backed by a real fsplugin.Handler over a temp directory, or a scripted
// one — without a Stash connection to dial through.
var newExecuteRunner = func(c server.Server) stashfs.Runner {
	if c == nil {
		return nil // not a nil *Client inside a non-nil Runner
	}
	return c
}

// OpenFS resolves sidecars.access to a library backend. Every command that
// touches the library's files goes through it, so a spelling means the same
// thing everywhere: the mode is trimmed and lowercased, empty and "auto" pick
// ssh when sidecars.ssh.host is set and local otherwise, "off" and "none"
// return ErrAccessOff, "stash" reaches the files through the custodian-fs
// Stash plugin (WithStash gives it the connection), and anything else is an
// error rather than a guess. A typo that fell back to local would read this
// machine's disk in place of the NAS and report a library with no subtitles.
//
// sidecars.enabled is deliberately not consulted: it switches off the
// automatic moving, not the ability to look. Build applies it.
//
// The backend is not opened here. It is opened by the first call that needs
// it (or by Connect), so a run that turns out to have nothing to move never
// dials. A backend that fails to open reports vfs.ErrBackendDown from that
// call and every later one — it is not retried — which is what makes a run's
// Watch leave the video alone and stop. The returned cleanup must always be
// called; it closes whatever was opened and is safe to call twice.
func OpenFS(_ context.Context, cfg *config.Config, opts ...Option) (vfs.FS, func(), error) {
	noop := func() {}
	if cfg == nil {
		return nil, noop, errors.New("sidecar: nil config")
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	b, err := backendFor(cfg, o)
	if err != nil {
		return nil, noop, err
	}
	l := &lazyFS{backend: b}
	return l, func() { _ = l.Close() }, nil
}

// ResolvedAccessMode reports which backend sidecars.access resolves to —
// "local", "ssh", "stash", "cove", "off" or "none" — without opening it or checking
// that it is well-formed. `doctor` needs to know the mode ahead of the usual
// checks, to probe the stash plugin specifically; nothing else outside this
// package should ever branch on sidecars.access, or a mode added here and not
// there would be silently wrong somewhere.
func ResolvedAccessMode(cfg *config.Config) string {
	mode := strings.ToLower(strings.TrimSpace(cfg.Sidecars.Access))
	if mode == "" || mode == "auto" {
		mode = "local"
		switch {
		case cfg.UsesCove():
			mode = "cove"
		case cfg.Sidecars.SSH.Host != "":
			mode = "ssh"
		}
	}
	return mode
}

// backendFor is the one place an access mode is given a meaning. Adding a mode
// is a case here (and its name in the error below); nothing else dispatches on
// sidecars.access.
func backendFor(cfg *config.Config, o options) (backend, error) {
	switch mode := ResolvedAccessMode(cfg); mode {
	case "off", "none":
		return backend{}, ErrAccessOff
	case "local":
		return backend{
			label: vfs.NewLocal().Describe(), videos: true,
			open: func(context.Context) (vfs.FS, error) { return vfs.NewLocal(), nil },
		}, nil
	case "ssh":
		return sshBackend(cfg.Sidecars.SSH)
	case "stash":
		return stashBackend(cfg, o)
	case "cove":
		return coveBackend(cfg, o)
	default:
		return backend{}, fmt.Errorf("sidecars.access: unknown mode %q (want auto, local, ssh, stash, cove or off)", cfg.Sidecars.Access)
	}
}

// stashBackend builds the backend behind sidecars.access: stash, which reaches
// the library's sidecars through the custodian-fs Stash plugin instead of a
// mount or an SSH account (see package stashfs).
//
// The plugin sees Stash's own paths directly, so a configured path_map would
// double-translate every one of them — refused here rather than silently
// mis-mapped, the same choice sshBackend makes for a missing host or user.
//
// Opening is not free the way local's is: the plugin might not be installed,
// might be disabled, or might speak an incompatible protocol generation, and
// none of that is knowable without asking it. So `open` probes it — once, on
// first use, exactly where dialSSH would dial — and a failure there is
// reported and cached as vfs.ErrBackendDown by lazyFS, the same as a dead SSH
// connection: a run's Watch stops for a missing plugin exactly as it does for
// a dropped connection, rather than failing one video at a time.
func stashBackend(cfg *config.Config, o options) (backend, error) {
	if len(cfg.Sidecars.PathMap) > 0 {
		return backend{}, errors.New("sidecars.access is stash but sidecars.path_map is set — the plugin already sees Stash's own paths; leave path_map empty")
	}
	if o.stash == nil {
		return backend{}, errors.New("sidecars.access is stash but no Stash connection was given")
	}
	fs := stashfs.New(newExecuteRunner(o.stash), stashfs.DefaultPluginID)
	return backend{
		label: fs.Describe(),
		open: func(ctx context.Context) (vfs.FS, error) {
			if _, err := fs.Probe(ctx); err != nil {
				return nil, err
			}
			return fs, nil
		},
	}, nil
}

// coveFS is a server that moves sidecars itself (coveserver.Server).
type coveFS interface{ SidecarFS() vfs.FS }

// coveBackend builds sidecars.access: cove, which moves subtitles Cove has
// scanned as text items through Cove's API: Cove's own paths, no mount.
func coveBackend(cfg *config.Config, o options) (backend, error) {
	if len(cfg.Sidecars.PathMap) > 0 {
		return backend{}, errors.New("sidecars.access is cove but sidecars.path_map is set — Cove moves the files at its own paths; leave path_map empty")
	}
	c, ok := o.stash.(coveFS)
	if !ok {
		return backend{}, errors.New("sidecars.access is cove, which needs the server to be Cove (cove.url)")
	}
	fs := c.SidecarFS()
	k, ok := fs.(vfs.NameKeeper)
	return backend{
		label:      fs.Describe(),
		open:       func(context.Context) (vfs.FS, error) { return fs, nil },
		keepsNames: ok && k.KeepsNames(),
	}, nil
}

// sshBackend checks what can be checked without a network — a missing host or
// user is a config mistake, and belongs at startup rather than in the middle
// of a run dressed up as a dead connection.
func sshBackend(sc config.SidecarSSHConfig) (backend, error) {
	if sc.Host == "" {
		return backend{}, errors.New("sidecars.access is ssh but sidecars.ssh.host is empty")
	}
	if sc.User == "" {
		return backend{}, errors.New("sidecars.access is ssh but sidecars.ssh.user is empty")
	}
	port := sc.Port
	if port == 0 {
		port = 22
	}
	return backend{
		// The same label vfs gives the open connection, so a report reads the
		// same whether or not the run got as far as dialling.
		label: fmt.Sprintf("ssh://%s@%s", sc.User, net.JoinHostPort(sc.Host, fmt.Sprint(port))), videos: true,
		open: func(ctx context.Context) (vfs.FS, error) {
			return dialSSH(ctx, sshconn.Config{
				Host:             sc.Host,
				Port:             sc.Port,
				User:             sc.User,
				KeyFile:          sc.KeyFile,
				Passphrase:       envOrEmpty(sc.PassphraseEnv),
				Password:         envOrEmpty(sc.PasswordEnv),
				KnownHostsFile:   sc.KnownHostsFile,
				AcceptNewHostKey: sc.AcceptNewHostKey,
			})
		},
	}, nil
}

// ReachesVideos reports whether the configured backend can rename videos on
// the library's disk, not only move their subtitles.
func ReachesVideos(cfg *config.Config) bool {
	if cfg == nil || !cfg.Sidecars.Enabled {
		return false
	}
	b, err := backendFor(cfg, options{})
	return err == nil && b.videos
}

// Connect opens a backend OpenFS returned, now rather than on first use. A
// command calls it once it knows there is work, so a NAS that cannot be
// reached is reported before the confirmation prompt instead of against the
// first video. Any other filesystem is already open, and nil has nothing to
// open; both are fine.
func Connect(ctx context.Context, fs vfs.FS) error {
	if l, ok := fs.(*lazyFS); ok {
		_, err := l.get(ctx)
		return err
	}
	return nil
}

// lazyFS is a vfs.FS that opens its backend on first use.
type lazyFS struct {
	backend backend

	mu     sync.Mutex
	fs     vfs.FS
	err    error
	closed bool
}

// get returns the open backend, opening it on the first call. The outcome is
// kept either way: vfs backends do not reconnect, so neither does this.
func (l *lazyFS) get(ctx context.Context) (vfs.FS, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fs != nil || l.err != nil {
		return l.fs, l.err
	}
	if l.closed {
		l.err = fmt.Errorf("%w: %s: already closed", vfs.ErrBackendDown, l.backend.label)
		return nil, l.err
	}
	fs, err := l.backend.open(ctx)
	if err != nil {
		l.err = fmt.Errorf("%w: %s: %w", vfs.ErrBackendDown, l.backend.label, err)
		return nil, l.err
	}
	l.fs = fs
	return l.fs, nil
}

// Close closes the backend if one was opened, once. A backend that was never
// needed is never opened just to be closed.
func (l *lazyFS) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.fs == nil {
		return nil
	}
	return l.fs.Close()
}

// KeepsNames says whether the backend cannot rename, without opening it.
func (l *lazyFS) KeepsNames() bool { return l.backend.keepsNames }

// Describe names the backend without opening it: it is what reports print,
// and a report must not be what dials.
func (l *lazyFS) Describe() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fs != nil {
		return l.fs.Describe()
	}
	return l.backend.label
}

func (l *lazyFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	fs, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(ctx, dir)
}

func (l *lazyFS) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	fs, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	return fs.Open(ctx, p)
}

func (l *lazyFS) Create(ctx context.Context, p string) (io.WriteCloser, error) {
	fs, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	return fs.Create(ctx, p)
}

func (l *lazyFS) Remove(ctx context.Context, p string) error {
	fs, err := l.get(ctx)
	if err != nil {
		return err
	}
	return fs.Remove(ctx, p)
}

func (l *lazyFS) Exists(ctx context.Context, p string) (bool, error) {
	fs, err := l.get(ctx)
	if err != nil {
		return false, err
	}
	return fs.Exists(ctx, p)
}

func (l *lazyFS) MkdirAll(ctx context.Context, dir string) error {
	fs, err := l.get(ctx)
	if err != nil {
		return err
	}
	return fs.MkdirAll(ctx, dir)
}

func (l *lazyFS) Rename(ctx context.Context, src, dst string) error {
	fs, err := l.get(ctx)
	if err != nil {
		return err
	}
	return fs.Rename(ctx, src, dst)
}

func (l *lazyFS) RenameOnly(ctx context.Context, src, dst string) error {
	fs, err := l.get(ctx)
	if err != nil {
		return err
	}
	r, ok := fs.(vfs.VideoRenamer)
	if !ok {
		return fmt.Errorf("%s cannot rename a video", fs.Describe())
	}
	return r.RenameOnly(ctx, src, dst)
}

// envOrEmpty reads a named environment variable, tolerating an empty name.
// Secrets are kept in the environment rather than the config file, matching
// how the Stash API key is handled.
func envOrEmpty(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}
