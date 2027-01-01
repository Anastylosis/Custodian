// Package organize computes ideal file paths from Stash scene metadata
// and a configurable template, then proposes moves via Stash's moveFiles.
package organize

import (
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
	"golang.org/x/text/unicode/norm"
)

// maxPathLen is the maximum total path length we'll produce. Paths longer
// than this get truncated with a _{id} suffix for uniqueness.
const maxPathLen = 240 // leave room for the _{id}.ext suffix

// ComputeTargetPath applies the path template to a scene's metadata and
// returns the full target path (base_dir + rendered template). Returns ""
// and a reason if the scene lacks required fields, or if one sanitises away
// to nothing.
func ComputeTargetPath(scene *stash.Scene, file *stash.File, cfg *config.OrganizeConfig) (string, string) {
	vars := extractVars(scene, file, cfg)
	if cfg.UnicodeNames {
		// One name in two normalisations must file to one folder.
		for k, v := range vars {
			vars[k] = norm.NFC.String(v)
		}
	}

	// Required fields are checked twice: first that Stash gave us something
	// at all, then that the something survives sanitising. Checking only the
	// raw value here and letting sanitizePath clean the assembled path
	// afterwards was the bug: a performer or studio name that sanitised to
	// "" left an empty path component, which path.Clean then silently
	// dropped, filing the scene one level up instead of refusing it.
	for _, field := range cfg.RequiredFields {
		v := vars[field]
		if v == "" {
			return "", "missing required field: " + field
		}
		// Only a folder component can vanish and refile the scene a level up.
		if strings.Contains(path.Dir(cfg.PathTemplate), "{"+field+"}") && sanitizedFieldEmpty(v, cfg.UnicodeNames) {
			return "", "not fileable: " + field + " is empty after sanitising"
		}
	}

	rendered := renderTemplate(cfg.PathTemplate, vars, cfg)
	if rendered == "" {
		return "", "template rendered to empty string"
	}
	if reason := lostComponent(cfg.PathTemplate, rendered, vars); reason != "" {
		return "", reason
	}

	// BaseDir and rendered are Stash paths, always forward-slash — join with
	// "path", not "path/filepath", which would use "\" on Windows.
	fullPath := path.Join(cfg.BaseDir, rendered)

	// Enforce path length limit to avoid filesystem errors.
	fullPath = truncatePath(fullPath, scene.ID)

	return fullPath, ""
}

// extractVars builds the {variable} → value map from scene metadata.
func extractVars(scene *stash.Scene, file *stash.File, cfg *config.OrganizeConfig) map[string]string {
	vars := map[string]string{
		"id":         scene.ID,
		"title":      trimTitle(scene.Title),
		"date":       scene.Date,
		"year":       "",
		"performer":  "",
		"studio":     "",
		studioPath:   "",
		"resolution": "",
		"ext":        "",
	}

	if len(scene.Date) >= 4 {
		vars["year"] = scene.Date[:4]
	}

	if scene.Studio != nil && scene.Studio.Name != "" {
		vars["studio"] = scene.Studio.Name
		vars[studioPath] = strings.Join(studioNames(scene.Studio), folderSep)
	}

	// Performer selection.
	vars["performer"] = pickPerformer(scene.Performers, cfg.PerformerStrategy)
	vars["performers"] = joinPerformers(scene.Performers, cfg)

	if file != nil {
		vars["resolution"] = heightToToken(file.Height)
		ext := strings.TrimPrefix(path.Ext(file.Basename), ".")
		if ext == "" {
			ext = "mp4"
		}
		vars["ext"] = ext
		vars["stem"] = strings.TrimSuffix(file.Basename, path.Ext(file.Basename))
	}

	return vars
}

// trimTitle strips separator characters from a title's edges. Stash-box
// titles sometimes keep a dangling " -" where a site suffix was cut, which
// would otherwise render as "Title.-_540p" — a dash the filename grammar
// reads as part of the title.
func trimTitle(t string) string {
	return strings.Trim(t, " -_.")
}

// pickPerformer selects the "primary" performer from the scene's list.
func pickPerformer(performers []stash.Performer, strategy string) string {
	if len(performers) == 0 {
		return ""
	}
	switch strategy {
	case "first_listed":
		return performers[0].Name
	case "first_alphabetical":
		names := make([]string, len(performers))
		for i, p := range performers {
			names[i] = p.Name
		}
		sort.Strings(names)
		return names[0]
	default:
		return performers[0].Name
	}
}

// joinPerformers builds the {performers} variable: all performer names
// joined by underscore (spaces within names stay as spaces — substituteVars
// will replace them with space_char later). If the scene has more performers
// than cfg.MaxPerformersInFilename, returns empty string (performers omitted).
func joinPerformers(performers []stash.Performer, cfg *config.OrganizeConfig) string {
	if len(performers) == 0 {
		return ""
	}
	if cfg.MaxPerformersInFilename > 0 && len(performers) > cfg.MaxPerformersInFilename {
		return ""
	}
	names := make([]string, len(performers))
	for i, p := range performers {
		names[i] = p.Name
	}
	sort.Strings(names)
	return strings.Join(names, "_")
}

