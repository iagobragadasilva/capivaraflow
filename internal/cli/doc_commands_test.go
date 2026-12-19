package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Words that may follow "capi" in prose without being a command.
var notCommands = map[string]bool{
	"is": true, "and": true, "or": true, "itself": true, "binary": true, "file": true, "command": true,
	"commands": true, "on": true, "in": true, "the": true, "a": true, "to": true, "as": true, "of": true,
	"from": true, "with": true, "that": true, "it": true, "at": true, "e": true, "y": true, "de": true,
	"yourself": true, "again": true, "for": true, "was": true, "has": true, "works": true, "runs": true,
	"keeps": true, "can": true, "does": true, "there": true, "here": true, "only": true, "key": true,
	"opens": true, "needs": true, "reads": true, "offers": true, "ends": true, "looks": true, "gets": true,
}

var capiRe = regexp.MustCompile(`(?:^|[^\w./-])capi((?: [a-z][a-z0-9-]*)+)`)

// Every command the documentation, the help texts and the panel mention
// exists, under its current name: an older form (hidden, kept for scripts)
// or a command that does not exist fails here.
func TestMentionedCommandsExist(t *testing.T) {
	root := newRoot()
	var files []string
	for _, f := range []string{"README.md", "AGENTS.md", "deploy/config.example.yaml"} {
		files = append(files, filepath.Join("..", "..", f))
	}
	for _, dir := range []string{"docs", "internal"} {
		filepath.WalkDir(filepath.Join("..", "..", dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".svelte-kit" || d.Name() == "build") {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			switch {
			case strings.HasSuffix(p, "_test.go"), strings.HasSuffix(p, "internal/cli/root.go"), strings.HasSuffix(p, "internal/ctl/tree.go"):
			case strings.HasSuffix(p, ".go"), strings.HasSuffix(p, ".md"), strings.HasSuffix(p, ".svelte"), strings.HasSuffix(p, ".ts"):
				files = append(files, p)
			}
			return nil
		})
	}
	seen := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.Contains(strings.ToLower(line), "older") {
				continue // the older forms, named on purpose
			}
			for _, m := range capiRe.FindAllStringSubmatch(line, -1) {
				words := strings.Fields(m[1])
				if notCommands[words[0]] || regexp.MustCompile(`^v[0-9]`).MatchString(words[0]) {
					continue
				}
				seen++
				if problem := checkPath(root, words, line); problem != "" {
					t.Errorf("%s:%d: capi %s: %s", f, i+1, strings.Join(words, " "), problem)
				}
			}
		}
	}
	if seen < 200 {
		t.Fatalf("only %d mentions found: is the search broken?", seen)
	}
}

// checkPath follows words down the command tree.
func checkPath(root *cobra.Command, words []string, line string) string {
	c := root
	for i, w := range words {
		next := child(c, w)
		if next == nil {
			if i == 0 {
				return "no such command"
			}
			return ""
		}
		if next.Hidden {
			if to := movedHint(next); !strings.Contains(line, to) {
				return "an older form: say " + to
			}
			return "" // an older form next to what replaced it
		}
		c = next
	}
	return ""
}

func child(c *cobra.Command, w string) *cobra.Command {
	for _, s := range c.Commands() {
		if s.Name() == w || s.HasAlias(w) {
			return s
		}
	}
	return nil
}

func movedHint(c *cobra.Command) string {
	for p := c; p != nil; p = p.Parent() {
		if to := p.Annotations["capivaraflow/moved"]; to != "" {
			return to
		}
	}
	return "the current command"
}
