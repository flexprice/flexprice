package banktransaction

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/pbnjay/grate"
	"github.com/pbnjay/grate/commonxl"
	"github.com/pbnjay/grate/xls"
	"github.com/pbnjay/grate/xls/cfb"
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

// format reads the file's real format from its first bytes: OLE2 is a legacy .xls, a zip is .xlsx, markup is an HTML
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

// xlsMaxBytes caps a legacy .xls below the upload limit: its reader allocates by the container's own metadata.
const xlsMaxBytes = 5 << 20

// readXLS reads the worksheets of a legacy BIFF .xls (up to statementMaxSheets). Dates come back as ISO dates (the workbook's 1900 or 1904
// base applied) and numbers in plain notation. A file the library cannot read, or that panics it, is a 400.
func (p *statementParser) readXLS(data []byte) (sheets []types.StatementSheet, err error) {
	if len(data) > xlsMaxBytes {
		return nil, ierr.NewErrorf("xls is %d bytes", len(data)).
			WithHintf("A legacy XLS statement can be up to %d MB; save it as XLSX or CSV", xlsMaxBytes>>20).
			Mark(ierr.ErrValidation)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			sheets, err = nil, ierr.NewErrorf("xls reader failed: %v", recovered).WithHint("The XLS file is damaged").Mark(ierr.ErrValidation)
		}
	}()

	// The library opens files by name; the upload lives in a private temporary file only while it is read.
	file, err := os.CreateTemp("", "statement-*.xls")
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The XLS file could not be read").Mark(ierr.ErrSystem)
	}
	defer os.Remove(file.Name()) // #nosec G104 -- best-effort cleanup of our own temp file
	if _, err := file.Write(data); err != nil {
		file.Close() // #nosec G104 -- closing after a failed write
		return nil, ierr.WithError(err).WithHint("The XLS file could not be read").Mark(ierr.ErrSystem)
	}
	if err := file.Close(); err != nil {
		return nil, ierr.WithError(err).WithHint("The XLS file could not be read").Mark(ierr.ErrSystem)
	}

	book, err := xls.Open(file.Name())
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The file is not a readable XLS").Mark(ierr.ErrValidation)
	}
	// The library reads the workbook's date base but dates every cell from 1900; a 1904 workbook is shifted here.
	shift := 0
	if p.xlsDate1904(file.Name()) {
		shift = xlsDate1904Days
	}
	defer book.Close() // #nosec G104 -- read-only workbook
	names, err := book.List()
	if err != nil || len(names) == 0 {
		return nil, ierr.NewError("xls has no worksheet").WithHint("The XLS file has no worksheet").Mark(ierr.ErrValidation)
	}
	for _, name := range names[:min(len(names), statementMaxSheets)] {
		records, err := p.readXLSSheet(book, name, shift)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, types.StatementSheet{Name: name, Records: records})
	}
	return sheets, nil
}

func (p *statementParser) readXLSSheet(book grate.Source, name string, shiftDays int) ([][]string, error) {
	collection, err := book.Get(name)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The XLS worksheet could not be read").Mark(ierr.ErrValidation)
	}
	sheet, ok := collection.(*commonxl.Sheet)
	if !ok {
		return nil, ierr.NewError("unexpected xls worksheet").WithHint("The XLS worksheet could not be read").Mark(ierr.ErrValidation)
	}
	if sheet.NumRows > statementMaxRows || sheet.NumCols > statementMaxColumns {
		return nil, ierr.NewErrorf("worksheet is %d rows by %d columns", sheet.NumRows, sheet.NumCols).
			WithHintf("A statement can have up to %d rows and %d columns", statementMaxRows, statementMaxColumns).
			Mark(ierr.ErrValidation)
	}

	var records [][]string
	for sheet.Next() {
		if len(records) >= statementMaxRows {
			return nil, ierr.NewErrorf("worksheet has more than %d rows", statementMaxRows).
				WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
				Mark(ierr.ErrValidation)
		}
		cells := sheet.Raw()
		if len(cells) > statementMaxColumns {
			return nil, ierr.NewErrorf("row has %d columns", len(cells)).
				WithHintf("A statement can have up to %d columns", statementMaxColumns).
				Mark(ierr.ErrValidation)
		}
		record := make([]string, len(cells))
		for i, cell := range cells {
			record[i] = p.xlsCellText(cell, shiftDays)
		}
		records = append(records, record)
	}
	return records, sheet.Err()
}

func (p *statementParser) xlsCellText(cell commonxl.Cell, shiftDays int) string {
	switch value := cell.Value().(type) {
	case nil:
		return ""
	case time.Time:
		return value.AddDate(0, 0, shiftDays).Format("2006-01-02")
	case float64:
		return p.normalizeNumber(strconv.FormatFloat(value, 'f', -1, 64))
	case int64:
		return strconv.FormatInt(value, 10)
	case string:
		return value
	default:
		return fmt.Sprint(value)
	}
}

// xlsDate1904Days is how many days the 1904 date base is ahead of the 1900 one.
const xlsDate1904Days = 1462

// xlsDate1904 reports a workbook whose DATEMODE record says its dates count from 1904 (old Mac Excel files).
func (p *statementParser) xlsDate1904(fileName string) bool {
	doc, err := cfb.Open(fileName)
	if err != nil {
		return false
	}
	stream, err := doc.Open("Workbook")
	if err != nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(stream, paymentImportMaxBytes))
	if err != nil {
		return false
	}
	// Records of the workbook globals, up to their EOF: type, length, data.
	for pos := 0; pos+4 <= len(raw); {
		kind, size := binary.LittleEndian.Uint16(raw[pos:]), int(binary.LittleEndian.Uint16(raw[pos+2:]))
		data := raw[pos+4 : min(len(raw), pos+4+size)]
		switch {
		case kind == 0x0022 && len(data) >= 2:
			return binary.LittleEndian.Uint16(data) == 1
		case kind == 0x000A:
			return false
		}
		pos += 4 + size
	}
	return false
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
func (p *statementParser) readXMLSpreadsheet(data []byte) ([]types.StatementSheet, error) {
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
	sheets := make([]types.StatementSheet, 0, min(len(doc.Worksheets), statementMaxSheets))
	for _, worksheet := range doc.Worksheets[:min(len(doc.Worksheets), statementMaxSheets)] {
		records, err := p.xmlSpreadsheetRecords(worksheet.Rows)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, types.StatementSheet{Name: worksheet.Name, Records: records})
	}
	return sheets, nil
}

// xmlSpreadsheetRow is one row of an XML Spreadsheet 2003 worksheet.
type xmlSpreadsheetRow struct {
	Cells []struct {
		Index string `xml:"Index,attr"`
		Data  struct {
			Type  string `xml:"Type,attr"`
			Value string `xml:",chardata"`
		} `xml:"Data"`
	} `xml:"Cell"`
}

func (p *statementParser) xmlSpreadsheetRecords(rows []xmlSpreadsheetRow) ([][]string, error) {
	if len(rows) > statementMaxRows {
		return nil, ierr.NewErrorf("worksheet has %d rows", len(rows)).
			WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
			Mark(ierr.ErrValidation)
	}

	records := make([][]string, 0, len(rows))
	for _, row := range rows {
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
		}
		records = append(records, record)
	}
	return records, nil
}