// renderTemplate substitutes {variables} in the template string. The
// folder part and filename part get different space-char treatment.
func renderTemplate(tmpl string, vars map[string]string, cfg *config.OrganizeConfig) string {
	// Split into directory and filename at the last separator. tmpl is a
	// config-authored template, always "/"-separated (like every other Stash
	// path), so "path" — never "path/filepath" — does the splitting.
	dir, base := path.Split(tmpl)

	// Render the filename part (spaces → space_char, typically ".").
	base = substituteVars(base, vars, cfg.SpaceChar)

	// Render the directory part (spaces → folder_space_char, typically " ").
	dir = substituteVars(dir, vars, cfg.FolderSpaceChar)

	// Clean up any double separators or trailing slashes.
	result := path.Join(dir, base)
	return sanitizePath(result, cfg.UnicodeNames)
}

// substituteVars replaces {key} placeholders with values, using spaceChar
// to replace spaces within each value. Each value is sanitized first
// (slashes removed, control chars stripped) to prevent path injection.
func substituteVars(s string, vars map[string]string, spaceChar string) string {
	// One pass over the template: a value is never scanned for placeholders,
	// so a title holding "{performer}" renders the same on every run.
	return placeholderRe.ReplaceAllStringFunc(s, func(ph string) string {
		val, ok := vars[ph[1:len(ph)-1]]
		if !ok {
			return ph
		}
		if ph == "{"+studioPath+"}" {
			parts := strings.Split(val, folderSep)
			for i, part := range parts {
				parts[i] = spaced(sanitizeValue(part), spaceChar)
			}
			return strings.Join(parts, "/")
		}
		return spaced(sanitizeValue(val), spaceChar)
	})
}

// spaced writes v's spaces as spaceChar.
func spaced(rendered, spaceChar string) string {
	if spaceChar != " " && spaceChar != "" {
		return strings.ReplaceAll(rendered, " ", spaceChar)
	}
	return rendered
}

// studioPath is the one variable that is more than one folder: the studio
// under its parents. folderSep is between its names until they are cleaned,
// since a studio's own name may hold a slash.
const (
	studioPath = "studio_path"
	folderSep  = "\x1f"
)

// studioNames is st's parents, topmost first, and st itself. One named like
// the folder above it gets no folder of its own.
func studioNames(st *stash.Studio) []string {
	var names []string
	for ; st != nil && st.Name != "" && len(names) < maxStudioDepth; st = st.ParentStudio {
		if n := len(names); n == 0 || !strings.EqualFold(names[n-1], st.Name) {
			names = append(names, st.Name)
		}
	}
	slices.Reverse(names)
	return names
}

// maxStudioDepth bounds a chain of parents, which a server may have in a ring.
const maxStudioDepth = 10

var placeholderRe = regexp.MustCompile(`\{[A-Za-z0-9_]+\}`)

// illegalCharsReplacer removes or replaces the punctuation Windows and SMB
// shares disallow in a path component. It is package-level so
// sanitizedFieldEmpty can ask the same question sanitizePath does further
// down the line: would this value survive at all?
var illegalCharsReplacer = strings.NewReplacer(
	":", "-",
	"?", "",
	"*", "",
	"\"", "",
	"<", "",
	">", "",
	"|", "",
)

// keepRune reports whether sanitizePath keeps r. Printable ASCII always
// (illegalCharsReplacer has already dealt with the bytes not welcome there).
// With organize.unicode_names, letters, digits and the combining marks many
// scripts spell with are kept too; off by default, because turning it on
// re-spells every filed path with a non-ASCII letter. Emoji, other symbols
// and control characters go either way.
func keepRune(r rune, unicodeNames bool) bool {
	if r >= 0x20 && r <= 0x7E {
		return true
	}
	if !unicodeNames {
		return false
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.In(r, unicode.Mn, unicode.Mc)
}

// sanitizePath cleans up characters that are problematic in filenames.
func sanitizePath(p string, unicodeNames bool) string {
	// Replace characters that cause trouble on common filesystems.
	p = illegalCharsReplacer.Replace(p)

	p = strings.Map(func(r rune) rune {
		if keepRune(r, unicodeNames) {
			return r
		}
		return -1
	}, p)
	if unicodeNames {
		// A stripped character between a letter and its mark leaves them apart.
		p = norm.NFC.String(p)
	}

	// Collapse multiple spaces/dots/underscores left by stripping.
	for strings.Contains(p, "  ") {
		p = strings.ReplaceAll(p, "  ", " ")
	}
	for strings.Contains(p, "..") {
		p = strings.ReplaceAll(p, "..", ".")
	}
	for strings.Contains(p, "__") {
		p = strings.ReplaceAll(p, "__", "_")
	}

	// Strip leading/trailing dots and spaces from each path component
	// (Windows rejects these). p is a Stash path, always "/"-separated,
	// regardless of the OS running this code.
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = strings.TrimFunc(part, func(r rune) bool {
			return r == '.' || r == ' '
		})
	}
	p = strings.Join(parts, "/")

	return path.Clean(p)
}

