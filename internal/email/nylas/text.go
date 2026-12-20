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
// an Outlook "Original Message" or From:/Sent: header block, or the first run of "> " lines.
func SplitQuoted(text string) (reply, quoted string) {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Clients may put a blank line between the parts of a quote header.
		next := ""
		for _, l := range lines[i+1:] {
			if next = strings.TrimSpace(l); next != "" {
				break
			}
		}
		cut := strings.HasPrefix(trimmed, ">") ||
			wroteLine.MatchString(trimmed) ||
			// Clients wrap a long "On ... wrote:" line in two.
			(strings.HasPrefix(strings.ToLower(trimmed), "on ") && strings.HasSuffix(strings.ToLower(next), "wrote:")) ||
			originalMessage.MatchString(trimmed) ||
			(outlookFromBlock.MatchString(trimmed) && strings.HasPrefix(strings.ToLower(next), "sent:"))
		if cut && i > 0 {
			return strings.TrimSpace(strings.Join(lines[:i], "\n")), strings.TrimSpace(strings.Join(lines[i:], "\n"))
		}
	}
	return strings.TrimSpace(text), ""
}

// TextToHTML escapes plain text into an HTML body that keeps its line breaks.
func TextToHTML(text string) string {
	return "<div>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</div>"
}
