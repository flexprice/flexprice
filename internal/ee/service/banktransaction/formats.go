package banktransaction

import (
	"bytes"
	"strings"
)

// statementFormat is a statement file's real format, read from its content rather than its name.
type statementFormat string

const (
	statementFormatCSV  statementFormat = "csv"
	statementFormatXLSX statementFormat = "xlsx"
	statementFormatXLS  statementFormat = "xls"
	// statementFormatMarkup is an HTML table or an XML spreadsheet, usually saved with an .xls name.
	statementFormatMarkup statementFormat = "markup"
)

var (
	ole2Magic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	zipMagic  = []byte("PK\x03\x04")
)

// format reads the file's real format from its first bytes: a zip is .xlsx, OLE2 is a legacy .xls, markup is an
// HTML table or an XML spreadsheet, anything else is CSV. Only CSV and .xlsx are read; the console converts the rest.
func (p *statementParser) format(data []byte) statementFormat {
	head := strings.TrimLeft(strings.TrimPrefix(string(data[:min(len(data), 4096)]), "\xef\xbb\xbf"), " \t\r\n")
	switch {
	case bytes.HasPrefix(data, zipMagic):
		return statementFormatXLSX
	case bytes.HasPrefix(data, ole2Magic):
		return statementFormatXLS
	case strings.HasPrefix(head, "<"):
		return statementFormatMarkup
	default:
		return statementFormatCSV
	}
}
