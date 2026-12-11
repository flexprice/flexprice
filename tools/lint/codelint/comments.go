package codelint

import (
	"go/ast"
	"go/token"
	"regexp"
	"strings"
)

const codeComment = "CL001"

// Past this a comment is carrying background, not a constraint.
const maxCommentLines = 4

var (
	// Tool directives and Swagger `@` annotations are read by machines, not people.
	directivePattern  = regexp.MustCompile(`^(?:go:|lint:|nolint|want |export |sys |line |extern |\+build|@[A-Za-z])`)
	dividerPattern    = regexp.MustCompile(`^[-=*#~_/+]{3,}|[-=*#~_]{3,}\s*$`)
	taskMarkerPattern = regexp.MustCompile(`\b(?:TODO|FIXME|XXX|HACK)\b`)
	taskLinkPattern   = regexp.MustCompile(`FLE-\d+|#\d+|https?://`)
	ticketPattern     = regexp.MustCompile(`\bFLE-\d+\b`)
	quarantinePattern = regexp.MustCompile(`^quarantine:`)
	licensePattern    = regexp.MustCompile(`(?i)@license|\bcopyright\b|SPDX-License-Identifier`)
	// Each alternative is code-shaped on its own: a block opener ending in `{`, a
	// keyword with at most one operand, a call, an assignment that is not `==`, a
	// closing brace, or an increment. Prose such as "if the provider omits the
	// currency" or "return the row to the caller" matches none of them.
	commentedCodePattern = regexp.MustCompile(`^(?:(?:if|for|switch|select)\b.*\{|(?:return|defer|go|break|continue)(?:\s+\S+)?|[\w.\[\]]+\(.*\)|[\w.\[\], ]+\s*:?=\s*[^=\s].*|\}(?:\s*else\s*\{)?|[\w.]+\+\+|[\w.]+--)$`)
	wordPattern          = regexp.MustCompile(`[a-z0-9]+`)
	camelBoundaryPattern = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

// fillerWords carry no meaning when deciding whether a comment only repeats a name.
var fillerWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "for": true, "to": true, "in": true, "on": true, "at": true,
	"by": true, "with": true, "from": true, "and": true, "or": true, "is": true, "are": true, "be": true,
	"this": true, "that": true, "it": true, "its": true, "as": true, "get": true, "set": true, "return": true,
	"create": true, "new": true, "current": true, "value": true, "given": true, "whether": true,
}

// commentLine is one prose line of a comment group and where it starts.
type commentLine struct {
	text string
	pos  token.Pos
}

// checkComments rejects comments that repeat the code, carry background
// instead of a constraint, divide sections, or defer work without a link.
// A finding about one line is reported on that line; a finding about the
// whole group names its span, so the changed-lines filter keeps it when any
// line of the group changed.
func (c *checker) checkComments() {
	for _, file := range c.pass.Files {
		if isGenerated(file) {
			continue
		}
		declaredAt := declarationsByLine(c.pass.Fset, file)
		for _, group := range file.Comments {
			c.checkCommentGroup(group, declaredAt)
		}
	}
}

func (c *checker) checkCommentGroup(group *ast.CommentGroup, declaredAt map[int]string) {
	lines := commentLines(group)
	if len(lines) == 0 {
		return
	}
	text := joinLines(lines)
	isTask := taskMarkerPattern.MatchString(text)

	// Line-level problems are reported on every line that has one, and one kind
	// does not pre-empt another, so a new offending line is never hidden behind
	// an older one in the same group.
	lineLevel := c.reportEachMatch(lines, dividerPattern, "drop the section divider; split the file or let the structure show the grouping")
	switch {
	case isTask && !taskLinkPattern.MatchString(text):
		lineLevel = c.reportEachMatch(lines, taskMarkerPattern, "link the FLE ticket or issue that tracks this, or do it now") || lineLevel
	case !isTask && !quarantinePattern.MatchString(lines[0].text):
		lineLevel = c.reportEachMatch(lines, ticketPattern, "drop the ticket reference; a comment is self-sufficient, say why here") || lineLevel
	}
	if lineLevel {
		return
	}

	start, end := group.Pos(), group.End()-1
	if allMatch(lines, commentedCodePattern) {
		c.reportRange(start, end, codeComment, "delete commented-out code; git keeps the history")
		return
	}
	if name, ok := declaredAt[c.pass.Fset.Position(end).Line+1]; ok && restatesName(lines, name) {
		c.reportRange(start, end, codeComment, "drop the comment; it only repeats the name below it. Say why, or say nothing")
		return
	}
	if len(lines) > maxCommentLines && !licensePattern.MatchString(text) {
		c.reportRange(start, end, codeComment, "cut this comment to %d lines or fewer: keep the constraint, drop the background", maxCommentLines)
	}
}

