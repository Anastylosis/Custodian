// Package stashfs is a vfs.FS that reaches the library's sidecar files through
// Stash itself: every operation is a runPluginOperation call to the
// custodian-fs plugin (package fsplugin), which performs it on the server.
//
// Why this exists: the local backend needs the library mounted on the machine
// running custodian, and the SSH backend needs an account on the server, keys
// and a known_hosts entry. Both are setup an operator has to do and keep
// working, and both fail in ways that have nothing to do with Stash. The
// GraphQL connection, on the other hand, is already there — custodian cannot
// run without it — so a plugin on the far end of it makes sidecar moves work
// with no second channel at all.
//
// It lives outside package vfs because vfs stays dependency-free (REBUILD.md):
// this backend knows about Stash, and vfs must not.
//
// Paths are Stash-server strings — /data/lib/clip.en.srt, or B:\lib\clip.en.srt
// on a Windows server — and are handed to the plugin verbatim. Nothing in this
// package applies path/filepath, or any other path arithmetic, to them: they
// belong to another machine, and only the plugin, which runs there, knows what
// they mean.
//
// The plugin refuses anything outside Stash's library roots and anything that
// is not a subtitle sidecar. Those refusals arrive here as ordinary errors; the
// two the vfs contract names, "exists" and "not_exist", are mapped to
// vfs.ErrExist and vfs.ErrNotExist by their response code, never by message.
package stashfs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/Anastylosis/Custodian/internal/vfs"
)

// DefaultPluginID is the id Stash derives from the manifest's filename,
// custodian-fs.yml.
const DefaultPluginID = "custodian-fs"

// Protocol is the wire-format generation this client speaks. It must match
// fsplugin.Protocol; the two are separate constants, rather than one imported
// from the other, because they are compiled into different binaries that are
// installed and upgraded independently — which is exactly the mismatch Probe
// is there to report.
const Protocol = 1

// MaxContentBytes mirrors the plugin's cap on a single read or write, so an
// oversized file is refused before it is encoded and sent rather than after.
const MaxContentBytes = 16 << 20

// Response codes, as package fsplugin defines them.
const (
	codeExists   = "exists"
	codeNotExist = "not_exist"
	codeTooLarge = "too_large"
	codeRoots    = "roots"
)

// ErrTooLarge is returned when a file exceeds MaxContentBytes. Content crosses
// the wire inside a GraphQL request, so this backend is for subtitles, not for
// anything that would need streaming.
var ErrTooLarge = errors.New("stashfs: file exceeds the plugin's size limit")

// ErrPluginUnavailable is returned by Probe when the plugin did not answer at
// all: not installed, disabled, or not executable on the server.
var ErrPluginUnavailable = errors.New("stashfs: the custodian-fs plugin did not answer")

// ErrPluginNoRoots is returned when the plugin answered but cannot read
// Stash's library roots, so no operation can succeed. It is also ErrBackendDown.
var ErrPluginNoRoots = errors.New("stashfs: the custodian-fs plugin cannot read Stash's library roots")

// ErrPluginIncompatible is returned by Probe when a plugin answered but speaks
// a different protocol generation than this client.
var ErrPluginIncompatible = errors.New("stashfs: the custodian-fs plugin is an incompatible version")

// Runner is the one Stash call this backend needs.
//
// *stash.Client satisfies it; it is an interface so tests can drive the real
// plugin logic through it without a Stash.
type Runner interface {
	RunPluginOperation(ctx context.Context, pluginID string, args map[string]any) (json.RawMessage, error)
}

// FS is a vfs.FS backed by the custodian-fs Stash plugin.
type FS struct {
	runner   Runner
	pluginID string

	mu   sync.Mutex
	down error // sticky, like vfs.SSH: once the plugin stops answering, every call fails
}

// New returns an FS that calls pluginID through r. An empty pluginID means
// DefaultPluginID.
func New(r Runner, pluginID string) *FS {
	if pluginID == "" {
		pluginID = DefaultPluginID
	}
	return &FS{runner: r, pluginID: pluginID}
}

// response is the plugin's answer; see fsplugin.Response.
type response struct {
	OK       bool    `json:"ok"`
	Code     string  `json:"code"`
	Message  string  `json:"message"`
	Entries  []entry `json:"entries"`
	Exists   bool    `json:"exists"`
	Content  string  `json:"content"`
	Size     int64   `json:"size"`
	Version  string  `json:"version"`
	Protocol int     `json:"protocol"`
}

type entry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
	Link  bool   `json:"link"`
}

