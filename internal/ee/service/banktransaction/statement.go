package banktransaction

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"
)

// statementParser reads bank statement files (CSV or XLSX), detects their columns and turns rows into credits.
type statementParser struct {
	// invoiceReferences matches invoice numbers in a narration so they never end up in the payer's name.
	invoiceReferences *regexp.Regexp
}

// withInvoicePrefixes returns a parser that strips invoice numbers from payer names: ones starting with a prefix
// ("MOCK-CH-37-2"), and ones written from a later letter run that precedes digits in invoice numbers ("CH-37-2").
func (p *statementParser) withInvoicePrefixes(prefixes, fragments []string) *statementParser {
	leading, inner := p.quoteRuns(prefixes), p.quoteRuns(fragments)
	var patterns []string
	if len(leading) > 0 {
		// A prefix then short codes up to a number ("MOCK ND 20", "INV202611"), or a prefix joined to a code ("MOCK-FX-Z-INR_OD").
		patterns = append(patterns, `\b(?:`+strings.Join(leading, "|")+`)(?:[-_/ ]?(?:[A-Z]{1,4}[-_/ ]?)*\d[A-Z0-9_/-]*|[-_/][A-Z0-9_/-]+)`)
	}
	if len(inner) > 0 {
		// A later letter run is only an invoice number when digits follow it ("CH-37-2", "CH 37 2").
		patterns = append(patterns, `\b(?:`+strings.Join(inner, "|")+`)[-_/ ]?\d[0-9]*(?:[-_/ ]\d+)*\b`)
	}
	if len(patterns) == 0 {
		return &statementParser{}
	}
	return &statementParser{invoiceReferences: regexp.MustCompile(`(?i)` + strings.Join(patterns, "|"))}
}

// quoteRuns upper-cases, dedupes and quotes letter runs of two or more letters, longest first.
func (p *statementParser) quoteRuns(runs []string) []string {
	var quoted []string
	for _, run := range runs {
		run = strings.ToUpper(strings.TrimSpace(run))
		if len(run) >= 2 {
			quoted = append(quoted, regexp.QuoteMeta(run))
		}
	}
	quoted = lo.Uniq(quoted)
	sort.Slice(quoted, func(i, j int) bool { return len(quoted[i]) > len(quoted[j]) })
	return quoted
}

// statementTable is a file's header row and its data rows as text, and the rows above the header (a bank's title
// block, where the account and currency are often written).
type statementTable struct {
	headers   []string
	rows      [][]string
	preamble  [][]string
	format    statementFormat
	sheet     string
	headerRow int
	// topRows are the sheet's first non-blank rows from its first row, header included, for choosing the header.
	topRows []bankline.RawRow
}

const (
	// statementMaxRows and statementMaxColumns bound what one statement may hold.
	statementMaxRows    = 50000
	statementMaxColumns = 256
	// statementHeaderScanRows is how many leading rows are searched for the header row.
	statementHeaderScanRows = 60
	// statementTopRows and statementTopCellChars bound the rows shown for choosing the header row: every row detection
	// may pick is one the person can pick too.
	statementTopRows      = statementHeaderScanRows
	statementTopCellChars = 200
	// statementErrUnreadableDate is the error of a row whose date does not read in the chosen order.
	statementErrUnreadableDate = "unreadable date"
	// statementNarrationHeaderWeight favours a candidate header row with a narration column over a summary row.
	statementNarrationHeaderWeight = 3
	// statementMaxSheets bounds how many sheets of a workbook are read.
	statementMaxSheets = 10
	// bankLinePayerNameMax and bankLinePayerAccountMax are the payer columns' sizes on bank_transactions.
	bankLinePayerNameMax    = 255
	bankLinePayerAccountMax = 100
)

var (
	// statementColumnHints lists header words per field, most specific first. A header matches a hint when the hint's
	// words appear in it as whole words, ignoring case and punctuation: "Withdrawal Amt." matches "withdrawal amt".
	statementColumnHints = []struct {
		column types.StatementColumn
		hints  []string
	}{
		{types.StatementColumnTxnID, []string{"transaction id", "txn id", "tran id", "fitid", "bank reference"}},
		{types.StatementColumnDate, []string{"value date", "value dt", "txn date", "tran date", "transaction date", "date of transaction", "posting date", "post date", "booking date", "date"}},
		{types.StatementColumnDrCr, []string{"dr cr", "cr dr", "dr cr indicator", "debit credit", "credit debit"}},
		{types.StatementColumnCredit, []string{"deposit amt", "deposit amount", "deposit cr", "credit amount", "credit amt", "cr amount", "deposits", "deposit", "credit", "money in", "paid in"}},
		{types.StatementColumnDebit, []string{"withdrawal amt", "withdrawal amount", "withdrawal dr", "debit amount", "debit amt", "dr amount", "withdrawals", "withdrawal", "debit", "money out", "paid out"}},
		{types.StatementColumnBalance, []string{"closing balance", "running balance", "available balance", "balance amt", "balance"}},
		{types.StatementColumnReference, []string{"chq ref no", "ref no cheque no", "cheque no ref no", "chq no", "cheque no", "cheque number", "ref no", "reference no", "reference number", "utr no", "utr", "reference", "ref"}},
		{types.StatementColumnNarration, []string{"narration", "particulars", "transaction remarks", "transaction details", "description", "remarks", "details", "memo"}},
		{types.StatementColumnPayerAccount, []string{"payer account", "remitter account", "sender account", "counterparty account", "beneficiary account", "from account"}},
		{types.StatementColumnAccount, []string{"account number", "account no", "a c no", "acct no"}},
		{types.StatementColumnPayer, []string{"payer", "counterparty", "remitter", "beneficiary"}},
		{types.StatementColumnCurrency, []string{"currency", "ccy"}},
		{types.StatementColumnAmount, []string{"transaction amount", "txn amount", "amount"}},
	}

	// statementDateLayouts are the layouts whose day and month cannot be confused.
	statementDateLayouts = []string{
		"2006-01-02", "2006/01/02", "2006.01.02", "02-Jan-2006", "02-Jan-06", "2 Jan 2006", "02 Jan 2006", "Jan 2, 2006",
		"2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05",
	}
	statementDayFirstLayouts   = []string{"02/01/2006", "2/1/2006", "02-01-2006", "2-1-2006", "02.01.2006", "2.1.2006", "02/01/06"}
	statementMonthFirstLayouts = []string{"01/02/2006", "1/2/2006", "01-02-2006", "1-2-2006", "01.02.2006", "01/02/06"}

	// numericDatePattern is a date written as three numbers whose first two could be day or month.
	numericDatePattern = regexp.MustCompile(`^(\d{1,2})[/.-](\d{1,2})[/.-](\d{2}|\d{4})$`)

	// narrationRailWords open a bank narration (payment rail, direction, channel) and are never part of the payer.
	narrationRailWords = map[string]bool{
		"NEFT": true, "RTGS": true, "IMPS": true, "UPI": true, "ACH": true, "WIRE": true, "IN": true, "CR": true, "CREDIT": true,
		"TRF": true, "TRANSFER": true, "FROM": true, "BY": true, "CHEQUE": true, "CHQ": true, "DEP": true, "DEPOSIT": true,
		"INWARD": true, "REMITTANCE": true, "SWIFT": true, "FT": true, "BACS": true, "SEPA": true, "FPS": true,
	}
	// narrationStopWords end the payer's name in a narration.
	narrationStopWords = map[string]bool{
		"PAYMENT": true, "PAYMENTS": true, "REF": true, "INV": true, "INVOICE": true, "INVOICES": true, "PART": true,
		"PARTIAL": true, "FOR": true, "AGAINST": true, "TOWARDS": true, "BILL": true, "BILLS": true,
	}
)

