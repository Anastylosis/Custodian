package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// decodeStrict unmarshals data onto cfg the way yaml.Unmarshal does, except
// that a key with no matching struct field anywhere in the document is now
// an error, not something yaml.v3 quietly drops. "path_maps:" where the
// schema wants "path_map:" used to parse clean and leave sidecars.path_map
// empty — exactly the unreachable-library situation REBUILD.md warns about —
// with nothing to say why until a mount turned up missing, far from the
// config file that caused it.
//
// A key in the retired map (retired.go) is the one exception: it is
// stripped out before the strict pass, so an old config file still loads.
// `custodian config validate` is where a retired key gets explained and what
// replaced it named; Load refusing to start over one would be a worse
// regression than the silent-typo bug this fixes.
func decodeStrict(data []byte, cfg *Config) error {
	var doc map[string]yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	stripped := false
	for k := range retired {
		if _, ok := doc[k]; ok {
			delete(doc, k)
			stripped = true
		}
	}
	if !stripped {
		// Nothing to strip: decode the file itself, so errors name its lines.
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
			return unknownKeyError(err)
		}
		return nil
	}

	// Re-marshal the filtered document and decode that, rather than the
	// original bytes, so a retired section's own (possibly quite different,
	// possibly invalid) shape never reaches the strict pass. This does mean
	// the line numbers in an unknown-key error below belong to the
	// regenerated document, not the file on disk — not worth carrying
	// yaml.v3's own decoder past its public API just to keep them, when the
	// key name and the suggestion are what actually answers "what did I
	// typo".
	filtered, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}

	dec := yaml.NewDecoder(bytes.NewReader(filtered))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		// The line numbers are the re-encoded document's, not the file's.
		return fmt.Errorf("%w (with retired keys removed; line numbers are approximate — `custodian config validate` names the retired keys)", unknownKeyError(err))
	}
	return nil
}

// unknownFieldPattern matches one of yaml.v3's KnownFields errors: "line 12:
// field acess not found in type config.SidecarsConfig". Anything else
// yaml.v3 raised through the same call — a type mismatch, say — is passed
// through unchanged; this only dresses up the unknown-key case.
var unknownFieldPattern = regexp.MustCompile(`^line \d+: field (\S+) not found in type (\S+)$`)

// unknownKeyError rewrites a *yaml.TypeError's messages, naming each unknown
// key's nearest valid one, so "sidecars: path_maps" reads as "did you mean
// path_map?" instead of a struct type most users have never seen.
func unknownKeyError(err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	types := schemaStructsByName()
	msgs := make([]string, 0, len(te.Errors))
	for _, e := range te.Errors {
		m := unknownFieldPattern.FindStringSubmatch(e)
		if m == nil {
			msgs = append(msgs, e)
			continue
		}
		key, typeName := m[1], m[2]
		msg := fmt.Sprintf("unknown key %q", key)
		if candidates := yamlKeysOf(types[typeName]); len(candidates) > 0 {
			if best := nearestKey(key, candidates); best != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", best)
			}
		}
		msgs = append(msgs, msg)
	}
	return errors.New(strings.Join(msgs, "; "))
}

// schemaStructsByName walks the Config schema and returns every struct type
// reachable from it, keyed by the name yaml.v3's KnownFields error names it
// with (e.g. "config.SidecarsConfig") — the only handle an unknown-key error
// gives us back to the section it belongs to.
func schemaStructsByName() map[string]reflect.Type {
	types := map[string]reflect.Type{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Slice || t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return
		}
		if _, seen := types[t.String()]; seen {
			return
		}
		types[t.String()] = t
		for i := 0; i < t.NumField(); i++ {
			walk(t.Field(i).Type)
		}
	}
	walk(reflect.TypeOf(Config{}))
	return types
}

// yamlKeysOf lists a struct's own yaml keys — not its nested structs' — for
// a nearest-match suggestion. t may be the zero Value when the offending
// type was not found in the schema.
func yamlKeysOf(t reflect.Type) []string {
	if t == nil {
		return nil
	}
	keys := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}

// nearestKey returns whichever candidate is closest to bad by edit distance,
// case-insensitively. Ties go to the first candidate in schema field order,
// which is deterministic (unlike ranging over a map) and puts the more
// commonly-set fields first.
func nearestKey(bad string, candidates []string) string {
	best, bestDist := "", -1
	bad = strings.ToLower(bad)
	for _, c := range candidates {
		d := levenshtein(bad, strings.ToLower(c))
		if bestDist == -1 || d < bestDist {
			best, bestDist = c, d
		}
	}
	return best
}

// levenshtein returns the edit distance between two strings: insertions,
// deletions and substitutions, each counted once. Good enough for a
// "did you mean" over a few dozen short, mostly-distinct config keys —
// nothing here needs a faster algorithm.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
