package replytriage

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// QuoteSpan locates a quote in the reply body: rune offsets for the server, UTF-16 offsets for the console.
// Every offset is -1 when the quote is not in the body.
type QuoteSpan struct {
	Text       string
	Start, End int
	// StartUTF16 and EndUTF16 count UTF-16 code units, as JavaScript string indexes do.
	StartUTF16, EndUTF16 int
}

var noQuote = QuoteSpan{Start: -1, End: -1, StartUTF16: -1, EndUTF16: -1}

// VerifyQuote finds quote in body: verbatim first, then ignoring case and runs of whitespace. A quote found neither
// way was not in the reply, so nothing is highlighted and the text is dropped.
func VerifyQuote(body, quote string) QuoteSpan {
	quote = strings.TrimSpace(quote)
	if quote == "" {
		return noQuote
	}
	runes := []rune(body)
	if i := strings.Index(body, quote); i >= 0 {
		start := utf8.RuneCountInString(body[:i])
		return span(runes, start, start+utf8.RuneCountInString(quote))
	}
	normBody, index := normalize(runes)
	normQuote, _ := normalize([]rune(quote))
	i := strings.Index(string(normBody), string(normQuote))
	if i < 0 || len(normQuote) == 0 {
		return noQuote
	}
	at := utf8.RuneCountInString(string(normBody)[:i])
	return span(runes, index[at], index[at+len(normQuote)-1]+1)
}

func span(runes []rune, start, end int) QuoteSpan {
	return QuoteSpan{
		Text: string(runes[start:end]), Start: start, End: end,
		StartUTF16: utf16Len(runes[:start]), EndUTF16: utf16Len(runes[:end]),
	}
}

// normalize lower-cases runes and collapses each whitespace run to one space, trimming both ends. index maps each
// rune of the result to the rune of the input it came from.
func normalize(runes []rune) ([]rune, []int) {
	out, index := make([]rune, 0, len(runes)), make([]int, 0, len(runes))
	space := false
	for i, r := range runes {
		if unicode.IsSpace(r) {
			space = len(out) > 0
			continue
		}
		if space {
			out, index = append(out, ' '), append(index, i-1)
			space = false
		}
		out, index = append(out, unicode.ToLower(r)), append(index, i)
	}
	return out, index
}

func utf16Len(runes []rune) int {
	n := 0
	for _, r := range runes {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}