// call runs one operation and turns a refusal into an error.
func (f *FS) call(ctx context.Context, args map[string]any) (response, error) {
	resp, err := f.invoke(ctx, args)
	if err != nil {
		return response{}, err
	}
	if !resp.OK {
		op, _ := args["op"].(string)
		err := refusal(op, resp)
		if resp.Code == codeRoots {
			err = f.markDown(err)
		}
		return response{}, err
	}
	return resp, nil
}

func (f *FS) markDown(err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down == nil {
		f.down = err
	}
	return f.down
}

func (f *FS) isDown() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down
}

// invoke runs one operation and returns the plugin's answer, refusal or not.
// An error here means no answer was had at all.
func (f *FS) invoke(ctx context.Context, args map[string]any) (response, error) {
	if f == nil || f.runner == nil {
		return response{}, errors.New("stashfs: no Stash connection")
	}
	// Checked here as well as inside the transport: a cancelled run must not
	// start another mutation on the server, and a Runner is not obliged to
	// look.
	if err := ctx.Err(); err != nil {
		return response{}, err
	}
	if err := f.isDown(); err != nil {
		return response{}, err
	}
	op, _ := args["op"].(string)
	raw, err := f.runner.RunPluginOperation(ctx, f.pluginID, args)
	if err != nil && ctx.Err() == nil && readOnly[op] {
		// One slow or dropped call is not an outage; a mutation is never
		// sent twice, since the first may have happened.
		raw, err = f.runner.RunPluginOperation(ctx, f.pluginID, args)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return response{}, fmt.Errorf("stashfs: %s via plugin %q: %w", op, f.pluginID, err)
		}
		return response{}, f.markDown(fmt.Errorf("%w: stashfs: %s via plugin %q: %w", vfs.ErrBackendDown, op, f.pluginID, err))
	}
	// Stash answers null for a plugin that produced no output.
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return response{}, f.markDown(fmt.Errorf("%w: %w: %s via plugin %q returned nothing",
			vfs.ErrBackendDown, ErrPluginUnavailable, op, f.pluginID))
	}
	var resp response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return response{}, f.markDown(fmt.Errorf("%w: stashfs: the plugin's answer to %s is not its format: %w", vfs.ErrBackendDown, op, err))
	}
	if !resp.OK && resp.Code == "" {
		// Every refusal the plugin makes carries a code; one without is not
		// the plugin answering.
		return response{}, f.markDown(fmt.Errorf("%w: stashfs: %s answered with no code: %s", vfs.ErrBackendDown, op, resp.Message))
	}
	return resp, nil
}

var readOnly = map[string]bool{"version": true, "roots": true, "readdir": true, "exists": true, "read": true}

// refusal maps a failed response to an error, by code. The plugin's message
// already names the path, so it is kept whole.
func refusal(op string, resp response) error {
	msg := resp.Message
	if msg == "" {
		msg = "no message"
	}
	switch resp.Code {
	case codeExists:
		return fmt.Errorf("%w: %s", vfs.ErrExist, msg)
	case codeNotExist:
		return fmt.Errorf("%w: %s", vfs.ErrNotExist, msg)
	case codeTooLarge:
		return fmt.Errorf("%w: %s", ErrTooLarge, msg)
	case codeRoots:
		return fmt.Errorf("%w: %w: %s", vfs.ErrBackendDown, ErrPluginNoRoots, msg)
	case "":
		return fmt.Errorf("stashfs: %s refused by the plugin: %s", op, msg)
	default:
		return fmt.Errorf("stashfs: %s refused by the plugin (%s): %s", op, resp.Code, msg)
	}
}

// Describe names the backend for diagnostics.
func (f *FS) Describe() string { return "stash plugin " + f.pluginID }

// Close is a no-op: the connection belongs to the Stash client, not to this.
func (f *FS) Close() error { return nil }

// ReadDir lists dir. The plugin answers a missing directory with an empty
// listing, which is the vfs contract.
func (f *FS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	resp, err := f.call(ctx, map[string]any{"op": "readdir", "path": dir})
	if err != nil {
		return nil, err
	}
	if len(resp.Entries) == 0 {
		return nil, nil
	}
	out := make([]vfs.Entry, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		out = append(out, vfs.Entry{Name: e.Name, IsDir: e.IsDir, Size: e.Size, Link: e.Link})
	}
	return out, nil
}

