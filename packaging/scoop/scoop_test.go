package scoop

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The release workflow fills in these two placeholders and no others.
func TestManifest(t *testing.T) {
	b, err := os.ReadFile("custodian.json")
	if err != nil {
		t.Fatal(err)
	}
	out := strings.NewReplacer(
		"__VERSION__", "1.2.3",
		"__SHA256_WINDOWS_AMD64__", strings.Repeat("ab", 32),
	).Replace(string(b))
	if strings.Contains(out, "__") {
		t.Fatalf("placeholder left:\n%s", out)
	}
	type archive struct {
		URL  string `json:"url"`
		Hash string `json:"hash"`
	}
	var m struct {
		Version      string             `json:"version"`
		Bin          string             `json:"bin"`
		Architecture map[string]archive `json:"architecture"`
		Autoupdate   struct {
			Architecture map[string]archive `json:"architecture"`
		} `json:"autoupdate"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	const asset = "https://github.com/Anastylosis/Custodian/releases/download/v1.2.3/custodian-v1.2.3-windows-amd64.zip"
	a := m.Architecture["64bit"]
	if m.Version != "1.2.3" || m.Bin != "custodian.exe" || a.URL != asset || len(a.Hash) != 64 {
		t.Errorf("wrong manifest: %+v", m)
	}
	if got := strings.ReplaceAll(m.Autoupdate.Architecture["64bit"].URL, "$version", "1.2.3"); got != asset {
		t.Errorf("autoupdate url = %q, want %q", got, asset)
	}
}