// sanitizeValue cleans a single template variable value before substitution.
// This runs BEFORE the value is placed into the path, so slashes in a
// performer name like "Step-Mom/Step-Son" don't create subdirectories.
func sanitizeValue(v string) string {
	// Replace forward slash with dash (would create unwanted subdirs).
	v = strings.ReplaceAll(v, "/", "-")
	// Replace backslash too (Windows path separator).
	v = strings.ReplaceAll(v, "\\", "-")
	// Strip control characters.
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, v)
	return v
}

// sanitizedFieldEmpty reports whether v — a required field's raw value —
// would render as nothing once it goes through what its own path component
// goes through: sanitizeValue's pass, the punctuation Windows/SMB disallow,
// keepRune's filter, and the leading/trailing dot-and-space trim every path
// component gets (mirroring sanitizePath's own TrimFunc below). A field
// present in the metadata but empty by the end of that is not fileable, and
// must say so rather than let path.Clean quietly drop the component.
func sanitizedFieldEmpty(v string, unicodeNames bool) bool {
	v = sanitizeValue(v)
	v = illegalCharsReplacer.Replace(v)
	v = strings.Map(func(r rune) rune {
		if keepRune(r, unicodeNames) {
			return r
		}
		return -1
	}, v)
	v = strings.TrimFunc(v, func(r rune) bool { return r == '.' || r == ' ' })
	return v == ""
}

// truncatePath ensures the total path length stays under maxPathLen.
// If it's too long, the filename (last component) gets truncated and
// a _{sceneID} suffix is appended for uniqueness.
func truncatePath(fullPath string, sceneID string) string {
	if len(fullPath) <= maxPathLen {
		return fullPath
	}

	dir := capComponents(path.Dir(fullPath))
	ext := path.Ext(fullPath)
	suffix := "_" + sceneID + ext

	// How much room do we have for the base name?
	available := maxPathLen - len(dir) - 1 - len(suffix) // -1 for separator
	if available < 10 {
		// Dir itself is too long; just use scene ID as filename.
		return path.Join(dir, sceneID+ext)
	}

	base := strings.TrimSuffix(path.Base(fullPath), ext)
	if len(base) > available {
		// Cut on a rune boundary: a split rune is an invalid name.
		for available > 0 && !utf8.RuneStart(base[available]) {
			available--
		}
		base = base[:available]
	}
	// Trim trailing dots/spaces from the truncated base.
	base = strings.TrimRight(base, ". ")

	return path.Join(dir, base+suffix)
}

// heightToToken maps video height to a filename resolution token.
func heightToToken(h int) string {
	switch {
	case h <= 0:
		return ""
	case h <= 480:
		return "480p"
	case h <= 540:
		return "540p"
	case h <= 720:
		return "720p"
	case h <= 1080:
		return "1080p"
	case h <= 1440:
		return "1440p"
	case h <= 2160:
		return "4k"
	case h <= 4320:
		return "8k"
	default:
		return "8k"
	}
}

// maxComponentLen is the per-name limit of the filesystems a library sits on.
const maxComponentLen = 255

// capComponents shortens each folder name to maxComponentLen bytes, on a rune
// boundary: a non-Latin studio or performer name can exceed it on its own.
func capComponents(dir string) string {
	parts := strings.Split(dir, "/")
	for i, part := range parts {
		if len(part) <= maxComponentLen {
			continue
		}
		n := maxComponentLen
		for n > 0 && !utf8.RuneStart(part[n]) {
			n--
		}
		parts[i] = strings.TrimRight(part[:n], ". ")
	}
	return strings.Join(parts, "/")
}

// lostComponent catches what sanitising emptied whatever field it came from:
// a folder that vanished, which would file the scene a level up, or a
// filename left with no name before its extension.
func lostComponent(tmpl, rendered string, vars map[string]string) string {
	folders := func(p string) int {
		d := path.Dir(p)
		if d == "." || d == "/" {
			return 0
		}
		return strings.Count(strings.Trim(d, "/"), "/") + 1
	}
	want := folders(tmpl)
	if strings.Contains(path.Dir(tmpl), "{"+studioPath+"}") {
		// A parent whose name came to nothing counts as lost too.
		want += strings.Count(vars[studioPath], folderSep)
	}
	if folders(rendered) < want {
		for key, v := range vars {
			if v == "" && strings.Contains(path.Dir(tmpl), "{"+key+"}") {
				return "not fileable: {" + key + "} is missing, and it names a folder in path_template"
			}
		}
		return "not fileable: a folder in path_template is empty after sanitising"
	}
	base := path.Base(rendered)
	if strings.HasSuffix(tmpl, ".{ext}") && (path.Ext(base) == "" || strings.TrimSuffix(base, path.Ext(base)) == "") {
		return "not fileable: the filename is empty after sanitising"
	}
	return ""
}
