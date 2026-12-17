package cli

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	stash "github.com/Anastylosis/stash-go"
)

func TestAnUnreachableStashSkipsPhashWithANote(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing answers there now
	client := stash.NewClient("http://" + addr)
	gens := []evidence.Generator{evidence.StashIDGenerator{}, evidence.PhashGenerator{Client: client}}
	gens, notes := dropUnreachablePhash(context.Background(), gens, nil, client)
	if len(gens) != 1 || gens[0].Name() != "stash_id" || len(notes) != 1 || !strings.Contains(notes[0], "skipping phash") {
		t.Errorf("gens %v notes %q; want phash dropped with a note, the rest kept", gens, notes)
	}
}
