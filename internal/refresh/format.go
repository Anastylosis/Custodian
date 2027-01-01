package refresh

import (
	"fmt"
	"strings"

	"github.com/Anastylosis/Custodian/internal/catalog"
)

const clip = 200

func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > clip {
		return string(r[:clip]) + "…"
	}
	if s == "" {
		return "(empty)"
	}
	return s
}

func (e Edit) write(b *strings.Builder) {
	for _, v := range e.Removed {
		fmt.Fprintf(b, "      %s: - %s\n", e.Field, short(v))
	}
	for _, v := range e.Added {
		fmt.Fprintf(b, "      %s: + %s\n", e.Field, short(v))
	}
	if e.From != e.To {
		fmt.Fprintf(b, "      %s: %s → %s\n", e.Field, short(e.From), short(e.To))
	}
}

// Plural is a number of things.
func Plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// Differences counts the fields that stay different, and those where both
// sides changed.
func (p *Plan) Differences() (all, both int) {
	for _, c := range p.Changes {
		all += len(c.Differ)
		for _, d := range c.Differ {
			if d.Both {
				both++
			}
		}
	}
	return all, both
}

// Notes counts what is left undone, by reason.
func (p *Plan) leftovers() (order []string, count map[string]int) {
	count = map[string]int{}
	for _, c := range p.Changes {
		for _, l := range c.Left {
			if count[l] == 0 {
				order = append(order, l)
			}
			count[l]++
		}
	}
	return order, count
}

// Format is the plan as the command prints it: limit changes of each kind, 0
// for all, and the differences when asked.
func (p *Plan) Format(limit int, differences bool) string {
	var b strings.Builder
	shownKinds := []catalog.Kind{catalog.Video, catalog.Performer, catalog.Studio, catalog.Tag}
	for _, kind := range shownKinds {
		n := p.Counts[kind]
		changed, fields := p.Tally(kind)
		if n == nil && changed == 0 {
			continue
		}
		if n != nil {
			fmt.Fprintf(&b, "%ss: %d linked", kind, n.Linked)
			for _, x := range []struct {
				n    int
				what string
			}{{n.Linked - n.Answered, "not asked about yet"}, {n.First, "for the first time"}, {n.Gone, "whose entry is gone"}, {n.LeftOut, "left out by gender"}} {
				if x.n > 0 {
					fmt.Fprintf(&b, ", %d %s", x.n, x.what)
				}
			}
			b.WriteString("\n")
		}
		if changed == 0 {
			continue
		}
		fmt.Fprintf(&b, "  %d to change:", changed)
		for i, f := range fields {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, " %s %d", f.Field, f.Entries)
			if f.Added+f.Removed > 0 {
				fmt.Fprintf(&b, " (+%d -%d)", f.Added, f.Removed)
			}
		}
		b.WriteString("\n")
	}
	made := map[catalog.Kind][]string{}
	for _, n := range p.New {
		made[n.Kind] = append(made[n.Kind], n.Name())
	}
	for _, kind := range shownKinds {
		if l := made[kind]; len(l) > 0 {
			more := ""
			if limit > 0 && len(l) > limit {
				l, more = l[:limit], fmt.Sprintf(" and %d more", len(l)-limit)
			}
			fmt.Fprintf(&b, "to be made, %s: %s%s\n", Plural(len(made[kind]), string(kind)), strings.Join(l, ", "), more)
		}
	}
	for _, d := range p.Deletes {
		fmt.Fprintf(&b, "to be removed if nothing uses it: the %s %s\n", d.Kind, d.Name)
	}
	for _, kind := range shownKinds {
		n := 0
		for _, c := range p.Changes {
			if c.Kind != kind || !c.Acts() {
				continue
			}
			if n++; limit > 0 && n > limit {
				continue
			}
			fmt.Fprintf(&b, "\n  %s\n", strings.TrimSpace(fmt.Sprintf("%s %s  %s", kind, c.ID, c.Title)))
			if c.Path != "" {
				fmt.Fprintf(&b, "      %s\n", c.Path)
			}
			for _, e := range c.Edits {
				e.write(&b)
			}
		}
		if limit > 0 && n > limit {
			fmt.Fprintf(&b, "\n  … and %d more; --limit 0 prints them all\n", n-limit)
		}
	}
	p.writeDifferences(&b, differences)
	if p.KeptOff+p.SkippedPeople > 0 {
		b.WriteString("\n")
	}
	if p.KeptOff > 0 {
		fmt.Fprintf(&b, "%s someone took off in the library stay off\n", Plural(p.KeptOff, "item"))
	}
	if p.SkippedPeople > 0 {
		fmt.Fprintf(&b, "%s not added to videos because of their gender\n", Plural(p.SkippedPeople, "performer"))
	}
	if order, count := p.leftovers(); len(order) > 0 {
		b.WriteString("not done:\n")
		for i, l := range order {
			if limit > 0 && i == limit {
				fmt.Fprintf(&b, "  … and %d more\n", len(order)-i)
				break
			}
			fmt.Fprintf(&b, "  %s", l)
			if count[l] > 1 {
				fmt.Fprintf(&b, " (%d times)", count[l])
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func (p *Plan) writeDifferences(b *strings.Builder, each bool) {
	all, both := p.Differences()
	if all == 0 {
		return
	}
	fmt.Fprintf(b, "\nnot the same as on the stash-box, and left as the library has it: %s", Plural(all, "field"))
	if both > 0 {
		fmt.Fprintf(b, ", %d of them changed on both sides", both)
	}
	if !each {
		b.WriteString("; --differences lists them")
	}
	b.WriteString("\n")
	if each {
		for _, c := range p.Changes {
			for _, d := range c.Differ {
				mark := ""
				if d.Both {
					mark = "  (changed on both sides)"
				}
				fmt.Fprintf(b, "  %s %s  %s: %s: %s, the box has %s%s\n", c.Kind, c.ID, c.Title, d.Field, short(d.From), short(d.To), mark)
			}
		}
	}
}
