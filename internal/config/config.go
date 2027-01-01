// Package config defines the on-disk YAML schema for custodian and the loader
// that resolves it.
//
// The defaults live in default.yaml (embedded into the binary) and are also
// what `custodian config init` writes to disk. Loading user config is implemented
// as: parse defaults, then unmarshal the user file on top of the same struct.
// yaml.v3 merges struct fields key-by-key, so any field the user omits keeps
// its default. Slices and maps are replaced wholesale by user values, which
// is the desired "I want exactly this list" behavior.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

//go:embed default.yaml
var defaultYAML []byte

// DefaultYAML returns the embedded default config as raw bytes. Used by
// `custodian config init` so the comments are preserved verbatim.
func DefaultYAML() []byte {
	out := make([]byte, len(defaultYAML))
	copy(out, defaultYAML)
	return out
}

// Config is the root configuration object.
type Config struct {
	Stash      Stash          `yaml:"stash"`
	Cove       Cove           `yaml:"cove"`
	Scan       Scan           `yaml:"scan"`
	Organize   OrganizeConfig `yaml:"organize"`
	Sidecars   SidecarsConfig `yaml:"sidecars"`
	Quarantine Quarantine     `yaml:"quarantine"`
	Sources    Sources        `yaml:"sources"`
	MCP        MCP            `yaml:"mcp"`
	Performers Performers     `yaml:"performers"`
	// Ledger is the ledger's path, "" for the usual place.
	Ledger string `yaml:"ledger"`
	// Verbose is how much to log: 0 warnings, 1 info, 2 everything.
	Verbose int `yaml:"verbose"`
	// Commands are the commands' own settings: the flag's value by command and
	// by flag. Package cli checks them, which knows the flags.
	Commands map[string]map[string]any `yaml:"commands"`
}

// Performers says which performers commands deal with that add or update them.
type Performers struct {
	// Genders are the only ones, when there are any; else NotGenders are left
	// out.
	Genders    []string `yaml:"genders"`
	NotGenders []string `yaml:"not_genders"`
}

// Number is a command's setting, or def when it is not there.
func (c *Config) Number(command, flag string, def float64) float64 {
	switch v := c.Commands[command][flag].(type) {
	case int:
		return float64(v)
	case float64:
		return v
	}
	return def
}

// Sources configures where `custodian canon` looks for canonical durations
// outside the local library (REBUILD.md §4.2, internal/canonical).
type Sources struct {
	// StashBoxEndpoint defaults `custodian canon --source stash-box` to one
	// configured stash-box, when the server has more than one and --endpoint
	// wasn't given.
	StashBoxEndpoint string `yaml:"stash_box_endpoint"`
	FSS              FSSSrc `yaml:"fss"`
}

// FSSSrc points at an FSS catalogue: its sqlite db, its JSON export
// directory, or both.
type FSSSrc struct {
	DB      string `yaml:"db"`
	JSONDir string `yaml:"json_dir"`
}

// Quarantine configures the reversible apply path (REBUILD.md §4.4): where
// losers' files are parked, what tag marks them, and where the verified
// database backup that must precede any write is kept.
type Quarantine struct {
	// Dir is in the server's path notation and must sit inside a Stash
	// library path, or moveFiles refuses to move anything there.
	Dir string `yaml:"dir"`
	Tag string `yaml:"tag"`
	// MistagTag is put on every scene in a `mistag` group — REBUILD.md
	// §4.2: the fix is metadata, not deletion, so apply tags rather than
	// quarantines.
	MistagTag string `yaml:"mistag_tag"`
	// BackupDir is on the machine running custodian. Empty means
	// ~/.local/share/custodian/backups.
	BackupDir string `yaml:"backup_dir"`
}

// SidecarsConfig controls whether companion files (subtitles, and anything
// else sharing a video's stem) travel with the video when organize moves or
// renames it.
//
// This is the one part of custodian that touches the filesystem directly.
// It has to: Stash does not index subtitles as files, so they have no file ID
// and its moveFiles mutation cannot move them. See MANUAL.md, "Sidecar files".
type SidecarsConfig struct {
	Enabled bool `yaml:"enabled"`

	// Extensions are the companion file types that follow a video.
	Extensions []string `yaml:"extensions"`

	// Access selects the backend: auto, local, ssh, stash, cove or off.
	// auto picks cove on Cove, else ssh when sidecars.ssh.host is set,
	// otherwise local. cove moves subtitles Cove has scanned through Cove's
	// API. stash
	// reaches the files through the custodian-fs Stash plugin instead of a
	// mount or an SSH account — see MANUAL.md, "Stash-plugin access".
	Access string `yaml:"access"`

	// PathMap translates the paths Stash reports into paths reachable from
	// wherever custodian runs. Required whenever those differ — which is
	// most Docker deployments, where Stash reports /data. Must be empty when
	// Access is stash: the plugin already sees Stash's own paths, and a map
	// on top would mis-translate every one of them.
	PathMap []PathMapRule `yaml:"path_map"`

	SSH SidecarSSHConfig `yaml:"ssh"`
}

