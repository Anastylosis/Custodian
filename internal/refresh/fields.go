// Package refresh keeps the details of a library in step with the stash-boxes
// its entries are linked to. It holds three things against each other: what a
// box said when the library last agreed with it, what it says now, and what
// the library has. So a change made on the box comes over, and one made in the
// library stays.
package refresh

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/catalog"
)

// What can be kept in step: fields of videos, and the details of the
// performers, studios and tags themselves.
const (
	PerformerDetails = "performer-details"
	StudioDetails    = "studio-details"
	TagDetails       = "tag-details"
)

// All is everything there is to choose from, and Usual what is done when
// nothing is chosen.
var (
	All   = []string{"title", "date", "details", "code", "director", "urls", "studio", "performers", "tags", PerformerDetails, StudioDetails, TagDetails}
	Usual = []string{"title", "date", "details", "studio", "performers", "tags", PerformerDetails, StudioDetails, TagDetails}
)

// Creatable is what can be made when the library does not have it.
var Creatable = []string{"performers", "studios", "tags"}

var textFields = map[catalog.Kind][]string{
	catalog.Video: {"title", "date", "details", "code", "director"},
	catalog.Performer: {"name", "disambiguation", "gender", "birthdate", "death_date", "country", "ethnicity", "eye_color", "hair_color",
		"height", "weight", "measurements", "fake_tits", "career_start", "career_end", "tattoos", "piercings", "details"},
	catalog.Studio: {"name", "details"},
	catalog.Tag:    {"name", "description"},
}

var listFields = map[catalog.Kind][]string{
	catalog.Video:     {"studio", "performers", "tags", "urls"},
	catalog.Performer: {"aliases", "urls"},
	catalog.Studio:    {"parent", "aliases", "urls"},
	catalog.Tag:       {"aliases"},
}

// Kinds is every kind, in the order they are written: what videos refer to
// comes first.
var Kinds = []catalog.Kind{catalog.Tag, catalog.Studio, catalog.Performer, catalog.Video}

var detailsOf = map[catalog.Kind]string{catalog.Performer: PerformerDetails, catalog.Studio: StudioDetails, catalog.Tag: TagDetails}

// holds says what kind of entry a list has, "" for plain words.
func holds(field string) catalog.Kind {
	switch field {
	case "studio", "parent":
		return catalog.Studio
	case "performers":
		return catalog.Performer
	case "tags":
		return catalog.Tag
	}
	return ""
}

func single(field string) bool { return field == "studio" || field == "parent" }

// Pick reads a list of names out of those allowed. "all" is all of them, and
// "none" is none.
func Pick(what string, given, allowed []string) ([]string, error) {
	out := []string{}
	for _, g := range given {
		g = strings.ToLower(strings.TrimSpace(g))
		switch {
		case g == "", g == "none":
		case g == "all":
			out = append(out, allowed...)
		case slices.Contains(allowed, g):
			out = append(out, g)
		default:
			return nil, fmt.Errorf("%s has no %q; there are %s, and all", what, g, strings.Join(allowed, ", "))
		}
	}
	return out, nil
}

// wants reports whether a field of a kind is among those named.
func wants(names []string, kind catalog.Kind, field string) bool {
	if kind == catalog.Video {
		return slices.Contains(names, field)
	}
	return slices.Contains(names, detailsOf[kind])
}

// Covers reports whether any of a kind is among those named.
func Covers(names []string, kind catalog.Kind) bool {
	if kind != catalog.Video {
		return slices.Contains(names, detailsOf[kind])
	}
	return slices.ContainsFunc(names, func(n string) bool { return !strings.HasSuffix(n, "-details") })
}

func fold(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// word is what two words of a list have in common when they are the same.
func word(field, s string) string {
	if field == "urls" {
		return strings.TrimSuffix(strings.TrimSpace(s), "/")
	}
	return fold(s)
}

func sameText(a, b string) bool { return catalog.Clean(a) == catalog.Clean(b) }