// statementMaxAmount is the first amount bank_transactions.amount (numeric(20,8)) cannot hold.
var statementMaxAmount = decimal.New(1, 12)

// amountExponentPattern is a number written with an exponent, which no bank statement uses.
var amountExponentPattern = regexp.MustCompile(`\d\s*E\s*[+-]?\d`)

// statementWorkbook is every sheet of an uploaded file as raw cell text (a CSV or HTML file has one unnamed sheet).
type statementWorkbook struct {
	format statementFormat
	sheets []bankline.StatementSheet
}

// workbook parses a statement whatever its name says: CSV, XLSX, or an HTML table or XML spreadsheet saved as .xls.
// A legacy binary .xls (Excel 97-2003) is refused; the console converts it to .xlsx in the browser before upload.
func (p *statementParser) workbook(data []byte) (*statementWorkbook, error) {
	book := &statementWorkbook{format: p.format(data)}
	var err error
	switch book.format {
	case statementFormatXLSX:
		book.sheets, err = p.readXLSX(data)
	case statementFormatXLS:
		return nil, ierr.NewError("legacy Excel files are not supported").
			WithHint("This is an old Excel (.xls) file. Open it in Excel, save it as .xlsx or CSV, and upload that.").
			Mark(ierr.ErrValidation)
	case statementFormatXMLSS:
		book.sheets, err = p.readXMLSpreadsheet(data)
	default:
		var records [][]string
		switch book.format {
		case statementFormatHTML:
			records, err = p.readHTML(data)
		default:
			records, err = p.readCSV(data)
		}
		book.sheets = []bankline.StatementSheet{{Records: records}}
	}
	if err != nil {
		return nil, err
	}
	for _, sheet := range book.sheets {
		if len(sheet.Records) > statementMaxRows {
			return nil, ierr.NewErrorf("statement has %d rows", len(sheet.Records)).
				WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
				Mark(ierr.ErrValidation)
		}
	}
	if lo.EveryBy(book.sheets, func(sheet bankline.StatementSheet) bool { return p.firstNonBlank(sheet.Records) < 0 }) {
		return nil, ierr.NewError("statement has no rows").WithHint("The file has no rows").Mark(ierr.ErrValidation)
	}
	return book, nil
}

// statementTableChoice picks the sheet and header row; empty values mean detect them.
type statementTableChoice struct {
	sheet     string
	headerRow *int
}

// table cuts a sheet into preamble, header and data rows. Without a choice it takes the first sheet whose leading
// rows hold a header naming a date and an amount (else the first sheet with rows), and that header row (else the
// first non-blank row).
func (p *statementParser) table(sheets []bankline.StatementSheet, format statementFormat, choice statementTableChoice) (*statementTable, error) {
	sheetIndex, header := -1, -1
	if choice.sheet != "" {
		_, sheetIndex, _ = lo.FindIndexOf(sheets, func(s bankline.StatementSheet) bool { return s.Name == choice.sheet })
		if sheetIndex < 0 {
			return nil, ierr.NewErrorf("sheet %q is not in the file", choice.sheet).WithHint("Choose one of the file's sheets").Mark(ierr.ErrValidation)
		}
	} else {
		for i, sheet := range sheets {
			if found, ok := p.headerRow(sheet.Records); ok {
				sheetIndex, header = i, found
				break
			}
		}
		if sheetIndex < 0 {
			_, sheetIndex, _ = lo.FindIndexOf(sheets, func(s bankline.StatementSheet) bool { return p.firstNonBlank(s.Records) >= 0 })
		}
	}
	records := sheets[sheetIndex].Records

	switch {
	case choice.headerRow != nil:
		header = *choice.headerRow
		if header < 0 || header >= len(records) || p.isBlank(records[header]) {
			return nil, ierr.NewErrorf("row %d is not a header row", header).WithHint("Choose a non-empty row of the sheet as the header").Mark(ierr.ErrValidation)
		}
	case header < 0:
		if found, ok := p.headerRow(records); ok {
			header = found
		} else {
			header = p.firstNonBlank(records)
		}
	}
	if header < 0 {
		return nil, ierr.NewError("sheet has no rows").WithHint("The sheet is empty").Mark(ierr.ErrValidation)
	}

	table := &statementTable{headers: p.trimAll(records[header]), format: format, sheet: sheets[sheetIndex].Name, headerRow: header,
		topRows: p.topRows(records)}
	if len(table.headers) > statementMaxColumns {
		return nil, ierr.NewErrorf("statement has %d columns", len(table.headers)).
			WithHintf("A statement can have up to %d columns", statementMaxColumns).
			Mark(ierr.ErrValidation)
	}
	for _, row := range records[:header] {
		if !p.isBlank(row) {
			table.preamble = append(table.preamble, p.trimAll(row))
		}
	}
	for _, row := range records[header+1:] {
		if !p.isBlank(row) {
			table.rows = append(table.rows, p.trimAll(row))
		}
	}
	return table, nil
}

