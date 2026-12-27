package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	llmRepo    = "../.."
	llmProgram = "custodian"
)

var (
	llmFence = regexp.MustCompile("(?s)```[a-z]*\n(.*?)```")
	llmSpan  = regexp.MustCompile("`([^`\n]+)`")
	// The program where a command starts, not where a sentence names it.
	llmCall = regexp.MustCompile(`(?:^|\||;|&&| -- | server )\s*` + llmProgram + `(?:\s+(.*))?$`)
	llmFlag = regexp.MustCompile(`(?:^|[\s"\[(])(--[a-z][a-z0-9-]*)`)
	llmLink = regexp.MustCompile(`\]\(([^)#:]+)(?:#[^)]*)?\)`)
	llmBlob = regexp.MustCompile(`github\.com/Anastylosis/Custodian/blob/master/([\w./-]+)`)
	llmTool = regexp.MustCompile(`^[a-z]+(_[a-z]+)+$`)
	// Other programs whose flags are theirs.
	llmOthers = regexp.MustCompile(`^(claude|curl|cp|docker|mkdir|cd) `)
)

// Models act on what llm/ says, so a renamed command or flag there would send
// them off with something that no longer works.
func TestLLMDocs(t *testing.T) {
	texts := map[string]string{}
	err := filepath.WalkDir(llmRepo+"/llm", func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := filepath.Ext(p); ext == ".md" || ext == ".json" {
			b, err := os.ReadFile(p)
			texts[p] = strings.ReplaceAll(string(b), "\r\n", "\n")
			return err
		}
		return nil
	})
	if err != nil || len(texts) < 3 {
		t.Fatalf("reading llm/: %v (%d files)", err, len(texts))
	}
	for p, text := range texts {
		if filepath.Ext(p) == ".json" {
			llmCheckTools(t, p, text)
			continue
		}
		if filepath.Base(p) == "SKILL.md" {
			llmCheckHeader(t, p, text)
			llmCheckMCP(t, p, text)
		}
		llmCheckFiles(t, p, text)
		for _, m := range llmFence.FindAllStringSubmatch(text, -1) {
			for _, line := range strings.Split(m[1], "\n") {
				llmCheckCode(t, p, line, true)
			}
		}
		for _, m := range llmSpan.FindAllStringSubmatch(llmFence.ReplaceAllString(text, ""), -1) {
			llmCheckCode(t, p, m[1], false)
		}
	}
}

func llmCheckCode(t *testing.T, file, code string, fenced bool) {
	t.Helper()
	if m := llmCall.FindStringSubmatch(code); m != nil {
		llmCheckCall(t, file, llmWords(m[1]))
		return
	}
	if fenced || llmOthers.MatchString(code) {
		return
	}
	words := llmWords(code)
	if len(words) > 1 && !strings.HasPrefix(words[0], "-") && llmFlag.MatchString(code) {
		llmCheckCall(t, file, words) // a command without the program's name
		return
	}
	llmCheckFlags(t, file, code)
}

// llmWords splits a command line, up to a pipe, redirect or comment. Quoted
// words keep their opening quote, so they are not taken for commands or flags.
func llmWords(s string) []string {
	var out []string
	for _, w := range regexp.MustCompile(`"[^"]*"|'[^']*'|<[^>]*>|\S+`).FindAllString(s, -1) {
		if w == "|" || w == ">" || w == "&&" || strings.HasPrefix(w, "#") {
			break
		}
		out = append(out, w)
	}
	return out
}

func llmCheckCall(t *testing.T, file string, words []string) {
	t.Helper()
	call := llmProgram + " " + strings.Join(words, " ")
	var path []string
	flags, subs := llmCommand(t)
	for _, w := range words {
		if strings.HasPrefix(w, "-") {
			break
		}
		if !slices.Contains(subs, w) {
			if len(subs) > 0 && !strings.HasPrefix(w, "<") && !strings.Contains(w, "://") {
				t.Errorf("%s: `%s`: there is no command %q", file, call, w)
				return
			}
			break
		}
		path = append(path, w)
		flags, subs = llmCommand(t, path...)
	}
	for _, w := range words {
		name, _, _ := strings.Cut(w, "=")
		if len(name) > 1 && strings.HasPrefix(name, "-") && !slices.Contains(flags, name) {
			t.Errorf("%s: `%s`: %s has no flag %s", file, call, strings.Join(append([]string{llmProgram}, path...), " "), name)
		}
	}
}

func llmCheckFlags(t *testing.T, file, text string) {
	t.Helper()
	known := llmAllFlags(t)
	for _, m := range llmFlag.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(known, m[1]) {
			t.Errorf("%s: no %s command has the flag %s", file, llmProgram, m[1])
		}
	}
}