// Open fetches the whole file and returns it as a reader. There is nothing to
// stream: one operation is one request and one answer.
func (f *FS) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	resp, err := f.call(ctx, map[string]any{"op": "read", "path": p})
	if err != nil {
		return nil, err
	}
	body, err := base64.StdEncoding.DecodeString(resp.Content)
	if err != nil {
		return nil, fmt.Errorf("stashfs: decoding %q: %w", p, err)
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

// Create returns a writer that buffers in memory and sends the file when it is
// closed, so the error that matters comes from Close — which vfs.Move checks.
//
// Unlike the vfs contract's wording, the plugin does not truncate an existing
// sidecar: Close fails with vfs.ErrExist instead. Only a leftover ".sj-partial"
// temporary is replaced. See fsplugin's write for why.
func (f *FS) Create(ctx context.Context, p string) (io.WriteCloser, error) {
	if f == nil || f.runner == nil {
		return nil, errors.New("stashfs: no Stash connection")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &writer{fs: f, ctx: ctx, path: p}, nil
}

// writer is the buffer behind Create.
type writer struct {
	fs     *FS
	ctx    context.Context
	path   string
	buf    bytes.Buffer
	closed bool
	// over records that the cap was hit, so Close refuses rather than send a
	// truncated file.
	over bool
}

func (w *writer) Write(b []byte) (int, error) {
	if w.closed {
		return 0, fmt.Errorf("stashfs: write to %q after close", w.path)
	}
	if w.buf.Len()+len(b) > MaxContentBytes {
		w.over = true
		return 0, fmt.Errorf("%w: %q is over %d bytes", ErrTooLarge, w.path, MaxContentBytes)
	}
	return w.buf.Write(b)
}

// Close sends the buffered content. A second Close is a no-op, so a deferred
// safety-net close cannot send the file twice.
func (w *writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.over {
		return fmt.Errorf("%w: %q was not written", ErrTooLarge, w.path)
	}
	_, err := w.fs.call(w.ctx, map[string]any{
		"op":      "write",
		"path":    w.path,
		"content": base64.StdEncoding.EncodeToString(w.buf.Bytes()),
	})
	return err
}

// Remove deletes a sidecar. A missing file is not an error, as with the other
// backends.
func (f *FS) Remove(ctx context.Context, p string) error {
	_, err := f.call(ctx, map[string]any{"op": "remove", "path": p})
	return err
}

// Exists reports whether p exists.
func (f *FS) Exists(ctx context.Context, p string) (bool, error) {
	resp, err := f.call(ctx, map[string]any{"op": "exists", "path": p})
	if err != nil {
		return false, err
	}
	return resp.Exists, nil
}

// MkdirAll creates dir and any missing parents.
func (f *FS) MkdirAll(ctx context.Context, dir string) error {
	_, err := f.call(ctx, map[string]any{"op": "mkdirall", "path": dir})
	return err
}

// Rename moves src to dst on the server. The plugin never overwrites, creates
// dst's directory, and falls back to a verified copy across filesystems — the
// whole of the vfs contract, in one call.
func (f *FS) Rename(ctx context.Context, src, dst string) error {
	_, err := f.call(ctx, map[string]any{"op": "rename", "src": src, "dst": dst})
	return err
}

// Info is what Probe learned about the installed plugin.
type Info struct {
	Version  string
	Protocol int
}

// Probe asks the plugin for its version, so `doctor` can tell a plugin that is
// missing or disabled (ErrPluginUnavailable) from one that is installed but
// too old or too new for this custodian (ErrPluginIncompatible) — two
// situations with different fixes that otherwise both surface as the first
// sidecar move failing. It then asks for the library roots, so a plugin that
// cannot call back into Stash is reported before a run starts.
func (f *FS) Probe(ctx context.Context) (Info, error) {
	resp, err := f.invoke(ctx, map[string]any{"op": "version"})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPluginUnavailable) {
			return Info{}, err
		}
		return Info{}, fmt.Errorf("%w (is it installed and enabled in Stash, and built for the server's architecture?): %w", ErrPluginUnavailable, err)
	}
	if !resp.OK {
		// Something answered in the plugin's own format and did not know the
		// question: a build from before the version operation existed.
		return Info{}, fmt.Errorf("%w: it answered the version check with %q (%s)", ErrPluginIncompatible, resp.Code, resp.Message)
	}
	info := Info{Version: resp.Version, Protocol: resp.Protocol}
	if resp.Protocol != Protocol {
		return info, fmt.Errorf("%w: plugin %s speaks protocol %d, this custodian speaks %d; upgrade whichever is older",
			ErrPluginIncompatible, resp.Version, resp.Protocol, Protocol)
	}
	resp, err = f.invoke(ctx, map[string]any{"op": "roots"})
	if err != nil {
		return info, err
	}
	switch {
	case resp.OK:
		return info, nil
	case resp.Code == "bad_request":
		return info, fmt.Errorf("%w: plugin %s does not know the roots check; install the plugin built with this custodian",
			ErrPluginIncompatible, resp.Version)
	default:
		return info, f.markDown(refusal("roots", resp))
	}
}

var _ vfs.FS = (*FS)(nil)
