package nylas

import (
	"html"
	"regexp"
	"strings"

	xhtml "golang.org/x/net/html"
)

// blockTags end a line when converting HTML to text.
var blockTags = map[string]bool{
	"p": true, "div": true, "br": true, "tr": true, "li": true, "blockquote": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "table": true, "hr": true,
}

// HTMLToText renders an email body as plain text: tags dropped, blocks on their own lines, scripts and styles removed.
// Text without markup is returned trimmed.
func HTMLToText(body string) string {
	if !strings.Contains(body, "<") {
		return strings.TrimSpace(body)
	}

	var b strings.Builder
	z := xhtml.NewTokenizer(strings.NewReader(body))
	skip := 0
	for {
		switch z.Next() {
		case xhtml.ErrorToken:
			return collapseBlankLines(b.String())
		case xhtml.TextToken:
			if skip == 0 {
				b.WriteString(strings.ReplaceAll(string(z.Text()), "\u00a0", " "))
			}
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, _ := z.TagName()
			switch tag := string(name); {
			case tag == "script" || tag == "style" || tag == "head":
				skip++
			case blockTags[tag]:
				b.WriteString("\n")
			}
		case xhtml.EndTagToken:
			name, _ := z.TagName()
			switch tag := string(name); {
			case tag == "script" || tag == "style" || tag == "head":
				if skip > 0 {
					skip--
				}
			case blockTags[tag]:
				b.WriteString("\n")
			}
		}
	}
}

func collapseBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimRight(strings.Join(strings.Fields(line), " "), " ")
		if line == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
			}

			blank = true
			continue
		}

		blank = false
		out = append(out, line)
	}

	return strings.TrimSpace(strings.Join(out, "\n"))
}

var (
	wroteLine        = regexp.MustCompile(`(?i)^on\s.+wrote:$`)
	originalMessage  = regexp.MustCompile(`(?i)^-{2,}\s*original message\s*-{2,}$`)
	outlookFromBlock = regexp.MustCompile(`(?i)^from:\s.+`)
)

// SplitQuoted separates a reply's new text from the earlier messages it quotes: an "On ... wrote:" line,
// an Outlook "Original Message" or From:/Sent: header block, or "> " lines. Text written between "> " lines (an
// answer inline, below the line it answers) is kept in the reply; everything from a quote header on is history.
func SplitQuoted(text string) (reply, quoted string) {
	lines := strings.Split(text, "\n")
	// nextText[i] is the first non-blank line after line i; clients may put a blank line inside a quote header.
	// Filled from the end so the lookahead stays linear.
	nextText := make([]string, len(lines))
	for i, following := len(lines)-2, ""; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i+1]); t != "" {
			following = t
		}

		nextText[i] = following
	}
	var kept, history []string
	inQuote := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case i > 0 && quoteHeader(trimmed, nextText[i]):
			return joinTrimmed(kept), joinTrimmed(append(history, lines[i:]...))
		case i > 0 && strings.HasPrefix(trimmed, ">"):
			inQuote = true
			history = append(history, line)
		case inQuote && trimmed == "":
			history = append(history, line)
		default:
			inQuote = false
			kept = append(kept, line)
		}
	}
	return joinTrimmed(kept), joinTrimmed(history)
}

// quoteHeader reports a line that starts quoted history: "On ... wrote:" (possibly wrapped onto the next line), an
// Outlook "Original Message" line, or a From: line followed by Sent:.
func quoteHeader(trimmed, next string) bool {
	return wroteLine.MatchString(trimmed) ||
		(strings.HasPrefix(strings.ToLower(trimmed), "on ") && strings.HasSuffix(strings.ToLower(next), "wrote:")) ||
		originalMessage.MatchString(trimmed) ||
		(outlookFromBlock.MatchString(trimmed) && strings.HasPrefix(strings.ToLower(next), "sent:"))
}

func joinTrimmed(lines []string) string {
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// TextToHTML escapes plain text into an HTML body that keeps its line breaks.
func TextToHTML(text string) string {
	return "<div>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</div>"
}
