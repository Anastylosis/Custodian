package cli

import (
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"
)

// A tool that changes the library acts on a preview: the preview is kept here
// under an id, and the tool takes that id and nothing that could widen it.

const (
	previewLife = time.Hour
	mcpMostPart = 50 // entries of a preview in one answer
)

type keptPreview struct {
	id   string
	n    int
	made time.Time
	// page is one part of the preview, from an offset.
	page func(offset int) any
	// ids are the entries that can be acted on, in order.
	ids  []string
	plan any
}

// previewStore keeps the newest preview of each kind, in memory only.
type previewStore struct {
	now func() time.Time

	mu     sync.Mutex
	last   int
	newest map[string]int
	kept   map[string]keptPreview
}

func newPreviewStore() *previewStore {
	return &previewStore{now: time.Now, newest: map[string]int{}, kept: map[string]keptPreview{}}
}

func (s *previewStore) add(kind string, p keptPreview) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	p.id, p.n, p.made = strings.ToLower(rand.Text()), s.last, s.now()
	s.kept[kind], s.newest[kind] = p, p.n
	return p.id
}

var errNoPreview = &mcpError{Code: "preview_gone", Message: "there is no such preview: one works once, for an hour, until a newer one of its kind replaces it, and not after custodian was restarted; make a new one and show it to the user again"}

func (s *previewStore) look(kind, id string) (keptPreview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookLocked(kind, id)
}

func (s *previewStore) lookLocked(kind, id string) (keptPreview, error) {
	if id == "" {
		return keptPreview{}, mcpInvalid("preview_id is empty; it comes from the preview")
	}
	for k, p := range s.kept {
		if s.old(p) {
			delete(s.kept, k)
		} else if p.id == id && k != kind {
			return keptPreview{}, mcpInvalid("that is a preview of %s, not of %s", k, kind)
		}
	}
	if p, ok := s.kept[kind]; ok && p.id == id {
		return p, nil
	}
	return keptPreview{}, errNoPreview
}

func (s *previewStore) old(p keptPreview) bool { return s.now().Sub(p.made) >= previewLife }

// take returns a preview and forgets it. back keeps it again, unless there has
// been a newer one of its kind since.
func (s *previewStore) take(kind, id string) (p keptPreview, back func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, err = s.lookLocked(kind, id); err != nil {
		return p, nil, err
	}
	delete(s.kept, kind)
	return p, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.newest[kind] == p.n && !s.old(p) {
			s.kept[kind] = p
		}
	}, nil
}

// tooOld is an error when a preview got too old waiting for its turn.
func (s *previewStore) tooOld(p keptPreview) error {
	if !s.old(p) {
		return nil
	}
	return &mcpError{Code: "preview_gone", Message: "the preview got older than an hour before it was this job's turn, so nothing was done; make a new one"}
}

// mcpPart cuts what fits in one answer out of a long list, and says where the
// rest starts.
func mcpPart[E any](all []E, offset int) (part []E, next int) {
	part, size := []E{}, 0
	for i := min(max(offset, 0), len(all)); i < len(all); i++ {
		b, _ := json.Marshal(all[i])
		if size += len(b); len(part) > 0 && (size > mcpAnswer || len(part) == mcpMostPart) {
			return part, i
		}
		part = append(part, all[i])
	}
	return part, 0
}

// pickOnly is the choice among a preview's entries, in its order.
func pickOnly(only, known []string) ([]string, error) {
	if only == nil {
		return known, nil
	}
	if len(only) == 0 {
		return nil, mcpInvalid("only is empty: name entries of the preview, or leave it out for all of them")
	}
	seen := map[string]bool{}
	for _, id := range only {
		if !slices.Contains(known, id) {
			return nil, mcpInvalid("only: the preview has no entry %q that can be acted on; take the ids from it exactly", clipText(id, mcpText))
		}
		if seen[id] {
			return nil, mcpInvalid("only: %q is named twice", clipText(id, mcpText))
		}
		seen[id] = true
	}
	return slices.DeleteFunc(slices.Clone(known), func(id string) bool { return !seen[id] }), nil
}
