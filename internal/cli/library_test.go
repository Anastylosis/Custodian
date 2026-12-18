package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
)

func TestLocalDirCandidate(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, ok := localDirCandidate(""); ok || got != "" {
		t.Errorf("localDirCandidate(\"\") = %q, %v, want \"\", false", got, ok)
	}
	if got, ok := localDirCandidate(file); ok || got != "" {
		t.Errorf("localDirCandidate(file) = %q, %v, want \"\", false", got, ok)
	}
	if got, ok := localDirCandidate(filepath.Join(dir, "nope")); ok || got != "" {
		t.Errorf("localDirCandidate(missing) = %q, %v, want \"\", false", got, ok)
	}
	got, ok := localDirCandidate(dir)
	if !ok {
		t.Fatalf("localDirCandidate(%q) = _, false, want true", dir)
	}
	want, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("localDirCandidate(%q) = %q, want %q", dir, got, want)
	}
}

func TestLocalDirCandidate_ExpandsTilde(t *testing.T) {
	home := t.TempDir()
	// os.UserHomeDir reads USERPROFILE on Windows, not HOME — both must be
	// set for the tilde expansion to land in the temp home on every OS.
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sub := filepath.Join(home, "Videos")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	got, ok := localDirCandidate("~/Videos")
	if !ok {
		t.Fatal("localDirCandidate(~/Videos) = _, false, want true")
	}
	want, err := filepath.Abs(sub)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("localDirCandidate(~/Videos) = %q, want %q", got, want)
	}
}

func TestPathMapper(t *testing.T) {
	cfg := &config.Config{
		Sidecars: config.SidecarsConfig{
			PathMap: []config.PathMapRule{
				{Stash: "/data", Local: "/mnt/videos"},
			},
		},
	}
	m, err := pathMapper(cfg)
	if err != nil {
		t.Fatalf("pathMapper: %v", err)
	}
	got, err := m.ToLocal("/data/a.mp4")
	if err != nil {
		t.Fatalf("ToLocal: %v", err)
	}
	if want := "/mnt/videos/a.mp4"; got != want {
		t.Errorf("ToLocal = %q, want %q", got, want)
	}
}

func TestPathMapper_InvalidRuleErrors(t *testing.T) {
	cfg := &config.Config{
		Sidecars: config.SidecarsConfig{
			PathMap: []config.PathMapRule{
				{Stash: "relative", Local: "/mnt/videos"},
			},
		},
	}
	if _, err := pathMapper(cfg); err == nil {
		t.Fatal("expected an error for a relative stash prefix")
	}
}

func TestOpenLibraryFS_LocalByDefault(t *testing.T) {
	cfg := &config.Config{}
	fs, cleanup, err := openLibraryFS(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("openLibraryFS: %v", err)
	}
	defer cleanup()
	if fs.Describe() != "local filesystem" {
		t.Errorf("Describe = %q, want local filesystem", fs.Describe())
	}
}

func TestOpenLibraryFS_ExplicitLocal(t *testing.T) {
	cfg := &config.Config{Sidecars: config.SidecarsConfig{Access: "local"}}
	fs, cleanup, err := openLibraryFS(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("openLibraryFS: %v", err)
	}
	defer cleanup()
	if fs.Describe() != "local filesystem" {
		t.Errorf("Describe = %q, want local filesystem", fs.Describe())
	}
}

// captions and the chain must read sidecars.access the same way: a spelling
// that means ssh (or nothing at all) to one may not mean "this machine's disk"
// to the other. No case here dials — the backend is opened on first use — so
// the ssh rows are told apart by what they describe.
func TestOpenLibraryFS_ReadsAccessTheWayTheChainDoes(t *testing.T) {
	ssh := config.SidecarSSHConfig{Host: "nas.invalid", User: "me"}
	for _, tc := range []struct {
		name     string
		access   string
		ssh      config.SidecarSSHConfig
		describe string
		wantErr  string
	}{
		{name: "auto picks ssh when a host is configured", access: "auto", ssh: ssh, describe: "ssh://me@nas.invalid:22"},
		{name: "empty picks ssh when a host is configured", access: "", ssh: ssh, describe: "ssh://me@nas.invalid:22"},
		{name: "mixed-case ssh", access: " SSH ", ssh: ssh, describe: "ssh://me@nas.invalid:22"},
		{name: "mixed-case auto", access: "Auto", ssh: ssh, describe: "ssh://me@nas.invalid:22"},
		{name: "mixed-case local", access: "Local", ssh: ssh, describe: "local filesystem"},
		{name: "off is not local", access: "off", wantErr: "sidecars.access is off"},
		{name: "none is not local", access: "None", wantErr: "sidecars.access is off"},
		{name: "a typo is not local", access: "lcoal", wantErr: `unknown mode "lcoal"`},
		{name: "a typo next to a host is not local", access: "shh", ssh: ssh, wantErr: `unknown mode "shh"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Sidecars: config.SidecarsConfig{Access: tc.access, SSH: tc.ssh}}
			fs, cleanup, err := openLibraryFS(context.Background(), cfg, nil)
			defer cleanup()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("openLibraryFS(access=%q) = (%v, %v), want an error containing %q", tc.access, fs, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("openLibraryFS(access=%q): %v", tc.access, err)
			}
			if got := fs.Describe(); got != tc.describe {
				t.Errorf("Describe() = %q, want %q", got, tc.describe)
			}
		})
	}
}

func TestTrimExt(t *testing.T) {
	tests := []struct{ in, want string }{
		{"video.mp4", "video"},
		{"video.en.srt", "video.en"},
		{"noext", "noext"},
		{".hidden", ""},
		{"", ""},
	}
	for _, tc := range tests {
		if got := trimExt(tc.in); got != tc.want {
			t.Errorf("trimExt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
