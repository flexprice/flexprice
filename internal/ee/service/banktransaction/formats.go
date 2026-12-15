package banktransaction

import (
	"bytes"
	"encoding/xml"
	"strconv"
	"strings"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"golang.org/x/net/html"
)

// statementFormat is a statement file's real format, read from its content rather than its name.
type statementFormat string

const (
	statementFormatCSV  statementFormat = "CSV"
	statementFormatXLSX statementFormat = "XLSX"
	statementFormatXLS  statementFormat = "XLS"
	// statementFormatHTML is an HTML table saved with an .xls name, as many bank portals export.
	statementFormatHTML statementFormat = "HTML"
	// statementFormatXMLSS is an XML Spreadsheet 2003 file saved with an .xls name.
	statementFormatXMLSS statementFormat = "XML_SPREADSHEET"
)

var (
	ole2Magic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	zipMagic  = []byte("PK\x03\x04")
)

// format reads the file's real format from its first bytes: OLE2 is a legacy .xls (refused), a zip is .xlsx, markup is an HTML
// table or an XML spreadsheet, anything else is CSV.
func (p *statementParser) format(data []byte) statementFormat {
	switch {
	case bytes.HasPrefix(data, ole2Magic):
		return statementFormatXLS
	case bytes.HasPrefix(data, zipMagic):
		return statementFormatXLSX
	}
	head := strings.ToLower(string(data[:min(len(data), 4096)]))
	head = strings.TrimLeft(strings.TrimPrefix(head, "\xef\xbb\xbf"), " \t\r\n")
	if !strings.HasPrefix(head, "<") {
		return statementFormatCSV
	}
	switch {
	case strings.Contains(head, "urn:schemas-microsoft-com:office:spreadsheet") || strings.Contains(head, "<workbook"):
		return statementFormatXMLSS
	case strings.Contains(head, "<html") || strings.Contains(head, "<table") || strings.Contains(head, "<!doctype html"):
		return statementFormatHTML
	default:
		return statementFormatCSV
	}
}

// readHTML reads every table row of an HTML document in order, so a bank's title rows above the transactions stay
// in place for the header search and the account and currency detection.
func (p *statementParser) readHTML(data []byte) ([][]string, error) {
	root, err := html.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The file is not a readable HTML table").Mark(ierr.ErrValidation)
	}

	var records [][]string
	var walk func(n *html.Node) error
	walk = func(n *html.Node) error {
		if n.Type == html.ElementNode && n.Data == "tr" {
			var record []string
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (c.Data == "td" || c.Data == "th") {
					record = append(record, strings.Join(strings.Fields(p.htmlText(c)), " "))
				}
			}
			if len(record) > statementMaxColumns {
				return ierr.NewErrorf("row has %d columns", len(record)).
					WithHintf("A statement can have up to %d columns", statementMaxColumns).
					Mark(ierr.ErrValidation)
			}
			records = append(records, record)
			if len(records) > statementMaxRows {
				return ierr.NewErrorf("statement has more than %d rows", statementMaxRows).
					WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
					Mark(ierr.ErrValidation)
			}
			return nil
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, ierr.NewError("html has no table rows").WithHint("The file has no table").Mark(ierr.ErrValidation)
	}
	return records, nil
}

func (p *statementParser) htmlText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var text strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == "br" {
			text.WriteString(" ")
		}
		text.WriteString(p.htmlText(c))
	}
	return text.String()
}