// topRows are the first non-blank records of a sheet with their positions, trimmed and bounded.
func (p *statementParser) topRows(records [][]string) []bankline.RawRow {
	rows := []bankline.RawRow{}
	for i, record := range records {
		if len(rows) == statementTopRows {
			break
		}
		if p.isBlank(record) {
			continue
		}
		cells := p.trimAll(record[:min(len(record), statementMaxColumns)])
		for j, cell := range cells {
			if runes := []rune(cell); len(runes) > statementTopCellChars {
				cells[j] = string(runes[:statementTopCellChars])
			}
		}
		rows = append(rows, bankline.RawRow{Index: i, Cells: cells})
	}
	return rows
}

// read parses a file and cuts its detected table; tests and simple callers use it.
func (p *statementParser) read(_ string, data []byte) (*statementTable, error) {
	book, err := p.workbook(data)
	if err != nil {
		return nil, err
	}
	return p.table(book.sheets, book.format, statementTableChoice{})
}

// headerRow is the leading row that names a date and an amount column and maps the most columns; the first such
// row wins a tie. A summary row above the table ("Statement Date | Total Amount") names fewer columns and loses.
func (p *statementParser) headerRow(records [][]string) (int, bool) {
	best, bestScore, scanned := -1, 0, 0
	for i, record := range records {
		if p.isBlank(record) {
			continue
		}
		if score := p.headerScore(p.trimAll(record)); score > bestScore {
			best, bestScore = i, score
		}
		scanned++
		if scanned >= statementHeaderScanRows {
			break
		}
	}
	return best, best >= 0
}

// headerScore is how many columns a candidate header row maps, or 0 when it names no date or no amount column.
func (p *statementParser) headerScore(headers []string) int {
	mapping := p.detect(headers)
	hasAmount := mapping[types.StatementColumnCredit] != "" || mapping[types.StatementColumnAmount] != ""
	if mapping[types.StatementColumnDate] == "" || !hasAmount {
		return 0
	}
	// A transaction table describes each row; a summary row does not.
	if mapping[types.StatementColumnNarration] != "" {
		return len(mapping) + statementNarrationHeaderWeight
	}
	return len(mapping)
}

func (p *statementParser) firstNonBlank(records [][]string) int {
	for i, record := range records {
		if !p.isBlank(record) {
			return i
		}
	}
	return -1
}

func (p *statementParser) readCSV(data []byte) ([][]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	reader := csv.NewReader(bytes.NewReader(data))
	reader.Comma = p.delimiter(data)
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true

	var records [][]string
	for {
		record, err := reader.Read()
		if err == io.EOF {
			return records, nil
		}
		if err != nil {
			return nil, ierr.WithError(err).WithHint("The file is not a readable CSV").Mark(ierr.ErrValidation)
		}
		if len(record) > statementMaxColumns {
			return nil, ierr.NewErrorf("row has %d columns", len(record)).
				WithHintf("A statement can have up to %d columns", statementMaxColumns).
				Mark(ierr.ErrValidation)
		}
		records = append(records, record)
		if len(records) > statementMaxRows {
			return records, nil
		}
	}
}

// delimiter picks the separator used most on the leading lines, outside quoted fields: comma, semicolon or tab.
func (p *statementParser) delimiter(data []byte) rune {
	counts := map[rune]int{}
	quoted, lines := false, 0
	for _, r := range string(data[:min(len(data), 8192)]) {
		switch {
		case r == '"':
			quoted = !quoted
		case quoted:
		case r == '\n':
			lines++
		case r == ',' || r == ';' || r == '\t':
			counts[r]++
		}
		if lines > statementHeaderScanRows {
			break
		}
	}
	best := ','
	for _, candidate := range []rune{';', '\t'} {
		if counts[candidate] > counts[best] {
			best = candidate
		}
	}
	return best
}

// readXLSX reads the worksheets of an XLSX file (up to statementMaxSheets) in tab order with their tab names. All of
// its parts together may unpack to xlsxMaxUnpackedBytes. Date-formatted cells become ISO dates (1900 or 1904 base) and
// number cells are written plainly.
func (p *statementParser) readXLSX(data []byte) ([]bankline.StatementSheet, error) {
	book, err := excelize.OpenReader(bytes.NewReader(data), excelize.Options{UnzipSizeLimit: xlsxMaxUnpackedBytes, UnzipXMLSizeLimit: xlsxMaxUnpackedBytes})
	if err != nil {
		if strings.Contains(err.Error(), "unzip size exceeds") {
			return nil, ierr.WithError(err).WithHintf("The XLSX file unpacks to more than %d MB; split the statement", xlsxMaxUnpackedBytes>>20).Mark(ierr.ErrValidation)
		}
		return nil, ierr.WithError(err).WithHint("The file is not a readable XLSX").Mark(ierr.ErrValidation)
	}
	defer book.Close() // #nosec G104 -- read-only workbook

	names := book.GetSheetList()
	if len(names) == 0 {
		return nil, ierr.NewError("xlsx has no worksheet").WithHint("The XLSX file has no worksheet").Mark(ierr.ErrValidation)
	}
	props, err := book.GetWorkbookProps()
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The XLSX file is damaged").Mark(ierr.ErrValidation)
	}
	cells := &xlsxCells{book: book, date1904: lo.FromPtr(props.Date1904), dateStyles: map[int]bool{}}
	result := make([]bankline.StatementSheet, 0, min(len(names), statementMaxSheets))
	for _, name := range names[:min(len(names), statementMaxSheets)] {
		records, err := p.readSheet(cells, name)
		if err != nil {
			return nil, err
		}
		result = append(result, bankline.StatementSheet{Name: name, Records: records})
	}
	return result, nil
}

const (
	// xlsxMaxUnpackedBytes bounds what all the parts of one XLSX may unpack to together.
	xlsxMaxUnpackedBytes = 64 << 20
	// xlsxMaxExponent and xlsxMaxDigits bound a number cell that is written out in full.
	xlsxMaxExponent = 30
	xlsxMaxDigits   = 40
)

// xlsxCells turns a workbook's raw cell values into text: date-formatted numbers by its date base, by cell style.
type xlsxCells struct {
	book       *excelize.File
	date1904   bool
	dateStyles map[int]bool
}

