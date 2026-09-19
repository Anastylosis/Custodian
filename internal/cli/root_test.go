package cli

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// `custodian` with no arguments is the tool's front page: the chain, in the
// order it is meant to be run. A command that exists but is not listed there
// is a command nobody will find, so the two lists have to agree exactly.
func TestChainListsEveryRegisteredCommand(t *testing.T) {
	root := NewRootCmd("test", "none", "never")

	registered := map[string]bool{}
	for _, c := range root.Commands() {
		if c.Name() == "help" || c.Name() == "completion" {
			continue
		}
		registered[c.Name()] = true
	}

	listed := map[string]bool{}
	for _, c := range chain {
		if listed[c.name] {
			t.Errorf("%s appears twice in the chain", c.name)
		}
		listed[c.name] = true
		if !registered[c.name] {
			t.Errorf("chain lists %q, which is not a registered command", c.name)
		}
		if c.what == "" {
			t.Errorf("chain entry %q has no description", c.name)
		}
	}
	for name := range registered {
		if !listed[name] {
			t.Errorf("command %q is registered but missing from the chain listing", name)
		}
	}
}

func TestNoArgsPrintsTheChainInOrder(t *testing.T) {
	root := NewRootCmd("test", "none", "never")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(nil)
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	text := out.String()
	at := -1
	for _, c := range chain {
		i := strings.Index(text, "  "+c.name+" ")
		if i < 0 {
			t.Fatalf("%q missing from the no-args output:\n%s", c.name, text)
		}
		if i < at {
			t.Errorf("%q is printed out of chain order", c.name)
		}
		at = i
	}
	if !strings.Contains(text, "--commit") {
		t.Error("the no-args output should say writes are dry runs until --commit")
	}
}

// lockedBuffer is a bytes.Buffer the handler's goroutine and the test can
// both touch.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakeSignals stands in for signal.NotifyContext: deliver cancels the context
// the way a SIGINT would, and released counts how often the handler was let go.
type fakeSignals struct {
	mu       sync.Mutex
	deliver  context.CancelFunc
	signals  []os.Signal
	released int
}

func (f *fakeSignals) install(t *testing.T) {
	t.Helper()
	orig := notifyContext
	t.Cleanup(func() { notifyContext = orig })
	notifyContext = func(parent context.Context, sigs ...os.Signal) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		f.mu.Lock()
		f.deliver, f.signals = cancel, sigs
		f.mu.Unlock()
		return ctx, func() {
			f.mu.Lock()
			f.released++
			f.mu.Unlock()
			cancel()
		}
	}
}

func (f *fakeSignals) releases() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.released
}

func TestInterruptibleCancelsOnASignalAndSaysWhatHappensNext(t *testing.T) {
	var sig fakeSignals
	sig.install(t)
	var stderr lockedBuffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)

	ctx, release := interruptible(cmd)
	defer release()
	if len(sig.signals) != 2 {
		t.Fatalf("signals watched = %v, want SIGINT and SIGTERM", sig.signals)
	}
	if ctx.Err() != nil {
		t.Fatal("the context is cancelled before any signal")
	}

	sig.deliver()
	<-ctx.Done()
	// The handler lets go after the first signal, so a second Ctrl-C kills.
	deadline := time.Now().Add(5 * time.Second)
	for sig.releases() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if sig.releases() == 0 {
		t.Fatal("the signal handler was not released after the first signal")
	}
	for _, want := range []string{"interrupted", "finishing the write in flight", "Ctrl-C again"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, missing %q", stderr.String(), want)
		}
	}
}

// parentKey marks the command's own context, to see it handed down.
type parentKey struct{}

func TestInterruptibleReleasedWithoutASignalSaysNothing(t *testing.T) {
	var sig fakeSignals
	sig.install(t)
	var stderr lockedBuffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	cmd.SetContext(context.WithValue(context.Background(), parentKey{}, "parent"))

	ctx, release := interruptible(cmd)
	if ctx.Value(parentKey{}) != "parent" {
		t.Error("the command's own context is not the parent of the run's")
	}
	release()
	release() // deferred and called: must be safe twice
	if got := sig.releases(); got != 1 {
		t.Errorf("handler released %d times, want once", got)
	}
	time.Sleep(10 * time.Millisecond)
	if stderr.String() != "" {
		t.Errorf("stderr = %q, want nothing for a run nobody interrupted", stderr.String())
	}
}

// The three commands that write and can be stopped half-way all run under it,
// and undo knows which directory it must never restore into.
func TestUndoTakesTheQuarantineDir(t *testing.T) {
	cmd := newUndoCmd()
	f := cmd.Flags().Lookup("quarantine-dir")
	if f == nil {
		t.Fatal("undo has no --quarantine-dir flag")
	}
	if f.DefValue != "" {
		t.Errorf("--quarantine-dir default = %q, want empty so quarantine.dir applies", f.DefValue)
	}
	for _, want := range []string{"part-way", "never into the quarantine", "Ctrl-C"} {
		if !strings.Contains(cmd.Long, want) {
			t.Errorf("undo help is missing %q", want)
		}
	}
}
