package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func everyCommand(cmd *cobra.Command, do func(*cobra.Command)) {
	for _, c := range cmd.Commands() {
		if c.Name() == "help" || c.Name() == "completion" {
			continue
		}
		do(c)
		everyCommand(c, do)
	}
}

func defaultOf(f *pflag.Flag) string {
	return strings.TrimSuffix(strings.TrimPrefix(f.DefValue, "["), "]")
}

// Every option of every command is in the config, with the default it has, or
// is left out on purpose. A new flag fails here until it is one or the other.
func TestEveryFlagIsASetting(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "none.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var missing strings.Builder
	commands := map[string]bool{}
	everyCommand(NewRootCmd("test", "", ""), func(cmd *cobra.Command) {
		name := commandName(cmd)
		flags := settable(cmd)
		if len(flags) > 0 {
			commands[name] = true
		}
		var lines strings.Builder
		for _, f := range flags {
			v, ok := cfg.Commands[name][flagKey(f.Name)]
			want := defaultOf(f)
			if f.Value.Type() == "duration" {
				_ = f.Value.Set(settingText(v))
				if ok && f.Value.String() == f.DefValue {
					continue
				}
			} else if ok && settingText(v) == want {
				continue
			}
			switch f.Value.Type() {
			case "string":
				want = fmt.Sprintf("%q", want)
			case "stringSlice":
				want = "[" + strings.ReplaceAll(want, ",", ", ") + "]"
			}
			fmt.Fprintf(&lines, "    %s: %s\n", flagKey(f.Name), want)
		}
		if lines.Len() > 0 {
			fmt.Fprintf(&missing, "  %s:\n%s", name, lines.String())
		}
	})
	if missing.Len() > 0 {
		t.Errorf("internal/config/default.yaml has not, or not with the default, under commands:\n%s", missing.String())
	}
	for name := range cfg.Commands {
		if !commands[name] {
			t.Errorf("default.yaml: commands has %q, which is no command with options", name)
		}
	}
	// The names left out are all real, and none is there by mistake.
	seen := map[string]bool{}
	note := func(f *pflag.Flag) { seen[f.Name] = true }
	root := NewRootCmd("test", "", "")
	root.PersistentFlags().VisitAll(note)
	everyCommand(root, func(cmd *cobra.Command) { cmd.Flags().VisitAll(note) })
	for _, n := range notSettings {
		if !seen[n] && !slices.Contains([]string{"help", "version"}, n) {
			t.Errorf("notSettings has %q, which no command has", n)
		}
	}
}

func settingsFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigSetsFlags(t *testing.T) {
	p := settingsFile(t, `
ledger: /somewhere/l.sqlite
commands:
  prune: {age: 60d, submit_fingerprints: true}
  scan:
    tolerance_pct: 3.5
  refresh:
    what: [tags, tag-details]
    for: 2h
    skip-tags: []
  audit: {endpoint: https://box.example/graphql, for: 1h}
  captions apply: {dir: /subs}
`)
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	use := func(args ...string) *cobra.Command {
		t.Helper()
		root := NewRootCmd("test", "", "")
		cmd, rest, err := root.Find(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.ParseFlags(rest); err != nil {
			t.Fatal(err)
		}
		if err := useSettings(cmd, cfg); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	for _, c := range []struct {
		args []string
		want map[string]string
	}{
		{[]string{"prune"}, map[string]string{"age": "60d", "submit-fingerprints": "true", "ledger": "/somewhere/l.sqlite", "commit": "false"}},
		{[]string{"prune", "--age", "9d", "--ledger", "x"}, map[string]string{"age": "9d", "ledger": "x"}},
		{[]string{"scan"}, map[string]string{"tolerance-pct": "3.5", "tolerance-seconds": "120"}},
		{[]string{"refresh"}, map[string]string{"what": "[tags,tag-details]", "for": "2h0m0s", "skip-tags": "[]", "create": "[performers,studios,tags]"}},
		{[]string{"refresh", "--what", "title"}, map[string]string{"what": "[title]"}},
	} {
		cmd := use(c.args...)
		for f, want := range c.want {
			if got := cmd.Flags().Lookup(f).Value.String(); got != want {
				t.Errorf("%v: --%s is %q, want %q", c.args, f, got, want)
			}
		}
	}
	// A value from the config is not one given by hand, but for an option a
	// command cannot do without.
	if use("audit").Flags().Changed("endpoint") {
		t.Error("the config's endpoint counts as given")
	}
	if cmd := use("captions", "apply"); cmd.ValidateRequiredFlags() != nil {
		t.Error("the config's dir does not do for captions apply")
	}
	if use("captions", "scan").ValidateRequiredFlags() == nil {
		t.Error("captions scan does without a dir")
	}
	if got := toleranceOf(cfg); got.Percent != 0.035 || got.Seconds != 120 {
		t.Errorf("an AI app's scan goes by %+v", got)
	}
}

func TestConfigValidateChecksCommands(t *testing.T) {
	for body, want := range map[string]string{
		"commands: {prune: {age: 60d}}":               "",
		"commands: {prun: {age: 60d}}":                `no command "prun"`,
		"commands: {prune: {agee: 60d}}":              `no setting "agee"; there are age`,
		"commands: {prune: {commit: true}}":           "not taken from the config",
		"commands: {groups review: {port: many}}":     "not a value",
		"performers: {genders: [femal]}":              `no gender is called "femal"`,
		"performers: {genders: [transgender-female]}": "",
	} {
		root := NewRootCmd("test", "", "")
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"config", "validate", "--config", settingsFile(t, body)})
		err := root.Execute()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(out.String(), want)) {
			t.Errorf("%s: %v, want %q\n%s", body, err, want, out.String())
		}
	}
}
