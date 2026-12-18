package cli

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	stash "github.com/Anastylosis/stash-go"
)

func TestAnUnreachableStashFailsAPhashScan(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing answers there now
	client := stash.NewClient("http://" + addr)
	if err := phashReachable(context.Background(), []evidence.Generator{evidence.StashIDGenerator{}}, client); err != nil {
		t.Errorf("no phash asked for: err = %v, want nil", err)
	}
	err = phashReachable(context.Background(), []evidence.Generator{evidence.StashIDGenerator{}, evidence.PhashGenerator{Client: client}}, client)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("err = %v, want the scan refused", err)
	}
}