// readSheet reads a worksheet's rows as raw text, refusing more rows or columns than a statement may have.
func (p *statementParser) readSheet(cells *xlsxCells, name string) ([][]string, error) {
	rows, err := cells.book.Rows(name)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The XLSX worksheet could not be read").Mark(ierr.ErrValidation)
	}
	defer rows.Close() // #nosec G104 -- read-only rows

	var records [][]string
	for rows.Next() {
		if len(records) >= statementMaxRows {
			return nil, ierr.NewErrorf("worksheet has more than %d rows", statementMaxRows).
				WithHintf("A statement can have up to %d rows; split the file", statementMaxRows).
				Mark(ierr.ErrValidation)
		}
		record, err := rows.Columns(excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, ierr.WithError(err).WithHint("The XLSX file is damaged").Mark(ierr.ErrValidation)
		}
		if len(record) > statementMaxColumns {
			return nil, ierr.NewErrorf("row has %d columns", len(record)).
				WithHintf("A statement can have up to %d columns", statementMaxColumns).
				Mark(ierr.ErrValidation)
		}
		for col, value := range record {
			ref, err := excelize.CoordinatesToCellName(col+1, len(records)+1)
			if err != nil {
				return nil, ierr.WithError(err).WithHint("The XLSX file is damaged").Mark(ierr.ErrValidation)
			}
			if record[col], err = p.cellText(cells, name, ref, value); err != nil {
				return nil, err
			}
		}
		records = append(records, record)
	}
	if err := rows.Error(); err != nil {
		return nil, ierr.WithError(err).WithHint("The XLSX file is damaged").Mark(ierr.ErrValidation)
	}
	return records, nil
}

// cellText is a cell's text: a number cell written plainly, or as an ISO date when its style shows a date; text as is.
func (p *statementParser) cellText(cells *xlsxCells, sheet, ref, value string) (string, error) {
	if value == "" {
		return value, nil
	}
	kind, err := cells.book.GetCellType(sheet, ref)
	if err != nil {
		return "", ierr.WithError(err).WithHint("The XLSX file is damaged").Mark(ierr.ErrValidation)
	}
	if kind != excelize.CellTypeNumber && kind != excelize.CellTypeUnset {
		return value, nil
	}
	style, err := cells.book.GetCellStyle(sheet, ref)
	if err != nil {
		return "", ierr.WithError(err).WithHint("The XLSX file is damaged").Mark(ierr.ErrValidation)
	}
	isDate := p.isDateStyle(cells, style)
	serial, parseErr := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if !isDate || parseErr != nil || serial < 0 || serial > 2958465 {
		return p.normalizeNumber(value), nil
	}
	epoch := lo.Ternary(cells.date1904, time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC))
	return epoch.AddDate(0, 0, int(serial)).Format("2006-01-02"), nil
}

// isDateStyle reports a cell style whose number format shows a date, remembering each style's answer. A style the
// workbook does not define (no styles part) shows no date.
func (p *statementParser) isDateStyle(cells *xlsxCells, index int) bool {
	if isDate, ok := cells.dateStyles[index]; ok {
		return isDate
	}
	isDate := false
	if style, err := cells.book.GetStyle(index); err == nil {
		isDate = lo.Ternary(style.CustomNumFmt != nil, p.isDateFormat(lo.FromPtr(style.CustomNumFmt)), p.isBuiltInDateFormat(style.NumFmt))
	}
	cells.dateStyles[index] = isDate
	return isDate
}

// isBuiltInDateFormat reports the built-in number formats that show a date (ECMA-376 18.8.30, with the East Asian ids).
func (p *statementParser) isBuiltInDateFormat(id int) bool {
	return id >= 14 && id <= 17 || id == 22 || id >= 27 && id <= 36 || id >= 50 && id <= 58
}

// isDateFormat reports a custom number format that shows a day or a year, ignoring quoted text and [colour] blocks.
func (p *statementParser) isDateFormat(code string) bool {
	var plain strings.Builder
	quoted, bracketed := false, false
	for _, r := range code {
		switch {
		case r == '"':
			quoted = !quoted
		case !quoted && r == '[':
			bracketed = true
		case !quoted && r == ']':
			bracketed = false
		case !quoted && !bracketed:
			plain.WriteRune(r)
		}
	}
	return strings.ContainsAny(strings.ToLower(plain.String()), "dy")
}

// normalizeNumber writes a spreadsheet number plainly: "1.2345E4" → "12345", "0.30000000000000004" → "0.3". A
// fraction of exactly three digits gets a fourth zero ("1.234" → "1.2340"), so it never reads as a thousands group.
// A value that is not a number, or too large or too precise to write out, is "#NUM!", as spreadsheets show it.
func (p *statementParser) normalizeNumber(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	number, err := decimal.NewFromString(strings.TrimSpace(value))
	if err != nil {
		return "#NUM!"
	}
	if exponent := number.Exponent(); exponent > xlsxMaxExponent || exponent < -xlsxMaxExponent || number.NumDigits() > xlsxMaxDigits {
		return "#NUM!"
	}
	text := number.Round(9).String()
	if i := strings.IndexByte(text, '.'); i >= 0 && len(text)-i-1 == 3 {
		text += "0"
	}
	return text
}

// detect maps headers to fields by the words they contain; each header maps to at most one field.
func (p *statementParser) detect(headers []string) types.StatementMapping {
	mapping := types.StatementMapping{}
	used := map[int]bool{}
	for _, entry := range statementColumnHints {
		for _, hint := range entry.hints {
			idx := p.findHeader(headers, hint, used)
			if idx >= 0 {
				mapping[entry.column] = headers[idx]
				used[idx] = true
				break
			}
		}
	}
	if mapping[types.StatementColumnPayer] == "" {
		if idx := p.plainNameHeader(headers, used); idx >= 0 {
			mapping[types.StatementColumnPayer] = headers[idx]
		}
	}
	// A signed amount column is only needed without credit and debit columns.
	if mapping[types.StatementColumnCredit] != "" {
		delete(mapping, types.StatementColumnAmount)
	}
	return mapping
}

// notPayerNameWords mark a "... Name" header that names the statement's own account or bank, never the payer.
var notPayerNameWords = map[string]bool{"account": true, "acct": true, "a": true, "c": true, "bank": true, "branch": true, "holder": true, "customer": true, "file": true}

// plainNameHeader is a free header saying "name" (as in "Name" or "Party Name"), the payer's column only when no payer
// hint matched; "Account Name" and "Bank Name" are the statement's own.
func (p *statementParser) plainNameHeader(headers []string, used map[int]bool) int {
	for i, header := range headers {
		words := strings.Fields(p.headerWords(header))
		if used[i] || !lo.Contains(words, "name") || lo.SomeBy(words, func(w string) bool { return notPayerNameWords[w] }) {
			continue
		}
		return i
	}
	return -1
}

