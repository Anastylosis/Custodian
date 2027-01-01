package cli

import (
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/gender"
	"github.com/spf13/pflag"
)

// genderFlags adds the choice of performers by gender.
func genderFlags(f *pflag.FlagSet, only, not *[]string) {
	f.StringSliceVar(only, "genders", nil, "only performers of these genders: "+strings.Join(gender.Names, ", ")+", or all (default: performers.genders)")
	f.StringSliceVar(not, "not-genders", nil, "all performers but those of these genders (default: performers.not_genders)")
}

// gendersOf is the choice a command was given, or else the config's.
func gendersOf(cfg *config.Config, only, not []string) (gender.Filter, error) {
	if len(only)+len(not) == 0 {
		only, not = cfg.Performers.Genders, cfg.Performers.NotGenders
	}
	return gender.Parse(only, not)
}

func genderArgs(only, not []string) (args string) {
	if len(only) > 0 {
		args += " --genders " + quoteArg(strings.Join(only, ","))
	}
	if len(not) > 0 {
		args += " --not-genders " + quoteArg(strings.Join(not, ","))
	}
	return args
}
