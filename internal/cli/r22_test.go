package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// A scan with Stash down stops, so the groups phash found stay.
func TestR22AnOutageDoesNotRetirePhashGroups(t *testing.T) {
	ctx := context.Background()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	sc := func(id, h string) stash.Scene {
		return stash.Scene{ID: id, UpdatedAt: "2024-01-01 00:00:00", Files: []stash.File{{ID: "f" + id, Duration: 100, Size: 1000,
			Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: h}}}}}
	}
	run, _ := l.BeginRun(ctx, "full", "")
	if err := l.UpsertScenes(ctx, run, []stash.Scene{sc("1", "h1"), sc("2", "h2")}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{"findDuplicateScenes":[[{"id":"1","files":[{"id":"f1"}]},{"id":"2","files":[{"id":"f2"}]}]]}}`)
	}))
	t.Cleanup(srv.Close)
	up := stash.NewClient(srv.URL)
	if _, err := evidence.Run(ctx, l, []evidence.Generator{evidence.StashIDGenerator{}, evidence.PhashGenerator{Client: up, Distance: 4, DurationDiff: 1}}, evidence.Policy{}); err != nil {
		t.Fatal(err)
	}
	before, _ := l.Groups(ctx, ledger.GroupFilter{})

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	down := stash.NewClient("http://" + addr)
	if err := phashReachable(ctx, []evidence.Generator{evidence.StashIDGenerator{}, evidence.PhashGenerator{Client: down, Distance: 4, DurationDiff: 1}}, down); err == nil {
		t.Fatal("scan with Stash down went ahead")
	}
	after, _ := l.Groups(ctx, ledger.GroupFilter{})
	if len(before) == 1 && len(after) == 0 {
		t.Errorf("phash group retired: %d live groups -> %d", len(before), len(after))
	}
}
