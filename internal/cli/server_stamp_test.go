package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

// A ledger is stamped with its server on the first write and refused for another.
func TestALedgerKeepsToItsServer(t *testing.T) {
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	stash := &config.Config{Stash: config.Stash{URL: "http://stash:9999/"}}
	cove := &config.Config{Stash: config.Stash{URL: "http://stash:9999"}, Cove: config.Cove{URL: "http://cove:5073"}}

	if err := checkServer(l, cove, false); err != nil {
		t.Fatalf("a reader on an unstamped ledger: %v", err)
	}
	if err := checkServer(l, stash, true); err != nil {
		t.Fatalf("first writer: %v", err)
	}
	if err := checkServer(l, &config.Config{Stash: config.Stash{URL: "http://stash:9999"}}, false); err != nil {
		t.Errorf("same server, no trailing slash: %v", err)
	}
	if err := checkServer(l, cove, true); err == nil || !strings.Contains(err.Error(), "mirrors stash at http://stash:9999") {
		t.Errorf("cove on a stash ledger: %v", err)
	}
}

// The same kind of server at a new address is accepted only on sync --rebind-server.
func TestRebindServerAcceptsANewAddress(t *testing.T) {
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := checkServer(l, &config.Config{Stash: config.Stash{URL: "http://old:9999"}}, true); err != nil {
		t.Fatal(err)
	}
	moved := &config.Config{Stash: config.Stash{URL: "https://new"}}
	if err := checkServer(l, moved, true); err == nil || !strings.Contains(err.Error(), "--rebind-server") {
		t.Fatalf("moved without rebind: %v", err)
	}
	rebindServer = true
	defer func() { rebindServer = false }()
	if err := checkServer(l, moved, true); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	rebindServer = false
	if err := checkServer(l, moved, false); err != nil {
		t.Errorf("after rebind: %v", err)
	}
}