// PathMapRule maps one Stash-visible prefix to a locally reachable one.
type PathMapRule struct {
	Stash string `yaml:"stash"`
	Local string `yaml:"local"`
}

// SidecarSSHConfig describes how to reach the machine holding the library
// when it is not mounted locally.
type SidecarSSHConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	User string `yaml:"user"`

	KeyFile        string `yaml:"key_file"`
	PassphraseEnv  string `yaml:"passphrase_env"`
	PasswordEnv    string `yaml:"password_env"`
	KnownHostsFile string `yaml:"known_hosts_file"`

	// AcceptNewHostKey trusts an unknown host on first contact. A changed key
	// on an already-known host is always rejected regardless of this setting.
	AcceptNewHostKey bool `yaml:"accept_new_host_key"`
}

type OrganizeConfig struct {
	BaseDir                 string   `yaml:"base_dir"`
	PathTemplate            string   `yaml:"path_template"`
	SpaceChar               string   `yaml:"space_char"`
	FolderSpaceChar         string   `yaml:"folder_space_char"`
	PerformerStrategy       string   `yaml:"performer_strategy"`
	MaxPerformersInFilename int      `yaml:"max_performers_in_filename"`
	RequiredFields          []string `yaml:"required_fields"`
	RenameInPlace           bool     `yaml:"rename_in_place"`
	// UnicodeNames keeps non-ASCII letters in filed names instead of
	// stripping them. Off by default: on, it re-spells already-filed paths.
	UnicodeNames bool `yaml:"unicode_names"`
}

type Stash struct {
	URL       string `yaml:"url"`
	APIKeyEnv string `yaml:"api_key_env"`
	// Timeout bounds one HTTP call to Stash. The default is generous
	// because `canon` asks Stash to scrape a stash-box on its behalf: that
	// one call goes out to the internet and back for a chunk of scenes, and
	// takes far longer than anything answered from Stash's own database.
	Timeout time.Duration `yaml:"timeout"`
}

// Cove is the server to use instead of Stash: a non-empty URL selects it.
type Cove struct {
	URL string `yaml:"url"`
	// Username and PasswordEnv log in for a session: Cove answers a session
	// in about a millisecond and an API token in about 220.
	Username    string        `yaml:"username"`
	PasswordEnv string        `yaml:"password_env"`
	APITokenEnv string        `yaml:"api_token_env"`
	Timeout     time.Duration `yaml:"timeout"`
}

type Scan struct {
	PhashDistance       int     `yaml:"phash_distance"`
	DurationDiffSeconds float64 `yaml:"duration_diff_seconds"`
}

