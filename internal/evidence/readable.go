package evidence

import (
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

var hexStem = regexp.MustCompile(`^[0-9a-f]{16,}$`)

// nameNoise are words that say what a file is, not which scene it holds.
var nameNoise = map[string]bool{
	"avc": true, "hevc": true, "uhd": true, "fullhd": true, "web": true, "webdl": true,
	"img": true, "vid": true, "mov": true, "video": true, "movie": true, "clip": true, "scene": true, "file": true,
	"download": true, "untitled": true, "copy": true,
}

// readableName reports whether basename holds at least one real word, unlike
// a hash, a bare resolution or a camera's counter.
func readableName(basename string) bool {
	stem := strings.ToLower(strings.TrimSuffix(basename, filepath.Ext(basename)))
	words := strings.FieldsFunc(stem, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && r != '\'' && r != '’'
	})
	if hexStem.MatchString(strings.Join(words, "")) {
		return false
	}
	for _, w := range words {
		if isNameWord(w) {
			return true
		}
	}
	return false
}

func isNameWord(token string) bool {
	word := strings.TrimFunc(token, unicode.IsDigit)
	if len([]rune(word)) < 3 || nameNoise[word] || strings.ContainsFunc(word, unicode.IsDigit) {
		return false
	}
	if word != token && strings.Trim(word, "abcdef") == "" {
		return false
	}
	ascii := !strings.ContainsFunc(word, func(r rune) bool { return r > unicode.MaxASCII })
	return !ascii || strings.ContainsAny(word, "aeiouy")
}
