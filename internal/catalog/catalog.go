// Package catalog is the details of videos, performers, studios and tags in
// one shape, as the library has them and as a stash-box does.
package catalog

import (
	"context"
	"strings"

	stash "github.com/Anastylosis/stash-go"
)

// Kind is what an entry is about.
type Kind string

// Kinds.
const (
	Video     Kind = "video"
	Performer Kind = "performer"
	Studio    Kind = "studio"
	Tag       Kind = "tag"
)

// Item is a member of a list: a performer, studio or tag, or a word such as an
// alias, which has a Name alone.
type Item struct {
	// ID is the id on the stash-box, where it gives one.
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	// Local is the library's id; on a stash-box's side, the server's match.
	Local  string `json:"local,omitempty"`
	Gender string `json:"gender,omitempty"`
}

// Fields are an entry's values by field name. A field that is not there is not
// known, or not touched; one that is there and empty is empty.
type Fields struct {
	Text  map[string]string `json:"text,omitempty"`
	Lists map[string][]Item `json:"lists,omitempty"`
}

// NewFields returns Fields to fill.
func NewFields() Fields { return Fields{Text: map[string]string{}, Lists: map[string][]Item{}} }

// Put sets a text field, with its line ends and edges made the same everywhere.
func (f Fields) Put(name, value string) { f.Text[name] = Clean(value) }

// Words sets a list of words.
func (f Fields) Words(name string, words []string) {
	out := []Item{}
	for _, w := range words {
		if w = Clean(w); w != "" {
			out = append(out, Item{Name: w})
		}
	}
	f.Lists[name] = out
}

// Clean is s without what a server changes when it saves it.
func Clean(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }

// Entry is one of the library, or one of a stash-box; then ID is its id there.
type Entry struct {
	Kind Kind
	ID   string
	Fields
	Links []stash.StashID
	// Path is a video's file.
	Path string
	// Picture is where a stash-box has the picture, and for an entry of the
	// library not empty when it has one.
	Picture string
	// Used is how many things in the library carry it, and whether someone
	// marked it as a favourite or rated it counts as one.
	Used int
}

// Name is the entry's name or title.
func (e Entry) Name() string {
	if e.Kind == Video {
		return e.Text["title"]
	}
	return e.Text["name"]
}

// Link is the entry's id on a stash-box, "" for none or more than one.
func (e Entry) Link(endpoint string) string {
	id := ""
	for _, l := range e.Links {
		if l.Endpoint == endpoint {
			if id != "" && id != l.ID {
				return ""
			}
			id = l.ID
		}
	}
	return id
}

// Library reads and writes performers, studios and tags. Videos go through
// server.Server.
type Library interface {
	// Entries are all the library has of a kind.
	Entries(ctx context.Context, kind Kind) ([]Entry, error)
	Entry(ctx context.Context, kind Kind, id string) (Entry, bool, error)
	// Ask returns what a stash-box says of the ids, by id; one it does not
	// have is left out.
	Ask(ctx context.Context, kind Kind, endpoint string, ids []string) (map[string]Entry, error)
	// AskVideo finds a stash-box's video by its id, where asking about the
	// library's video goes by something else.
	AskVideo(ctx context.Context, endpoint, id string) (Entry, bool, error)
	// AskName finds a stash-box's tag by its name or an alias.
	AskName(ctx context.Context, endpoint, name string) (Entry, bool, error)
	// Change sets the fields that are there, and empties those that are empty.
	Change(ctx context.Context, kind Kind, id string, to Fields) error
	// Picture gives an entry without a picture the stash-box's.
	Picture(ctx context.Context, kind Kind, id, endpoint string, from Entry) error
	// Make adds an entry as the stash-box has it, linked to it.
	Make(ctx context.Context, kind Kind, endpoint string, from Entry) (string, error)
	Delete(ctx context.Context, kind Kind, id string) error
}