// drCrTypeHeaders are "type" columns that are a Dr/Cr indicator only when their values say so.
var drCrTypeHeaders = []string{"txn type", "transaction type", "tran type", "type"}

// drCrValues are the cell values of a Dr/Cr indicator column.
var drCrValues = map[string]bool{"CR": true, "DR": true, "C": true, "D": true, "CREDIT": true, "DEBIT": true}

// detectColumns maps headers like detect, then takes a "Type" column as the Dr/Cr indicator of a signed amount column
// when most of its values are CR/DR or C/D, so an ordinary "Type" column (NEFT, UPI, ...) is not misread.
func (p *statementParser) detectColumns(table *statementTable) types.StatementMapping {
	mapping := p.detect(table.headers)
	if mapping[types.StatementColumnDrCr] != "" || mapping[types.StatementColumnAmount] == "" {
		return mapping
	}
	mapped := lo.SliceToMap(lo.Values(mapping), func(h string) (string, bool) { return h, true })
	for _, hint := range drCrTypeHeaders {
		for i, header := range table.headers {
			if mapped[header] || p.headerWords(header) != hint {
				continue
			}
			if p.mostlyDrCr(table.rows, i) {
				mapping[types.StatementColumnDrCr] = header
				return mapping
			}
		}
	}
	return mapping
}

// mostlyDrCr reports a column whose non-empty values in the leading rows are at least 80% CR/DR or C/D.
func (p *statementParser) mostlyDrCr(rows [][]string, column int) bool {
	seen, matching := 0, 0
	for _, row := range rows[:min(len(rows), 100)] {
		if column >= len(row) {
			continue
		}
		value := strings.ToUpper(strings.Trim(row[column], ". "))
		if value == "" {
			continue
		}
		seen++
		if drCrValues[value] {
			matching++
		}
	}
	return seen > 0 && matching*5 >= seen*4
}

func (p *statementParser) findHeader(headers []string, hint string, used map[int]bool) int {
	for i, header := range headers {
		if !used[i] && strings.Contains(" "+p.headerWords(header)+" ", " "+hint+" ") {
			return i
		}
	}
	return -1
}

// headerWords lower-cases a header and turns punctuation into spaces: "Chq./Ref.No." → "chq ref no".
func (p *statementParser) headerWords(header string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(header), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}), " ")
}

// headerSignature identifies a header layout, so a saved mapping is only reused for the same columns.
func (p *statementParser) headerSignature(headers []string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.Join(headers, "|"))))
	return hex.EncodeToString(sum[:])
}

// validate checks a mapping names a date, a narration and either a credit or a signed amount column, all present.
// bindMapping points a saved mapping at this file's header names, which may differ in case; nil when one is missing.
func (p *statementParser) bindMapping(saved types.StatementMapping, headers []string) types.StatementMapping {
	bound := types.StatementMapping{}
	for column, header := range saved {
		current, ok := lo.Find(headers, func(h string) bool { return strings.EqualFold(strings.TrimSpace(h), strings.TrimSpace(header)) })
		if !ok {
			return nil
		}
		bound[column] = current
	}
	return bound
}

