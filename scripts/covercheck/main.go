// Command covercheck enforces the project's test coverage rule (AGENTS.md):
// the statements a change adds or edits must be at least -min percent
// covered, and the total coverage may not fall below the baseline file.
//
//	go test -coverprofile=cover.out ./...
//	go run ./scripts/covercheck -profile cover.out -base origin/main
//
// Without -base only the total is checked (pushes to main).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// block is one line of a cover profile: a range of a file, its statements and
// whether a test ran it.
type block struct {
	file             string
	startLine, endLn int
	stmts            int
	covered          bool
}

func main() { os.Exit(run(os.Args[1:], os.Stdout)) }

// run checks and returns the exit code: 0 when the rule holds, 1 when it
// does not, 2 when the check could not run.
func run(args []string, w io.Writer) int {
	fs := flag.NewFlagSet("covercheck", flag.ContinueOnError)
	fs.SetOutput(w)
	profile := fs.String("profile", "cover.out", "cover profile from go test -coverprofile")
	base := fs.String("base", "", "git revision the change is compared with (empty: only the total)")
	min := fs.Float64("min", 80, "minimum coverage, in percent, of the statements the change adds or edits")
	baseline := fs.String("baseline", ".coverage-baseline", "file holding the minimum total coverage, in percent")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fail := func(err error) int { fmt.Fprintln(w, "covercheck:", err); return 2 }

	module, err := modulePath("go.mod")
	if err != nil {
		return fail(err)
	}
	blocks, err := readProfile(*profile, module)
	if err != nil {
		return fail(err)
	}
	ok := true

	total := percent(sumStmts(blocks, nil))
	if b, err := os.ReadFile(*baseline); err == nil {
		want, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil {
			return fail(fmt.Errorf("%s: %w", *baseline, err))
		}
		fmt.Fprintf(w, "total coverage: %.1f%% (baseline %.1f%%)\n", total, want)
		if total+0.05 < want {
			fmt.Fprintf(w, "FAIL: the total coverage fell below the baseline in %s; add tests for what this change touched\n", *baseline)
			ok = false
		} else if total >= want+0.5 {
			fmt.Fprintf(w, "the total went up: raise %s to %.1f in this change (use the number CI prints)\n", *baseline, total)
		}
	} else {
		fmt.Fprintf(w, "total coverage: %.1f%% (no %s)\n", total, *baseline)
	}

	if *base != "" {
		changed, err := changedLines(*base)
		if err != nil {
			return fail(err)
		}
		cov, all := sumStmts(blocks, changed)
		if all == 0 {
			fmt.Fprintln(w, "changed code: no statements to cover")
		} else {
			p := percent(cov, all)
			fmt.Fprintf(w, "changed code: %.1f%% of %d statements covered (minimum %.0f%%)\n", p, all, *min)
			if p+1e-9 < *min {
				ok = false
				fmt.Fprintln(w, "FAIL: statements this change adds or edits that no test runs:")
				for _, l := range uncovered(blocks, changed) {
					fmt.Fprintln(w, "  "+l)
				}
			}
		}
	}
	if !ok {
		return 1
	}
	return 0
}

func modulePath(gomod string) (string, error) {
	b, err := os.ReadFile(gomod)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "module" {
			return f[1], nil
		}
	}
	return "", fmt.Errorf("%s: no module line", gomod)
}

var profileLine = regexp.MustCompile(`^(.+):(\d+)\.\d+,(\d+)\.\d+ (\d+) (\d+)$`)

// readProfile reads a cover profile. A block listed several times (a package
// tested by several test binaries) counts once, covered if any run covered it.
func readProfile(path, module string) ([]block, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	seen := map[string]int{}
	var out []block
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := profileLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue // the mode: line
		}
		start, _ := strconv.Atoi(m[2])
		end, _ := strconv.Atoi(m[3])
		stmts, _ := strconv.Atoi(m[4])
		count, _ := strconv.Atoi(m[5])
		file := strings.TrimPrefix(strings.TrimPrefix(m[1], module), "/")
		key := m[1] + ":" + m[2] + ":" + m[3]
		if i, ok := seen[key]; ok {
			out[i].covered = out[i].covered || count > 0
			continue
		}
		seen[key] = len(out)
		out = append(out, block{file: file, startLine: start, endLn: end, stmts: stmts, covered: count > 0})
	}
	return out, sc.Err()
}

// changedLines are the lines of non-test Go files the change adds or edits
// against base, by file.
func changedLines(base string) (map[string]map[int]bool, error) {
	cmd := exec.Command("git", "diff", "--unified=0", "--no-color", "--no-ext-diff", base+"...HEAD", "--", "*.go")
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s...HEAD: %w", base, err)
	}
	return parseDiff(string(b)), nil
}

var hunk = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

func parseDiff(diff string) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	file := ""
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "+++ "):
			file = ""
			if p := strings.TrimPrefix(l, "+++ "); strings.HasPrefix(p, "b/") && !strings.HasSuffix(p, "_test.go") {
				file = strings.TrimPrefix(p, "b/")
			}
		case file != "" && strings.HasPrefix(l, "@@"):
			m := hunk.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			start, _ := strconv.Atoi(m[1])
			n := 1
			if m[2] != "" {
				n, _ = strconv.Atoi(m[2])
			}
			if out[file] == nil {
				out[file] = map[int]bool{}
			}
			for i := start; i < start+n; i++ {
				out[file][i] = true
			}
		}
	}
	return out
}

// touches reports whether a block holds one of the lines.
func touches(b block, lines map[int]bool) bool {
	for l := b.startLine; l <= b.endLn; l++ {
		if lines[l] {
			return true
		}
	}
	return false
}

// sumStmts counts covered and all statements, of every block or only of the
// blocks holding a changed line.
func sumStmts(blocks []block, changed map[string]map[int]bool) (cov, all int) {
	for _, b := range blocks {
		if changed != nil && !touches(b, changed[b.file]) {
			continue
		}
		all += b.stmts
		if b.covered {
			cov += b.stmts
		}
	}
	return cov, all
}

func percent(cov, all int) float64 {
	if all == 0 {
		return 100
	}
	return 100 * float64(cov) / float64(all)
}

func uncovered(blocks []block, changed map[string]map[int]bool) []string {
	var out []string
	for _, b := range blocks {
		if !b.covered && b.stmts > 0 && touches(b, changed[b.file]) {
			out = append(out, fmt.Sprintf("%s:%d-%d", b.file, b.startLine, b.endLn))
		}
	}
	sort.Strings(out)
	return out
}
