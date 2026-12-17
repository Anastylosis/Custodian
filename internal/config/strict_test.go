package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unknownKeyError must not touch an error that isn't a *yaml.TypeError — a
// read failure, say — so Load's other error paths keep reading exactly as
// they did before strict decoding existed.
func TestUnknownKeyErrorPassesThroughNonTypeErrors(t *testing.T) {
	want := errors.New("boom")
	if got := unknownKeyError(want); !errors.Is(got, want) {
		t.Errorf("unknownKeyError(non-TypeError) = %v, want the same error unchanged", got)
	}
}

// A *yaml.TypeError can carry messages the unknown-field pattern does not
// match — a type mismatch alongside an unknown key, say — and those must
// survive verbatim rather than being dropped.
func TestUnknownKeyErrorPassesThroughUnmatchedMessages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// scan.phash_distance wants an int; sidecars.acess is a typo. One
	// message will match the unknown-field pattern, one will not.
	userYAML := "stash:\n  url: http://x:9999\nscan:\n  phash_distance: not-a-number\nsidecars:\n  acess: local\n"
	if err := os.WriteFile(path, []byte(userYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "acess") {
		t.Errorf("expected the unknown key to be named, got: %v", err)
	}
	if !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Errorf("expected the type-mismatch message to survive too, got: %v", err)
	}
}

func TestLevenshtein(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"", "abc", 3},
		{"abc", "", 3},
		{"path_map", "path_map", 0},
		{"path_maps", "path_map", 1},
		{"acess", "access", 1},
		{"host", "hosts", 1},
	}
	for _, tc := range tests {
		if got := levenshtein(tc.a, tc.b); got != tc.want {
			t.Errorf("levenshtein(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestNearestKeyWithNoCandidates(t *testing.T) {
	if got := nearestKey("anything", nil); got != "" {
		t.Errorf("nearestKey with no candidates = %q, want empty", got)
	}
}

func TestYamlKeysOfNilType(t *testing.T) {
	if got := yamlKeysOf(nil); got != nil {
		t.Errorf("yamlKeysOf(nil) = %v, want nil", got)
	}
}

// schemaStructsByName must find every struct the schema actually uses, by
// the name yaml.v3's own KnownFields error would print it with.
func TestSchemaStructsByNameFindsKnownTypes(t *testing.T) {
	types := schemaStructsByName()
	for _, name := range []string{
		"config.Config", "config.SidecarsConfig", "config.SidecarSSHConfig",
		"config.OrganizeConfig", "config.Quarantine", "config.PathMapRule",
	} {
		if _, ok := types[name]; !ok {
			t.Errorf("schemaStructsByName() missing %s", name)
		}
	}
}

// MANUAL.md's reference config must load under strict keys.
func TestManualsConfigExampleLoads(t *testing.T) {
	doc, err := os.ReadFile("../../MANUAL.md")
	if err != nil {
		t.Fatal(err)
	}
	// A Windows checkout may turn the line endings into CRLF.
	_, rest, ok := strings.Cut(strings.ReplaceAll(string(doc), "\r\n", "\n"), "The shape:\n\n```yaml\n")
	if !ok {
		t.Fatal("MANUAL.md has no config example after \"The shape:\"")
	}
	example, _, _ := strings.Cut(rest, "```")
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err != nil {
		t.Errorf("MANUAL.md's config example does not load: %v", err)
	}
}

func TestValidateRefusesDotDotInPathTemplate(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "none.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	c.Stash.URL = "http://x"
	c.Organize.PathTemplate = "../{performer}/{title}.{ext}"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "..") {
		t.Errorf("Validate = %v, want .. refused", err)
	}
}