// readXMLSpreadsheet reads the worksheets of an XML Spreadsheet 2003 file (up to statementMaxSheets) with their names;
// ss:Index places a cell after a gap.
func (p *statementParser) readXMLSpreadsheet(data []byte) ([]bankline.StatementSheet, error) {
	var doc struct {
		Worksheets []struct {
			Name string              `xml:"Name,attr"`
			Rows []xmlSpreadsheetRow `xml:"Table>Row"`
		} `xml:"Worksheet"`
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = false
	if err := decoder.Decode(&doc); err != nil {
		return nil, ierr.WithError(err).WithHint("The file is not a readable XML spreadsheet").Mark(ierr.ErrValidation)
	}
	if len(doc.Worksheets) == 0 {
		return nil, ierr.NewError("xml spreadsheet has no worksheet").WithHint("The XML spreadsheet has no worksheet").Mark(ierr.ErrValidation)
	}
	sheets := make([]bankline.StatementSheet, 0, min(len(doc.Worksheets), statementMaxSheets))
	// ss:Index can spread a few bytes of XML over many cells: the whole workbook gets one cell budget.
	cellBudget := statementMaxRows * xmlSpreadsheetCellsPerRow
	for _, worksheet := range doc.Worksheets[:min(len(doc.Worksheets), statementMaxSheets)] {
		records, err := p.xmlSpreadsheetRecords(worksheet.Rows, &cellBudget)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, bankline.StatementSheet{Name: worksheet.Name, Records: records})
	}
	return sheets, nil
}

// xmlSpreadsheetCellsPerRow is the average row width the workbook's cell budget allows.
const xmlSpreadsheetCellsPerRow = 16

// xmlSpreadsheetRow is one row of an XML Spreadsheet 2003 worksheet.
type xmlSpreadsheetRow struct {
	Cells []struct {
		Index       string `xml:"Index,attr"`
		MergeAcross string `xml:"MergeAcross,attr"`
		Data        struct {
			Type  string `xml:"Type,attr"`
			Value string `xml:",chardata"`
		} `xml:"Data"`
	} `xml:"Cell"`
}

func (p *statementParser) xmlSpreadsheetRecords(rows []xmlSpreadsheetRow, cellBudget *int) ([][]string, error) {
	if len(rows) > statementMaxRows {
		return nil, ierr.NewErrorf("worksheet has %d rows", len(rows)).
			WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
			Mark(ierr.ErrValidation)
	}

	records := make([][]string, 0, len(rows))
	for _, row := range rows {
		record, err := p.xmlSpreadsheetRecord(row)
		if err != nil {
			return nil, err
		}
		*cellBudget -= len(record)
		if *cellBudget < 0 {
			return nil, ierr.NewError("xml spreadsheet has too many cells").
				WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
				Mark(ierr.ErrValidation)
		}
		records = append(records, record)
	}
	return records, nil
}

// xmlSpreadsheetRecord reads one worksheet row as cell text, placing indexed and merged cells in their columns.
func (p *statementParser) xmlSpreadsheetRecord(row xmlSpreadsheetRow) ([]string, error) {
	var record []string
	for _, cell := range row.Cells {
		if cell.Index != "" {
			index, err := strconv.Atoi(cell.Index)
			if err != nil || index < 1 || index > statementMaxColumns {
				return nil, ierr.NewErrorf("invalid cell index %q", cell.Index).WithHint("The XML spreadsheet is damaged").Mark(ierr.ErrValidation)
			}
			for len(record) < index-1 {
				record = append(record, "")
			}
		}
		if len(record) >= statementMaxColumns {
			return nil, ierr.NewErrorf("row has more than %d columns", statementMaxColumns).
				WithHintf("A statement can have up to %d columns", statementMaxColumns).
				Mark(ierr.ErrValidation)
		}
		value := strings.TrimSpace(cell.Data.Value)
		switch cell.Data.Type {
		case "DateTime":
			if len(value) >= 10 {
				value = value[:10]
			}
		case "Number":
			value = p.normalizeNumber(value)
		}
		record = append(record, value)
		// A cell merged across columns takes them: the next cell starts after the merge.
		if merged, err := strconv.Atoi(cell.MergeAcross); err == nil && merged > 0 {
			if len(record)+merged > statementMaxColumns {
				return nil, ierr.NewErrorf("row has more than %d columns", statementMaxColumns).
					WithHintf("A statement can have up to %d columns", statementMaxColumns).
					Mark(ierr.ErrValidation)
			}
			for range merged {
				record = append(record, "")
			}
		}
	}
	return record, nil
}
