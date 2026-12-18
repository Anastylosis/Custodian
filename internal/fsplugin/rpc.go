package fsplugin

import (
	"context"
	"fmt"
	"io"
	"net/rpc"
	"net/rpc/jsonrpc"
	"strings"
	"sync"
)

// PluginInput mirrors stash's pkg/plugin/common.PluginInput.
type PluginInput struct {
	ServerConnection ServerConnection `json:"server_connection"`
	Args             map[string]any   `json:"args"`
}

// PluginOutput mirrors stash's pkg/plugin/common.PluginOutput.
type PluginOutput struct {
	Error  *string `json:"error"`
	Output any     `json:"output"`
}

// Runner is the RPCRunner service Stash calls. One process serves one
// operation.
//
// The manifest declares interface: rpc rather than raw. For a process this
// short-lived either would do — there is no long task to stop gracefully —
// but rpc is the interface the owner's other plugin already runs on the same
// Stash, and a structured PluginOutput is a cleaner carrier for a structured
// Response than a line of stdout that must also stay free of log noise.
type Runner struct {
	// Log receives Stash-formatted log lines; stderr in a live plugin. Nil
	// discards them.
	Log io.Writer
	// NewRoots builds the root provider for an invocation. Nil means
	// RootsFromConnection; tests replace it.
	NewRoots func(ServerConnection) RootProvider

	mu     sync.Mutex
	cancel context.CancelFunc
}

// Run performs the operation named in input.Args. A refusal is a successful
// Run carrying a Response with ok=false — never PluginOutput.Error, which
// Stash would turn into an opaque GraphQL error.
func (r *Runner) Run(input PluginInput, output *PluginOutput) error {
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()
	defer cancel()

	newRoots := r.NewRoots
	if newRoots == nil {
		newRoots = RootsFromConnection
	}
	resp := NewHandler(newRoots(input.ServerConnection)).Handle(ctx, input.Args)
	r.audit(input.Args, resp)
	output.Output = resp
	return nil
}

// Stop cancels the operation in flight.
func (r *Runner) Stop(_ struct{}, output *bool) error {
	r.mu.Lock()
	if r.cancel != nil {
		r.cancel()
	}
	r.mu.Unlock()
	*output = true
	return nil
}

// Stash reads plugin logs from stderr, a control-character envelope selecting
// the level: SOH, the level byte, STX, then the message.
const (
	logPrefixInfo    = "\x01i\x02"
	logPrefixWarning = "\x01w\x02"
)

// audit leaves a trace in Stash's log of everything that changed a file, and
// of everything that was refused. This is a mutation endpoint on someone's
// server: what it did, and what it was asked to do and would not, should be
// readable there without custodian's own ledger. Refusals go out at warning
// because Stash drops info lines at the log level many instances run at.
// Content is never logged.
func (r *Runner) audit(args map[string]any, resp Response) {
	if r.Log == nil {
		return
	}
	op, _ := args["op"].(string)
	var what string
	switch op {
	case "rename":
		what = fmt.Sprintf("rename %q -> %q", argPath(args, "src"), argPath(args, "dst"))
	case "remove", "write", "mkdirall":
		what = fmt.Sprintf("%s %q", op, argPath(args, "path"))
	default:
		if resp.OK {
			return // reads are not worth a line each
		}
		name := op
		switch op {
		case "readdir", "exists", "read", "version", "roots":
		default:
			name = fmt.Sprintf("%q", op) // the caller's own string
		}
		what = fmt.Sprintf("%s %q", name, argPath(args, "path"))
	}
	line := logPrefixInfo + "custodian-fs: " + what
	if !resp.OK {
		line = logPrefixWarning + "custodian-fs: refused " + what + ": " + resp.Code + ": " + resp.Message
	}
	// A newline inside the message would make Stash read the rest as a
	// separate, unprefixed line.
	_, _ = fmt.Fprintln(r.Log, strings.NewReplacer("\n", " ", "\r", " ").Replace(line))
}

// MaxFrameBytes bounds what one session reads from Stash: a MaxContentBytes
// write in base64 plus the envelope.
const MaxFrameBytes = MaxContentBytes/3*4 + 4<<20

// stdio adapts a reader and a writer into the single ReadWriteCloser net/rpc
// wants.
type stdio struct {
	io.Reader
	io.Writer
}

func (stdio) Close() error { return nil }

// Serve speaks Stash's RPC plugin protocol over in and out until in closes,
// which is how Stash tells a plugin the session is over. The protocol is
// net/rpc with the JSON-RPC codec and a service named RPCRunner — small enough
// to implement here rather than import the whole stash module for it.
func Serve(in io.Reader, out io.Writer, r *Runner) error {
	// One session is one call; a frame past the largest legal write ends it
	// instead of being read into memory whole.
	in = io.LimitReader(in, MaxFrameBytes)
	s := rpc.NewServer()
	if err := s.RegisterName("RPCRunner", r); err != nil {
		return err
	}
	s.ServeCodec(jsonrpc.NewServerCodec(stdio{in, out}))
	return nil
}
