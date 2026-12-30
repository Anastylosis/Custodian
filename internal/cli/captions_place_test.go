package cli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/subs"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

func TestCaptionsAreLoggedAndStopBetweenFiles(t *testing.T) {
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	fs := vfs.NewMem("/in/a.srt", "/in/b.srt", "/in/c.srt", "/data/b.en.srt")
	env := &captionsEnv{libFS: fs, srcFS: fs, mp: mp}
	var moves []subs.Placement
	for i, n := range []string{"b", "a", "c"} {
		src, dst := "/in/"+n+".srt", "/data/"+n+".en.srt"
		moves = append(moves, subs.Placement{SrcStash: src, SrcLocal: src, DstStash: dst, DstLocal: dst, SceneID: string(rune('1' + i))})
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	res, err := env.place(ctx, l, &config.Config{Sidecars: config.SidecarsConfig{Extensions: []string{"srt"}}}, moves, func() {
		if n++; n == 2 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || len(res.Moved) != 1 || len(res.Skipped)+len(res.Failed) != 1 {
		t.Fatalf("%v %+v", err, res)
	}
	for p, want := range map[string]bool{"/in/a.srt": false, "/data/a.en.srt": true, "/in/b.srt": true, "/in/c.srt": true} {
		if ok, _ := fs.Exists(context.Background(), p); ok != want {
			t.Errorf("%s: %v", p, ok)
		}
	}
	log, err := l.Mutations(context.Background(), 0)
	if err != nil || len(log) != 2 {
		t.Fatalf("%v %+v", err, log)
	}
	if a := log[0]; a.Kind != "caption" || a.From != "/in/a.srt" || a.To != "/data/a.en.srt" || a.OK == nil || !*a.OK {
		t.Errorf("%+v", a)
	}
	if b := log[1]; b.OK == nil || *b.OK || !strings.Contains(b.Note, "exist") {
		t.Errorf("%+v", b)
	}
	if run, err := l.LastRunOfKind(context.Background(), "captions"); err != nil || run == nil || run.FinishedAt == "" {
		t.Errorf("%v %+v", err, run)
	}
}
