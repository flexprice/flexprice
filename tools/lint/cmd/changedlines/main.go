// changedlines reads `file:line:col: message` diagnostics on stdin and keeps
// codelint and spacing findings on lines changed since the merge base with -base
// (every line of an untracked file counts), plus every loglint finding under
// internal/, which is a whole-repo gate. Only blocking findings exit 1.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	diagnosticPattern = regexp.MustCompile(`^([^:\s]+):(\d+):\d+: (.*)$`)
	// Only our analyzers' findings are filtered; anything else in diagnostic
	// form is a compiler error and is always shown.
	findingPattern = regexp.MustCompile(`^(?:warning: )?(?:LL|CL)\d{3}:`)
	// codelint appends "(lines N-M)" to a finding about a span, such as a
	// whole comment group; the finding is kept when any line of the span changed.
	spanPattern       = regexp.MustCompile(`\(lines (\d+)-(\d+)\)$`)
	fileHeaderPattern = regexp.MustCompile(`^\+\+\+ b/(.+)$`)
	hunkPattern       = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)
)

const (
	wholeRepoRoot = "internal/"
	// Match the pinned wsl diagnostic exactly. Unknown output must still fail the build.
	afterBlockMessage = "missing whitespace below this line (after-block)"
)

type lineRange struct {
	start int
	end   int
}

type changes struct {
	ranges       map[string][]lineRange
	deletedAfter map[string][]int
	untracked    map[string]bool
}

// overlaps is true when any line from first through last changed.
func (c changes) overlaps(path string, first, last int) bool {
	if c.untracked[path] {
		return true
	}
	for _, r := range c.ranges[path] {
		if r.start <= last && r.end >= first {
			return true
		}
	}
	return false
}

func main() {
	base := flag.String("base", "origin/develop", "ref the branch is compared against")
	flag.Parse()

	changed, err := changesSince(*base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "changedlines:", err)
		os.Exit(2)
	}

	cwd, _ := os.Getwd()
	kept, err := changed.filter(cwd, os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "changedlines: reading diagnostics:", err)
		os.Exit(2)
	}
	if kept > 0 {
		fmt.Fprintf(os.Stderr, "%d finding(s) from loglint, codelint and block spacing (base %s)\n", kept, *base)
		os.Exit(1)
	}
}

func (c changes) filter(cwd string, input io.Reader, output io.Writer) (int, error) {
	kept := 0
	packageHeader := ""
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			packageHeader = line
			continue
		}
		if strings.TrimSpace(line) == "" {
			continue
		}

		match := diagnosticPattern.FindStringSubmatch(line)
		afterBlock := match != nil && match[3] == afterBlockMessage
		if match == nil || (!afterBlock && !findingPattern.MatchString(match[3])) {
			// A compiler error or tool failure, whatever line it names: never hide it,
			// and keep the package header that says where it came from.
			if packageHeader != "" {
				fmt.Fprintln(output, packageHeader)
				packageHeader = ""
			}
			fmt.Fprintln(output, line)
			kept++
			continue
		}
		if strings.HasPrefix(match[3], "warning: LL") {
			// loglint's LL008 is advisory; lint-ci drops it too.
			continue
		}

		path := relative(cwd, match[1])
		loglint := strings.HasPrefix(match[3], "LL")
		internal := strings.HasPrefix(path, wholeRepoRoot)
		if loglint && internal {
			fmt.Fprintln(output, line)
			kept++
			continue
		}

		// Only codelint checks packages outside internal/ and cmd/.
		if (loglint || afterBlock) && !internal && !strings.HasPrefix(path, "cmd/") {
			continue
		}

		first, _ := strconv.Atoi(match[2])
		last := first
		if afterBlock {
			// wsl reports the brace, but inserts the blank line on the next line.
			last++
		} else if span := spanPattern.FindStringSubmatch(match[3]); span != nil {
			first, _ = strconv.Atoi(span[1])
			last, _ = strconv.Atoi(span[2])
		}

		deletedGap := afterBlock && slices.Contains(c.deletedAfter[path], first)
		if !deletedGap && !c.overlaps(path, first, last) {
			continue
		}
		fmt.Fprintln(output, line)
		if !strings.HasPrefix(match[3], "warning: CL") {
			kept++
		}
	}
	return kept, scanner.Err()
}

func changesSince(base string) (changes, error) {
	mergeBase, err := git("merge-base", base, "HEAD")
	if err != nil {
		return changes{}, fmt.Errorf("merge-base with %s: %w", base, err)
	}
	// Explicit prefixes and unquoted paths keep the output parseable whatever
	// diff.noprefix, diff.mnemonicPrefix or core.quotePath the developer set.
	// Paths with spaces or quotes are out of scope: Go files here are snake_case
	// and go vet's own file:line:col output could not carry them either.
	diff, err := git("-c", "core.quotePath=false", "diff", "-U0", "--no-color", "--no-ext-diff",
		"--src-prefix=a/", "--dst-prefix=b/", strings.TrimSpace(mergeBase))
	if err != nil {
		return changes{}, fmt.Errorf("diff: %w", err)
	}
	untracked, err := git("-c", "core.quotePath=false", "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return changes{}, fmt.Errorf("ls-files: %w", err)
	}

	result := changes{
		ranges:       map[string][]lineRange{},
		deletedAfter: map[string][]int{},
		untracked:    map[string]bool{},
	}
	current := ""
	for _, line := range strings.Split(diff, "\n") {
		if m := fileHeaderPattern.FindStringSubmatch(line); m != nil {
			current = m[1]
			continue
		}
		m := hunkPattern.FindStringSubmatch(line)
		if m == nil || current == "" {
			continue
		}
		start, _ := strconv.Atoi(m[1])
		count := 1
		if m[2] != "" {
			count, _ = strconv.Atoi(m[2])
		}
		if count == 0 {
			// A +N,0 hunk joins line N to its new neighbour without editing either.
			result.deletedAfter[current] = append(result.deletedAfter[current], start)
			continue
		}
		result.ranges[current] = append(result.ranges[current], lineRange{start: start, end: start + count - 1})
	}
	for _, path := range strings.Split(strings.TrimSpace(untracked), "\n") {
		if path != "" {
			result.untracked[path] = true
		}
	}
	return result, nil
}

func git(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// relative maps a diagnostic path onto the repo-relative form git diff prints.
func relative(cwd, path string) string {
	if filepath.IsAbs(path) {
		if rel, err := filepath.Rel(cwd, path); err == nil {
			path = rel
		}
	}
	return filepath.ToSlash(strings.TrimPrefix(path, "./"))
}