func (p *statementParser) validate(headers []string, mapping types.StatementMapping) error {
	if err := p.checkHeaders(headers, mapping); err != nil {
		return err
	}
	if missing := mapping.MissingColumns(); len(missing) > 0 {
		return ierr.NewErrorf("mapping is missing %v", missing).
			WithHint("Map the date, narration and credit (or signed amount) columns before importing").
			WithReportableDetails(map[string]any{"missing_columns": missing}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// checkHeaders checks every mapped header is a header of the file.
func (p *statementParser) checkHeaders(headers []string, mapping types.StatementMapping) error {
	present := map[string]bool{}
	for _, h := range headers {
		present[h] = true
	}
	for column, header := range mapping {
		if header != "" && !present[header] {
			return ierr.NewErrorf("column %q is not in the file", header).
				WithHintf("The %s column %q is not a header of this file", column, header).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// statementColumns reads one row's cells by field.
type statementColumns struct {
	index map[types.StatementColumn]int
}

func (p *statementParser) columns(table *statementTable, mapping types.StatementMapping) statementColumns {
	index := map[types.StatementColumn]int{}
	for column, header := range mapping {
		// The first column with the header, as detection picks it.
		for i, h := range table.headers {
			if h == header {
				index[column] = i
				break
			}
		}
	}
	return statementColumns{index: index}
}

func (c statementColumns) cell(row []string, column types.StatementColumn) string {
	i, ok := c.index[column]
	if !ok || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

// detectDateOrder reads the order of numeric dates from the file: a first number above 12 means day first, a second
// above 12 means month first. Ambiguous is true when the file has numeric dates and nothing tells them apart (or
// both orders appear).
func (p *statementParser) detectDateOrder(table *statementTable, mapping types.StatementMapping) (types.StatementDateOrder, bool) {
	cols := p.columns(table, mapping)
	numeric, dayFirst, monthFirst := false, false, false
	for _, raw := range table.rows {
		match := numericDatePattern.FindStringSubmatch(cols.cell(raw, types.StatementColumnDate))
		if match == nil {
			continue
		}
		first, _ := strconv.Atoi(match[1])
		second, _ := strconv.Atoi(match[2])
		readsDayFirst := first >= 1 && first <= 31 && second >= 1 && second <= 12
		readsMonthFirst := first >= 1 && first <= 12 && second >= 1 && second <= 31
		if !readsDayFirst && !readsMonthFirst {
			// A date in neither order (31/13/2026, 32/01/2026) is unreadable either way and says nothing about the order.
			continue
		}
		numeric = true
		dayFirst = dayFirst || !readsMonthFirst
		monthFirst = monthFirst || !readsDayFirst
	}
	switch {
	case !numeric:
		return "", false
	case dayFirst && !monthFirst:
		return types.StatementDateOrderDayFirst, false
	case monthFirst && !dayFirst:
		return types.StatementDateOrderMonthFirst, false
	default:
		return types.StatementDateOrderDayFirst, true
	}
}

// statementRowsInput is what turns a table into rows.
type statementRowsInput struct {
	table           *statementTable
	mapping         types.StatementMapping
	account         string
	defaultCurrency string
	dateOrder       types.StatementDateOrder
}

// rows turns a table into statement rows: credits, debits to ignore and rows it cannot read.
// Each row gets an external id fingerprinting its canonical fields (account, value date, signed amount, currency, the
// bank's transaction id else its reference, narration, running balance) and how many identical rows came before it,
// so the same statement as CSV or XLSX dedupes.
func (p *statementParser) rows(in statementRowsInput) []bankline.StatementRow {
	cols := p.columns(in.table, in.mapping)
	format := p.numberFormat(in.table, cols)
	account := p.accountKey(in.account)

	occurrences := map[string]int{}
	result := make([]bankline.StatementRow, 0, len(in.table.rows))
	for i, raw := range in.table.rows {
		row := bankline.StatementRow{
			Index:         i + 1,
			Narration:     cols.cell(raw, types.StatementColumnNarration),
			Reference:     cols.cell(raw, types.StatementColumnReference),
			Payer:         cols.cell(raw, types.StatementColumnPayer),
			PayerAccount:  cols.cell(raw, types.StatementColumnPayerAccount),
			TransactionID: cols.cell(raw, types.StatementColumnTxnID),
			Currency:      strings.ToLower(strings.TrimSpace(in.defaultCurrency)),
		}
		// A currency column states each row's own currency; the statement's currency only fills rows it leaves blank.
		if c := cols.cell(raw, types.StatementColumnCurrency); c != "" {
			row.Currency = p.currencyCode(c)
		}
		// A payer cell with no letters is a number, not a name; one shaped like an account number fills the account.
		if !p.isName(row.Payer) {
			if row.PayerAccount == "" && p.isAccountNumber(row.Payer) {
				row.PayerAccount = strings.TrimSpace(row.Payer)
			}
			row.Payer = ""
		}
		if row.Payer == "" {
			row.Payer = p.payerFromNarration(row.Narration)
			row.PayerGuessed = row.Payer != ""
		}
		if row.PayerGuessed && utf8.RuneCountInString(row.Payer) > bankLinePayerNameMax {
			row.Payer, row.PayerGuessed = "", false
		}

		date, err := p.parseDate(cols.cell(raw, types.StatementColumnDate), in.dateOrder)
		if err != nil {
			// The amount is kept so an unreadable credit can be told from an unreadable debit.
			row.Status, row.Error = types.StatementRowStatusUnparseable, statementErrUnreadableDate
			if amount, err := p.amount(cols, raw, format); err == nil {
				row.Amount = amount.String()
			}
			result = append(result, row)
			continue
		}
		row.ValueDate = &date

		amount, err := p.amount(cols, raw, format)
		if err != nil {
			row.Status, row.Error = types.StatementRowStatusUnparseable, err.Error()
			result = append(result, row)
			continue
		}
		if row.Currency != "" {
			amount = types.RoundToCurrencyPrecision(amount, row.Currency)
		}
		row.Amount = amount.String()
		row.Balance = p.balance(cols.cell(raw, types.StatementColumnBalance), format)

		switch {
		case !amount.IsPositive():
			row.Status = types.StatementRowStatusDebitIgnored
		case amount.GreaterThanOrEqual(statementMaxAmount):
			row.Status, row.Error = types.StatementRowStatusUnparseable, "amount is too large"
		case row.Currency == "":
			row.Status, row.Error = types.StatementRowStatusUnparseable, "no currency"
		case !p.knownCurrency(row.Currency):
			row.Status, row.Error = types.StatementRowStatusUnparseable, fmt.Sprintf("unknown currency %q", row.Currency)
		case utf8.RuneCountInString(row.Payer) > bankLinePayerNameMax:
			row.Status, row.Error = types.StatementRowStatusUnparseable, fmt.Sprintf("payer is longer than %d characters", bankLinePayerNameMax)
		case utf8.RuneCountInString(strings.TrimSpace(row.PayerAccount)) > bankLinePayerAccountMax:
			row.Status, row.Error = types.StatementRowStatusUnparseable, fmt.Sprintf("payer account is longer than %d characters", bankLinePayerAccountMax)
		default:
			row.Status = types.StatementRowStatusNew
		}

		base := p.fingerprintBase(account, row)
		occurrences[base]++
		row.ExternalID = p.fingerprint(base, occurrences[base])
		result = append(result, row)
	}
	return result
}

// fingerprintBase is what makes a row the same transaction when a statement is read again: account, date, amount,
// currency, the bank's identity for it, narration and balance. account is already an account key.
func (p *statementParser) fingerprintBase(account string, row bankline.StatementRow) string {
	return strings.Join([]string{account, row.ValueDate.Format("2006-01-02"), row.Amount, row.Currency, p.rowIdentity(row),
		p.normalizeText(row.Narration), row.Balance}, "|")
}

// fingerprint is the row's external id: its base and which occurrence of that base in the file it is, so two equal
// rows of one statement stay two lines.
func (p *statementParser) fingerprint(base string, occurrence int) string {
	sum := sha256.Sum256([]byte(base + "|" + strconv.Itoa(occurrence)))
	return "fp:" + hex.EncodeToString(sum[:])[:40]
}

// rowIdentity is what the bank says identifies a row: its transaction id, else its reference (a UTR).
func (p *statementParser) rowIdentity(row bankline.StatementRow) string {
	if id := strings.TrimSpace(row.TransactionID); id != "" {
		return "txn:" + id
	}
	if reference := p.normalizeText(row.Reference); reference != "" {
		return "ref:" + reference
	}
	return ""
}

// transactionKey identifies a bank transaction id within an account; it spots a bank re-sending a changed row.
func (p *statementParser) transactionKey(account, transactionID string) string {
	if strings.TrimSpace(transactionID) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(p.accountKey(account) + "|" + strings.TrimSpace(transactionID)))
	return "txn:" + hex.EncodeToString(sum[:])[:40]
}

func (p *statementParser) accountKey(account string) string {
	return strings.ToLower(p.accountLabel(account))
}

// accountLabel trims a bank account label and collapses its inner spaces.
func (p *statementParser) accountLabel(account string) string {
	return strings.Join(strings.Fields(account), " ")
}

// balance is the running balance as a canonical decimal, or the cell's normalized text when it is not a number.
func (p *statementParser) balance(text string, format rune) string {
	if text == "" {
		return ""
	}
	value, err := p.parseAmount(text, format)
	if err != nil {
		return p.normalizeText(text)
	}
	return value.String()
}

// amount reads a credit (positive) or debit (negative) from the credit/debit columns or the signed amount column.
func (p *statementParser) amount(cols statementColumns, raw []string, format rune) (decimal.Decimal, error) {
	credit, debit := cols.cell(raw, types.StatementColumnCredit), cols.cell(raw, types.StatementColumnDebit)
	if credit != "" || debit != "" {
		return p.creditOrDebit(credit, debit, format)
	}
	signed := cols.cell(raw, types.StatementColumnAmount)
	if signed == "" {
		return decimal.Zero, ierr.NewError("no amount").Mark(ierr.ErrValidation)
	}
	value, err := p.parseAmount(signed, format)
	if err != nil {
		return decimal.Zero, err
	}
	// A Dr/Cr column gives the sign of an unsigned amount.
	switch strings.ToUpper(strings.Trim(cols.cell(raw, types.StatementColumnDrCr), ". ")) {
	case "DR", "D", "DEBIT", "WITHDRAWAL":
		return value.Abs().Neg(), nil
	case "CR", "C", "CREDIT", "DEPOSIT":
		return value.Abs(), nil
	case "":
		return value, nil
	}
	return decimal.Zero, ierr.NewErrorf("unrecognised Dr/Cr value %q", cols.cell(raw, types.StatementColumnDrCr)).Mark(ierr.ErrValidation)
}

// creditOrDebit reads a row's credit (positive), or its debit (negative) when the credit is empty or not positive.
func (p *statementParser) creditOrDebit(credit, debit string, format rune) (decimal.Decimal, error) {
	if credit != "" {
		value, err := p.parseAmount(credit, format)
		if err != nil {
			return decimal.Zero, err
		}
		if value.IsPositive() {
			return value, nil
		}
	}
	if debit == "" {
		return decimal.Zero, nil
	}
	value, err := p.parseAmount(debit, format)
	if err != nil {
		return decimal.Zero, err
	}
	return value.Abs().Neg(), nil
}

// numberFormat decides the file's decimal separator ('.' or ',') from the amounts that show it; 0 when the file never
// tells, or when both appear equally often.
func (p *statementParser) numberFormat(table *statementTable, cols statementColumns) rune {
	votes := map[rune]int{}
	for _, raw := range table.rows {
		for _, column := range []types.StatementColumn{types.StatementColumnCredit, types.StatementColumnDebit, types.StatementColumnAmount, types.StatementColumnBalance} {
			if separator := p.decimalSeparator(p.amountDigits(cols.cell(raw, column))); separator != 0 {
				votes[separator]++
			}
		}
	}
	switch {
	case votes['.'] > votes[',']:
		return '.'
	case votes[','] > votes['.']:
		return ','
	default:
		return 0
	}
}

// amountDigits keeps an amount's digits and its '.' and ',' marks, dropping symbols, signs and digit-group spaces.
func (p *statementParser) amountDigits(text string) string {
	return strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || r == '.' || r == ',' {
			return r
		}
		return -1
	}, text)
}

// decimalSeparator is the separator a single amount proves is decimal, or 0 when it proves nothing ("1,234").
func (p *statementParser) decimalSeparator(digits string) rune {
	dot, comma := strings.LastIndex(digits, "."), strings.LastIndex(digits, ",")
	switch {
	case dot >= 0 && comma >= 0:
		return lo.Ternary(dot > comma, '.', ',')
	case dot < 0 && comma < 0:
		return 0
	}
	mark := lo.Ternary(dot >= 0, '.', ',')
	other := lo.Ternary(mark == '.', ',', '.')
	if strings.Count(digits, string(mark)) > 1 {
		return other
	}
	if len(digits)-strings.LastIndex(digits, string(mark))-1 == 3 {
		return 0
	}
	return mark
}

// parseAmount reads an amount written with the file's decimal separator: "1,234.50", "1.234,50", "1 234,50",
// "₹ 1,234.50", "(1,234.50)", "-12", "1234.50 DR", "1234.50 CR". An amount the separator cannot settle is rejected.
func (p *statementParser) parseAmount(s string, format rune) (decimal.Decimal, error) {
	text := strings.ToUpper(strings.TrimSpace(s))
	negative := false
	if strings.HasPrefix(text, "(") && strings.HasSuffix(text, ")") {
		negative, text = true, strings.Trim(text, "()")
	}
	switch {
	case strings.HasSuffix(text, "DR"):
		negative, text = true, strings.TrimSpace(strings.TrimSuffix(text, "DR"))
	case strings.HasSuffix(text, "CR"):
		text = strings.TrimSpace(strings.TrimSuffix(text, "CR"))
	}
	if strings.HasPrefix(text, "-") || strings.HasSuffix(text, "-") || strings.Contains(text, "-") {
		negative = true
	}
	if amountExponentPattern.MatchString(text) {
		// "1E3" would otherwise read as 13 once the letter is dropped.
		return decimal.Zero, ierr.NewErrorf("unreadable amount %q", s).Mark(ierr.ErrValidation)
	}

	digits := p.amountDigits(text)
	if digits == "" || strings.Trim(digits, ".,") == "" {
		return decimal.Zero, ierr.NewErrorf("unreadable amount %q", s).Mark(ierr.ErrValidation)
	}
	separator := format
	if separator == 0 {
		separator = p.decimalSeparator(digits)
		if separator == 0 && strings.ContainsAny(digits, ".,") {
			return decimal.Zero, ierr.NewErrorf("ambiguous amount %q: the file never shows its decimal separator", s).Mark(ierr.ErrValidation)
		}
	}
	plain, ok := p.plainNumber(digits, separator)
	if !ok {
		return decimal.Zero, ierr.NewErrorf("unreadable amount %q", s).Mark(ierr.ErrValidation)
	}
	value, err := decimal.NewFromString(plain)
	if err != nil {
		return decimal.Zero, ierr.NewErrorf("unreadable amount %q", s).Mark(ierr.ErrValidation)
	}
	if negative {
		value = value.Abs().Neg()
	}
	return value, nil
}

// plainNumber rewrites digits with this decimal separator as "1234.5", checking the other mark only groups thousands.
func (p *statementParser) plainNumber(digits string, separator rune) (string, bool) {
	whole, fraction := digits, ""
	if separator != 0 {
		if strings.Count(digits, string(separator)) > 1 {
			return "", false
		}
		if i := strings.LastIndex(digits, string(separator)); i >= 0 {
			whole, fraction = digits[:i], digits[i+1:]
		}
	}
	if strings.ContainsAny(fraction, ".,") || fraction == "" && separator != 0 && strings.HasSuffix(digits, string(separator)) {
		return "", false
	}
	groups := strings.FieldsFunc(whole, func(r rune) bool { return r == '.' || r == ',' })
	if strings.ContainsAny(whole, ".,") && !p.thousandsGroups(groups) && !(separator == '.' && p.lakhGroups(groups)) {
		return "", false
	}
	plain := strings.Join(groups, "")
	if plain == "" {
		plain = "0"
	}
	if fraction != "" {
		plain += "." + fraction
	}
	return plain, true
}

// thousandsGroups reports digit groups of three after a first group of one to three: "1,234,567".
func (p *statementParser) thousandsGroups(groups []string) bool {
	for i, group := range groups {
		if i > 0 && len(group) != 3 || i == 0 && (len(group) == 0 || len(group) > 3) {
			return false
		}
	}
	return true
}

// lakhGroups reports Indian digit grouping: a last group of three, groups of two before it ("12,34,567").
func (p *statementParser) lakhGroups(groups []string) bool {
	if len(groups) < 3 || len(groups[len(groups)-1]) != 3 {
		return false
	}
	for i, group := range groups[:len(groups)-1] {
		if len(group) != 2 && !(i == 0 && len(group) == 1) {
			return false
		}
	}
	return true
}

func (p *statementParser) parseDate(s string, order types.StatementDateOrder) (time.Time, error) {
	text := strings.TrimSpace(s)
	if serial, err := strconv.ParseFloat(text, 64); err == nil && serial > 20000 && serial < 80000 {
		// An XLSX date serial: days since 1899-12-30.
		return time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(serial)), nil
	}
	layouts := append([]string{}, statementDateLayouts...)
	switch order {
	case types.StatementDateOrderMonthFirst:
		layouts = append(layouts, statementMonthFirstLayouts...)
	default:
		layouts = append(layouts, statementDayFirstLayouts...)
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, text); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
		}
	}
	return time.Time{}, ierr.NewErrorf("unreadable date %q", s).Mark(ierr.ErrValidation)
}

// payerFromNarration guesses the payer from a narration with no payer column: the first separated segment made of
// words, after the rail words, cut at the first word that starts the purpose, e.g.
// "NEFT CR-HDFC0001234-EMBER FOODS-INV MOCK-ND-45" → "EMBER FOODS", "WIRE IN HOOLI INC" → "HOOLI INC".
func (p *statementParser) payerFromNarration(narration string) string {
	if p.invoiceReferences != nil {
		narration = p.invoiceReferences.ReplaceAllString(narration, " | ")
	}
	narration = p.keepHyphenatedWords(strings.ToUpper(narration))
	segments := strings.FieldsFunc(narration, func(r rune) bool { return r == '-' || r == '/' || r == '|' || r == ':' })
	for _, segment := range segments {
		segment = strings.ReplaceAll(segment, string(wordHyphen), "-")
		var words []string
		for _, word := range strings.Fields(strings.ToUpper(segment)) {
			if strings.ContainsAny(word, "0123456789@.") || narrationStopWords[word] {
				break
			}
			if len(words) == 0 && narrationRailWords[word] {
				continue
			}
			words = append(words, word)
		}
		if payer := strings.Join(words, " "); p.isName(payer) {
			return payer
		}
	}
	return ""
}

// wordHyphen stands in for a hyphen inside a word while a narration is cut into segments at its separators.
const wordHyphen = '\u2011'

// keepHyphenatedWords marks the hyphens that join two words of one name ("QA-UI ANCILE") so they do not cut the
// narration there. A hyphen stays a separator next to a rail word ("CR-HDFC…") or a stop word ("FOODS-INV"), and in
// a run with a digit in it, which is a reference ("FOODS-MOCK-ND-44").
func (p *statementParser) keepHyphenatedWords(narration string) string {
	runes := []rune(narration)
	for i := 1; i < len(runes)-1; i++ {
		if runes[i] != '-' || !unicode.IsLetter(runes[i-1]) || !unicode.IsLetter(runes[i+1]) {
			continue
		}
		if strings.IndexFunc(p.tokenAround(runes, i), unicode.IsDigit) >= 0 {
			continue
		}
		before, after := p.letterRunBefore(runes, i), p.letterRunAfter(runes, i)
		if narrationRailWords[before] || narrationStopWords[before] || narrationRailWords[after] || narrationStopWords[after] {
			continue
		}
		runes[i] = wordHyphen
	}
	return string(runes)
}

// tokenAround is the text between the spaces on either side of runes[at].
func (p *statementParser) tokenAround(runes []rune, at int) string {
	start, end := at, at
	for start > 0 && !unicode.IsSpace(runes[start-1]) {
		start--
	}
	for end < len(runes) && !unicode.IsSpace(runes[end]) {
		end++
	}
	return string(runes[start:end])
}

func (p *statementParser) letterRunBefore(runes []rune, at int) string {
	start := at
	for start > 0 && unicode.IsLetter(runes[start-1]) {
		start--
	}
	return string(runes[start:at])
}

func (p *statementParser) letterRunAfter(runes []rune, at int) string {
	end := at + 1
	for end < len(runes) && unicode.IsLetter(runes[end]) {
		end++
	}
	return string(runes[at+1 : end])
}

// isName reports text with at least one letter; digits and marks alone ("0000450943", "***") never name a payer.
func (p *statementParser) isName(s string) bool {
	return strings.IndexFunc(s, unicode.IsLetter) >= 0
}

// isAccountNumber reports digits, optionally separated by spaces, dashes or slashes, that fit the payer account.
func (p *statementParser) isAccountNumber(s string) bool {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > bankLinePayerAccountMax || strings.IndexFunc(s, unicode.IsDigit) < 0 {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && r != ' ' && r != '-' && r != '/' {
			return false
		}
	}
	return true
}

func (p *statementParser) normalizeText(s string) string {
	return strings.Join(strings.Fields(strings.ToUpper(s)), " ")
}

func (p *statementParser) isBlank(record []string) bool {
	for _, v := range record {
		if strings.TrimSpace(v) != "" {
			return false
		}
	}
	return true
}

func (p *statementParser) trimAll(record []string) []string {
	out := make([]string, len(record))
	for i, v := range record {
		out[i] = strings.TrimSpace(v)
	}
	return out
}
