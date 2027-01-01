package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// notSettings are the flags the config does not take: those that let a run
// write, so that no forgotten line in a file does, and those that are about one
// run alone.
var notSettings = []string{
	"commit", "yes", "config", "help", "version",
	"ledger", "verbose", // keys of their own
	"run", "rebind-server", "forget-pending", "reason", "keep", "only", "undo", "list", "remove",
}

func flagKey(name string) string { return strings.ReplaceAll(name, "-", "_") }

// commandName is a command as the config names it: "audit fix".
func commandName(cmd *cobra.Command) string {
	_, name, _ := strings.Cut(cmd.CommandPath(), " ")
	return name
}

func commandNamed(root *cobra.Command, name string) *cobra.Command {
	cmd, rest, err := root.Find(strings.Fields(name))
	if err != nil || len(rest) > 0 || cmd == root {
		return nil
	}
	return cmd
}

// settable are the flags of a command the config can set.
func settable(cmd *cobra.Command) (out []*pflag.Flag) {
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if !slices.Contains(notSettings, f.Name) && !f.Hidden {
			out = append(out, f)
		}
	})
	return out
}

func settingText(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case []any:
		parts := make([]string, len(v))
		for i, x := range v {
			parts[i] = fmt.Sprint(x)
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprint(v)
}

// useSettings gives the flags not on the command line the config's values. They
// do not count as given: cmd.Flags().Changed stays false.
func useSettings(cmd *cobra.Command, cfg *config.Config) error {
	if cfg.Ledger != "" {
		if f := cmd.Flags().Lookup("ledger"); f != nil && !f.Changed {
			if err := f.Value.Set(cfg.Ledger); err != nil {
				return err
			}
		}
	}
	values := cfg.Commands[commandName(cmd)]
	flags := settable(cmd)
	for key, v := range values {
		i := slices.IndexFunc(flags, func(f *pflag.Flag) bool { return flagKey(f.Name) == flagKey(key) })
		if i < 0 {
			return unknownSetting(cmd, key)
		}
		f := flags[i]
		if f.Changed {
			continue
		}
		text := settingText(v)
		if text == "" && f.Value.Type() == "stringSlice" {
			if err := f.Value.(pflag.SliceValue).Replace(nil); err != nil {
				return err
			}
			continue
		}
		if err := f.Value.Set(text); err != nil {
			return fmt.Errorf("config: commands.%s.%s: %q is not a value for it: %w", commandName(cmd), key, text, err)
		}
		if _, required := f.Annotations[cobra.BashCompOneRequiredFlag]; required && text != "" {
			f.Changed = true
		}
	}
	return nil
}

func unknownSetting(cmd *cobra.Command, key string) error {
	name := strings.ReplaceAll(key, "_", "-")
	switch name {
	case "commit", "yes":
		return fmt.Errorf("config: commands.%s: %s is not taken from the config, so that nothing is ever changed without being told to on the command line", commandName(cmd), name)
	}
	var have []string
	for _, f := range settable(cmd) {
		have = append(have, flagKey(f.Name))
	}
	if len(have) == 0 {
		return fmt.Errorf("config: commands.%s has nothing to set", commandName(cmd))
	}
	return fmt.Errorf("config: commands.%s has no setting %q; there are %s", commandName(cmd), key, strings.Join(have, ", "))
}

// settingProblems finds what is wrong with the settings only this package can
// judge.
func settingProblems(cfg *config.Config) (problems []config.Problem) {
	root := NewRootCmd("", "", "")
	names := make([]string, 0, len(cfg.Commands))
	for name := range cfg.Commands {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		err := fmt.Errorf("there is no command %q", name)
		if cmd := commandNamed(root, name); cmd != nil {
			err = useSettings(cmd, cfg)
		}
		if err != nil {
			problems = append(problems, config.Problem{Key: "commands", Detail: err.Error()})
		}
	}
	if _, err := gendersOf(cfg, nil, nil); err != nil {
		problems = append(problems, config.Problem{Key: "performers", Detail: err.Error()})
	}
	return problems
}

// toleranceOf and trimmedOf are what scan and rejudge go by without flags.
func toleranceOf(cfg *config.Config) evidence.Tolerance {
	return evidence.Tolerance{Percent: cfg.Number("scan", "tolerance_pct", evidence.DefaultTolerance.Percent*100) / 100,
		Seconds: cfg.Number("scan", "tolerance_seconds", evidence.DefaultTolerance.Seconds)}
}

func trimmedOf(cfg *config.Config, command string) evidence.Trimmed {
	return evidence.Trimmed{Percent: cfg.Number(command, "trimmed_pct", evidence.DefaultTrimmed.Percent*100) / 100,
		Seconds: cfg.Number(command, "trimmed_seconds", evidence.DefaultTrimmed.Seconds)}
}