func llmAllFlags(t *testing.T, path ...string) []string {
	t.Helper()
	flags, subs := llmCommand(t, path...)
	for _, s := range subs {
		flags = append(flags, llmAllFlags(t, append(slices.Clone(path), s)...)...)
	}
	return flags
}

func llmCheckHeader(t *testing.T, file, text string) {
	t.Helper()
	head, _, ok := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---\n")
	if !ok || !strings.HasPrefix(text, "---\n") {
		t.Fatalf("%s: no header", file)
	}
	fields := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		k, v, _ := strings.Cut(line, ": ")
		fields[k] = v
	}
	if folder := filepath.Base(filepath.Dir(file)); fields["name"] != folder {
		t.Errorf("%s: name is %q, the folder %q", file, fields["name"], folder)
	}
	d := fields["description"]
	if n := utf8.RuneCountInString(d); n == 0 || n > 1024 {
		t.Errorf("%s: the description has %d characters, want 1 to 1024", file, n)
	}
	if strings.ContainsAny(d, "<>") || strings.Contains(d, ": ") || strings.Contains(d, " #") {
		t.Errorf("%s: the description holds an angle bracket, or something YAML reads as its own", file)
	}
}

// llmCheckFiles follows links to files of this repository.
func llmCheckFiles(t *testing.T, file, text string) {
	t.Helper()
	var paths []string
	for _, m := range llmLink.FindAllStringSubmatch(text, -1) {
		paths = append(paths, filepath.Join(filepath.Dir(file), filepath.FromSlash(m[1])))
	}
	for _, m := range llmBlob.FindAllStringSubmatch(text, -1) {
		paths = append(paths, filepath.Join(llmRepo, filepath.FromSlash(m[1])))
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: broken link: %v", file, err)
		}
	}
}

func llmCheckTools(t *testing.T, file, text string) {
	t.Helper()
	var tools []struct {
		Function struct {
			Name, Description string
			Parameters        struct {
				Properties map[string]struct{ Type, Description string }
				Required   []string
			}
		}
	}
	if err := json.Unmarshal([]byte(text), &tools); err != nil || len(tools) != 1 {
		t.Fatalf("%s: want one function: %v", file, err)
	}
	f := tools[0].Function
	args := f.Parameters.Properties["args"]
	if f.Name != "run_"+llmProgram || args.Type != "array" || !slices.Equal(f.Parameters.Required, []string{"args"}) {
		t.Errorf("%s: want run_%s with a required list args", file, llmProgram)
	}
	llmCheckFlags(t, file, f.Description+" "+args.Description)
	example := regexp.MustCompile(`\["[^\]]*\]`).FindString(f.Description)
	var words []string
	if err := json.Unmarshal([]byte(example), &words); err != nil {
		t.Fatalf("%s: example %q: %v", file, example, err)
	}
	llmCheckCall(t, file, words)
	_, list, _ := strings.Cut(args.Description, "the command: ")
	commands := strings.Split(strings.TrimSuffix(list, "."), ", ")
	_, subs := llmCommand(t)
	for _, c := range commands {
		if !slices.Contains(subs, c) {
			t.Errorf("%s: there is no command %q", file, c)
		}
	}
}

// llmCheckMCP checks the tool names in the section on MCP.
func llmCheckMCP(t *testing.T, file, text string) {
	t.Helper()
	_, section, ok := strings.Cut(text, "\n## MCP tools first\n")
	if !ok {
		t.Fatalf("%s: no section on MCP", file)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, m := range llmSpan.FindAllStringSubmatch(section, -1) {
		if llmTool.MatchString(m[1]) && !slices.Contains(mcpToolNames, m[1]) {
			t.Errorf("%s: there is no MCP tool %s", file, m[1])
		}
	}
}

// llmCommand gives the flags and subcommands of the command at path.
func llmCommand(t *testing.T, path ...string) (flags, subs []string) {
	t.Helper()
	c := NewRootCmd("test", "", "")
	for _, name := range path {
		i := slices.IndexFunc(c.Commands(), func(s *cobra.Command) bool { return s.Name() == name })
		if i < 0 {
			t.Fatalf("no command %v", path)
		}
		c = c.Commands()[i]
	}
	flags = []string{"--help", "-h"} // cobra adds these when a command runs
	if len(path) == 0 {
		flags = append(flags, "--version")
	}
	add := func(f *pflag.Flag) {
		flags = append(flags, "--"+f.Name)
		if f.Shorthand != "" {
			flags = append(flags, "-"+f.Shorthand)
		}
	}
	c.NonInheritedFlags().VisitAll(add)
	c.InheritedFlags().VisitAll(add)
	for _, s := range c.Commands() {
		subs = append(subs, s.Name())
	}
	return flags, subs
}