// Load reads the user's config file (if it exists) and merges it on top of
// the embedded defaults. A missing file is NOT an error — the embedded
// defaults are returned as-is, so first-time users can run sub-commands
// before they bother with `custodian config init`.
func Load(path string) (*Config, error) {
	cfg := &Config{}
	if err := yaml.Unmarshal(defaultYAML, cfg); err != nil {
		return nil, fmt.Errorf("parsing embedded default config (this is a bug): %w", err)
	}

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := decodeStrict(data, cfg); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		// fall through with embedded defaults
	default:
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks that the loaded config is internally consistent enough to
// run. It is intentionally permissive — most fields have defaults — but it
// catches the cases where a typo would silently cause weird behavior.
func (c *Config) Validate() error {
	if c.Stash.URL == "" && c.Cove.URL == "" {
		return errors.New("config: stash.url (or cove.url) must not be empty")
	}
	if c.Scan.PhashDistance < 0 {
		return fmt.Errorf("config: scan.phash_distance must be >= 0, got %d", c.Scan.PhashDistance)
	}
	if c.Scan.DurationDiffSeconds < 0 {
		return fmt.Errorf("config: scan.duration_diff_seconds must be >= 0, got %v", c.Scan.DurationDiffSeconds)
	}
	if name := path.Base(c.Organize.PathTemplate); strings.Contains(name, "{studio_path}") {
		return errors.New("config: organize.path_template: {studio_path} is one or more folders, so it cannot be in the file name; use {studio} there")
	}
	for _, part := range strings.Split(c.Organize.PathTemplate, "/") {
		if part == ".." {
			return errors.New("config: organize.path_template must not contain \"..\" — it would file outside base_dir")
		}
	}
	if c.Quarantine.Dir == "" {
		return errors.New("config: quarantine.dir must not be empty — apply moves losers there")
	}
	if c.Quarantine.Tag == "" {
		return errors.New("config: quarantine.tag must not be empty — prune finds losers by it")
	}
	if strings.ToLower(strings.TrimSpace(c.Sidecars.Access)) == "cove" && len(c.Sidecars.PathMap) > 0 {
		return errors.New("config: sidecars.access is cove but sidecars.path_map is set — Cove moves the files at its own paths; leave path_map empty")
	}
	if strings.ToLower(strings.TrimSpace(c.Sidecars.Access)) == "stash" {
		if len(c.Sidecars.PathMap) > 0 {
			return errors.New("config: sidecars.access is stash but sidecars.path_map is set — the plugin already sees Stash's own paths, so a map would mis-translate every one of them; leave path_map empty")
		}
		if len(c.Sidecars.Extensions) > 0 && !extensionsMatchDefault(c.Sidecars.Extensions) {
			return fmt.Errorf("config: sidecars.access is stash but sidecars.extensions is customised — the custodian-fs plugin only reads and writes the default set (%s); use a different access mode or drop the override",
				strings.Join(stashDefaultExtensions, ", "))
		}
	}
	return nil
}

// stashDefaultExtensions is the sidecar extension list the custodian-fs
// plugin actually accepts. It duplicates sidecar.DefaultExtensions rather
// than importing it: package sidecar imports this package (for OpenFS's
// Config parameter), so the reverse import would cycle. A test in this
// package's external test file pins the two lists to each other, and a test
// in internal/fsplugin pins a third copy the same way, so none of them can
// drift unnoticed.
var stashDefaultExtensions = []string{"srt", "ass", "ssa", "vtt", "sub", "idx", "smi"}

// extensionsMatchDefault reports whether exts is the same set as
// stashDefaultExtensions, ignoring case, a leading dot and order — the same
// normalisation sidecar.extSet applies before comparing extensions.
func extensionsMatchDefault(exts []string) bool {
	if len(exts) != len(stashDefaultExtensions) {
		return false
	}
	got := make(map[string]bool, len(exts))
	for _, e := range exts {
		got[strings.ToLower(strings.TrimPrefix(e, "."))] = true
	}
	for _, e := range stashDefaultExtensions {
		if !got[e] {
			return false
		}
	}
	return true
}

// StashAPIKey reads the API key from the env var named in stash.api_key_env.
// Returns an empty string if the env var is unset — that's a valid state for
// Stash instances without API keys configured.
//
// The key is intentionally NOT cached on the Config struct so it never gets
// serialized or printed if a caller logs the config.
// UsesCove reports whether custodian talks to Cove rather than Stash.
func (c *Config) UsesCove() bool { return c.Cove.URL != "" }

// Server is the kind and address of the server in use, as a ledger records it.
func (c *Config) Server() (kind, url string) {
	if c.UsesCove() {
		return "cove", strings.TrimRight(c.Cove.URL, "/")
	}
	return "stash", strings.TrimRight(c.Stash.URL, "/")
}

// CovePassword reads the password from the environment variable cove.password_env names.
func (c *Config) CovePassword() string {
	if c.Cove.PasswordEnv == "" {
		return ""
	}
	return os.Getenv(c.Cove.PasswordEnv)
}

// CoveAPIToken reads the token from the environment variable cove.api_token_env names.
func (c *Config) CoveAPIToken() string {
	if c.Cove.APITokenEnv == "" {
		return ""
	}
	return os.Getenv(c.Cove.APITokenEnv)
}

func (c *Config) StashAPIKey() string {
	if c.Stash.APIKeyEnv == "" {
		return ""
	}
	return os.Getenv(c.Stash.APIKeyEnv)
}

// WriteDefault writes the embedded default config to path. Returns an error
// if the file already exists, to avoid clobbering a customized config.
func WriteDefault(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Write(defaultYAML); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// MarshalYAML serializes the loaded config back to YAML for display via
// `custodian config show`. This deliberately does NOT preserve comments — it's
// the *effective* config after merging defaults and user overrides.
func MarshalYAML(c *Config) ([]byte, error) {
	return yaml.Marshal(c)
}
