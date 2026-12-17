package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/coveserver"
	"github.com/Anastylosis/Custodian/internal/evidence"
)

func coveConfig() *config.Config {
	return &config.Config{Stash: config.Stash{URL: "http://stash:9999"}, Cove: config.Cove{URL: "http://cove:5073", PasswordEnv: "CUSTODIAN_TEST_COVE_PW"}}
}

func TestNewServerBuildsACoveClient(t *testing.T) {
	cfg := coveConfig()
	srv, err := newServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.(*coveserver.Server); !ok {
		t.Errorf("newServer = %T, want a Cove server", srv)
	}

	cfg.Cove.Username = "admin"
	t.Setenv("CUSTODIAN_TEST_COVE_PW", "")
	if _, err := newServer(cfg); err == nil || !strings.Contains(err.Error(), "CUSTODIAN_TEST_COVE_PW") {
		t.Errorf("a username without a password: err = %v", err)
	}
	t.Setenv("CUSTODIAN_TEST_COVE_PW", "pw")
	if _, err := newServer(cfg); err != nil {
		t.Errorf("with a password: %v", err)
	}
}

func TestScanRefusesAPhashDistanceCoveWouldCap(t *testing.T) {
	cfg := coveConfig()
	phash := []evidence.Generator{evidence.PhashGenerator{}}
	cfg.Scan.PhashDistance = 16
	if err := phashDistanceAllowed(cfg, phash); err != nil {
		t.Errorf("16: %v", err)
	}
	cfg.Scan.PhashDistance = 17
	if err := phashDistanceAllowed(cfg, phash); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("17: err = %v", err)
	}
	if err := phashDistanceAllowed(cfg, []evidence.Generator{evidence.StashIDGenerator{}}); err != nil {
		t.Errorf("17 without phash: %v", err)
	}
	cfg.Cove.URL = ""
	if err := phashDistanceAllowed(cfg, phash); err != nil {
		t.Errorf("17 on Stash: %v", err)
	}
}

func TestBuildGeneratorsKeepsPhashOnCove(t *testing.T) {
	cfg := coveConfig()
	cfg.Stash.URL = ""
	gens, notes := buildGenerators([]string{"phash"}, cfg, nil)
	if len(gens) != 1 || len(notes) != 0 {
		t.Errorf("gens %d, notes %v: phash must run on Cove without a stash.url", len(gens), notes)
	}
}

func TestDoctorSidecarsSkipsThePluginOnCove(t *testing.T) {
	cfg := coveConfig()
	cfg.Sidecars = config.SidecarsConfig{Enabled: true, Access: "stash"}
	cmd, out := newDoctorTestCmd("")
	if failed := doctorSidecars(context.Background(), cmd, cfg, newDoctorTestLedger(t), nil); failed != 0 {
		t.Errorf("failed = %d", failed)
	}
	if !strings.Contains(out.String(), "plugin:    not checked") {
		t.Errorf("output:\n%s", out)
	}
}

// doctor names the server it reached, with Cove's version unprefixed, and
// checks the quarantine directory is a folder inside Cove's library.
func TestDoctorNamesCove(t *testing.T) {
	for _, quarantine := range []string{"/data/_quarantine", "/data/elsewhere"} {
		out := doctorOnCove(t, quarantine)
		if !strings.Contains(out, "cove:      1.8.0 at ") {
			t.Errorf("output is missing the version line:\n%s", out)
		}
		want := "quarantine: /data/_quarantine exists inside the library"
		if quarantine != "/data/_quarantine" {
			want = "quarantine: /data/elsewhere does not exist on the Cove server"
		}
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

func doctorOnCove(t *testing.T, quarantine string) string {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/system/status":
			_, _ = w.Write([]byte(`{"version":"1.8.0"}`))
		case "/api/system/stats":
			_, _ = w.Write([]byte(`{"videoCount":0}`))
		case "/api/metadata/library-folders":
			if r.URL.Query().Get("path") == "" {
				_, _ = w.Write([]byte(`[{"name":"data","path":"/data","hasChildren":true}]`))
			} else {
				_, _ = w.Write([]byte(`[{"name":"_quarantine","path":"/data/_quarantine","hasChildren":false}]`))
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := "cove:\n  url: " + srv.URL + "\nquarantine:\n  dir: " + quarantine + "\nsidecars:\n  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	root := NewRootCmd("test", "", "")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--config", cfgPath, "doctor", "--ledger", filepath.Join(dir, "l.sqlite")})
	defer func() { flagConfigPath = "" }()
	_ = root.Execute()
	return out.String()
}

func TestCommandsCoveCannotRunYetStopFirst(t *testing.T) {
	if err := refuseOnCove(coveConfig(), "canon"); !errors.Is(err, coveserver.ErrNotSupported) || err.Error() != "cove: `custodian canon` is not supported yet" {
		t.Errorf("err = %v", err)
	}
	if err := refuseOnCove(&config.Config{Stash: config.Stash{URL: "http://stash:9999"}}, "canon"); err != nil {
		t.Errorf("on Stash: %v", err)
	}
}
