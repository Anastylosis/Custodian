// Package gender names performers' genders in one way and chooses among them.
package gender

import (
	"fmt"
	"slices"
	"strings"
)

// Unknown stands for a performer with no gender stated, or one it does not
// know.
const Unknown = "unknown"

// Names are the genders Stash and Cove know, and Unknown.
var Names = []string{"male", "female", "transgender_male", "transgender_female", "intersex", "non_binary", Unknown}

func squash(s string) string {
	return strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(s))
}

// Of is the name of a gender however a server spells it: TRANSGENDER_MALE,
// TransgenderMale, "transgender male".
func Of(s string) string {
	for _, n := range Names {
		if squash(n) == squash(s) {
			return n
		}
	}
	return Unknown
}

// Filter says which performers to deal with: those of Only when it names any,
// else all but those of Not.
type Filter struct{ Only, Not []string }

// Parse reads the two lists. "all" in either stands for every gender, which in
// only means no limit.
func Parse(only, not []string) (Filter, error) {
	var f Filter
	read := func(list []string) (out []string, all bool, err error) {
		for _, s := range list {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			if squash(s) == "all" {
				all = true
				continue
			}
			n := Of(s)
			if n == Unknown && squash(s) != Unknown {
				return nil, false, fmt.Errorf("no gender is called %q; there are %s, and all", s, strings.Join(Names, ", "))
			}
			out = append(out, n)
		}
		return out, all, nil
	}
	o, all, err := read(only)
	if err != nil {
		return f, err
	}
	n, none, err := read(not)
	if err != nil {
		return f, err
	}
	switch {
	case all:
		return f, nil
	case len(o) > 0:
		f.Only = o
	case none:
		return f, fmt.Errorf("leaving out all genders leaves nobody")
	default:
		f.Not = n
	}
	return f, nil
}

// Allows reports whether to deal with a performer of gender g.
func (f Filter) Allows(g string) bool {
	g = Of(g)
	if len(f.Only) > 0 {
		return slices.Contains(f.Only, g)
	}
	return !slices.Contains(f.Not, g)
}

// String says it for a report, "" when nobody is left out.
func (f Filter) String() string {
	switch {
	case len(f.Only) > 0:
		return "only " + strings.Join(f.Only, ", ")
	case len(f.Not) > 0:
		return "not " + strings.Join(f.Not, ", ")
	}
	return ""
}