// commentLines returns the non-empty prose lines of a group with comment
// markers stripped; tool directives such as //go:generate are not prose.
func commentLines(group *ast.CommentGroup) []commentLine {
	var lines []commentLine
	for _, comment := range group.List {
		raw := comment.Text
		offset := 0
		for i, rawLine := range strings.Split(raw, "\n") {
			text := rawLine
			if i == 0 {
				text = strings.TrimPrefix(strings.TrimPrefix(text, "//"), "/*")
			}
			text = strings.TrimSuffix(strings.TrimSpace(text), "*/")
			text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "*"))
			if text != "" && !directivePattern.MatchString(text) {
				lines = append(lines, commentLine{text: text, pos: comment.Pos() + token.Pos(offset)})
			}
			offset += len(rawLine) + 1
		}
	}
	return lines
}

func joinLines(lines []commentLine) string {
	texts := make([]string, 0, len(lines))
	for _, line := range lines {
		texts = append(texts, line.text)
	}
	return strings.Join(texts, "\n")
}

// reportEachMatch reports the problem on every line the pattern matches and
// says whether it matched any.
func (c *checker) reportEachMatch(lines []commentLine, pattern *regexp.Regexp, problem string) bool {
	matched := false
	for _, line := range lines {
		if pattern.MatchString(line.text) {
			c.report(line.pos, codeComment, "%s", problem)
			matched = true
		}
	}
	return matched
}

func allMatch(lines []commentLine, pattern *regexp.Regexp) bool {
	for _, line := range lines {
		if !pattern.MatchString(line.text) {
			return false
		}
	}
	return true
}

// declarationsByLine maps the line a declaration starts on to its name.
func declarationsByLine(fset *token.FileSet, file *ast.File) map[int]string {
	names := map[int]string{}
	record := func(pos token.Pos, ident *ast.Ident) {
		if ident != nil {
			names[fset.Position(pos).Line] = ident.Name
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			record(node.Pos(), node.Name)
		case *ast.TypeSpec:
			record(node.Pos(), node.Name)
		case *ast.ValueSpec:
			if len(node.Names) > 0 {
				record(node.Pos(), node.Names[0])
			}
		case *ast.Field:
			if len(node.Names) > 0 {
				record(node.Pos(), node.Names[0])
			}
		}
		return true
	})
	return names
}

// restatesName is true when every meaningful word of a short comment is
// already in the identifier it documents.
func restatesName(lines []commentLine, name string) bool {
	content := meaningfulWords(joinLines(lines))
	if len(content) == 0 || len(content) > 6 {
		return false
	}
	nameWords := map[string]bool{}
	for _, word := range meaningfulWords(name) {
		nameWords[word] = true
	}
	for _, word := range content {
		if !nameWords[word] {
			return false
		}
	}
	return true
}

// meaningfulWords splits camelCase, lowercases, singularises and drops filler.
func meaningfulWords(text string) []string {
	text = camelBoundaryPattern.ReplaceAllString(text, "$1 $2")
	var words []string
	for _, word := range wordPattern.FindAllString(strings.ToLower(text), -1) {
		word = singular(word)
		if !fillerWords[word] {
			words = append(words, word)
		}
	}
	return words
}

func singular(word string) string {
	if len(word) > 3 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") {
		return word[:len(word)-1]
	}
	return word
}
