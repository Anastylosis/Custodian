package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// sameSetup makes commands that reach the ledger and config this one runs with,
// from any folder, ready to paste.
func sameSetup(ledgerFlag string) func(args ...string) string {
	self := "custodian"
	if _, err := exec.LookPath(self); err != nil {
		if exe, err := os.Executable(); err == nil {
			self = exe
		}
	}
	var tail []string
	for _, f := range [][2]string{{"--config", flagConfigPath}, {"--ledger", ledgerFlag}} {
		if f[1] != "" {
			if abs, err := filepath.Abs(f[1]); err == nil {
				f[1] = abs
			}
			tail = append(tail, f[0], f[1])
		}
	}
	return func(args ...string) string {
		words := append(append([]string{self}, args...), tail...)
		for i, w := range words {
			words[i] = shellWord(w, runtime.GOOS == "windows")
		}
		return strings.Join(words, " ")
	}
}

// shellWord quotes w where a shell would take it apart.
func shellWord(w string, windows bool) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:+@%,=", r) || windows && r == '\\'
	}
	if w != "" && strings.IndexFunc(w, func(r rune) bool { return !plain(r) }) < 0 {
		return w
	}
	if windows {
		return `"` + w + `"`
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}
