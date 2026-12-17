package banktransaction

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func readStatementFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/bank-statements/" + name)
	require.NoError(t, err)
	return data
}

// xlsxCell is one worksheet cell: a reference, a type ("s" for a shared string, "" for a number, "sindex" for a raw
// shared-string index) and its value.
type xlsxCell struct {
	ref, kind, value string
}

// buildXLSX writes a minimal workbook whose first sheet holds the rows; strings go through the shared string table.
func buildXLSX(t *testing.T, rows [][]xlsxCell) []byte {
	t.Helper()
	var shared []string
	var sheet strings.Builder
	sheet.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	for i, row := range rows {
		sheet.WriteString(fmt.Sprintf(`<row r="%d">`, i+1))
		for _, cell := range row {
			value := cell.value
			if cell.kind == "s" {
				shared = append(shared, cell.value)
				value = fmt.Sprint(len(shared) - 1)
			}
			ref := lo.Ternary(cell.ref == "", "", fmt.Sprintf(` r="%s"`, cell.ref))
			kind := lo.Ternary(cell.kind == "sindex", "s", cell.kind)
			typ := lo.Ternary(kind == "", "", fmt.Sprintf(` t="%s"`, kind))
			sheet.WriteString(fmt.Sprintf(`<c%s%s><v>%s</v></c>`, ref, typ, value))
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)

	var strs strings.Builder
	strs.WriteString(`<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	for _, s := range shared {
		strs.WriteString(fmt.Sprintf(`<si><t>%s</t></si>`, s))
	}
	strs.WriteString(`</sst>`)

	return zipParts(t, lo.Assign(xlsxPackageParts, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       strs.String(),
		"xl/worksheets/sheet1.xml":   sheet.String(),
	}))
}

// xlsxPackageParts are the package parts every XLSX holds: content types and the link to the workbook.
var xlsxPackageParts = map[string]string{
	"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
		`<Default Extension="xml" ContentType="application/xml"/><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
		`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`,
	"_rels/.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
}

// zipParts writes the parts as one zip file, the container an XLSX is.
func zipParts(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range parts {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// statementRows parses a file with its detected mapping and date order.
func statementRows(t *testing.T, p *statementParser, name string, data []byte, account string) []bankline.StatementRow {
	t.Helper()
	table, err := p.read(name, data)
	require.NoError(t, err)
	mapping := p.detectColumns(table)
	require.NoError(t, p.validate(table.headers, mapping))
	order, _ := p.detectDateOrder(table, mapping)
	return p.rows(statementRowsInput{table: table, mapping: mapping, account: account, dateOrder: order})
}

func TestStatementParser_DetectsColumnsAndClassifiesRows(t *testing.T) {
	p := &statementParser{}
	table, err := p.read("nov-1.csv", readStatementFixture(t, "acme-sandbox-statement-nov-1.csv"))
	require.NoError(t, err)

	mapping := p.detect(table.headers)
	require.Equal(t, types.StatementMapping{
		types.StatementColumnDate:      "Date",
		types.StatementColumnNarration: "Description",
		types.StatementColumnReference: "Reference No",
		types.StatementColumnDebit:     "Debit",
		types.StatementColumnCredit:    "Credit",
		types.StatementColumnBalance:   "Balance",
		types.StatementColumnCurrency:  "Currency",
	}, mapping)

	rows := statementRows(t, p, "nov-1.csv", readStatementFixture(t, "acme-sandbox-statement-nov-1.csv"), "HDFC 1234")
	require.Len(t, rows, 13)
	require.Equal(t, map[types.StatementRowStatus]int{
		types.StatementRowStatusNew:          12,
		types.StatementRowStatusDebitIgnored: 1,
	}, lo.CountValuesBy(rows, func(r bankline.StatementRow) types.StatementRowStatus { return r.Status }))

	require.Equal(t, "9065", rows[0].Amount)
	require.Equal(t, "259065", rows[0].Balance)
	require.Equal(t, "usd", rows[0].Currency)
	require.Equal(t, "2026-11-20", rows[0].ValueDate.Format("2006-01-02"))
	require.Equal(t, "UTR HDFCN52026112000123", rows[0].Reference)
	require.True(t, rows[0].PayerGuessed)

	payers := lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Payer })
	require.Equal(t, []string{"EMBER FOODS", "GRANITE SYSTEMS INC", "IRIS ENERGY LLC", "NIMBUS LOGISTICS", "DELTA FOODS", "JUNIPER ENERGY PVT LTD", "HOOLI INC"}, payers[:7])

	// The two Cobalt credits of the same day and amount are both real: different balances, different ids.
	require.NotEqual(t, rows[9].IdempotencyKey, rows[10].IdempotencyKey)
}

func TestStatementParser_IdempotencyKeysAreCanonical(t *testing.T) {
	p := &statementParser{}
	first := statementRows(t, p, "nov-1.csv", readStatementFixture(t, "acme-sandbox-statement-nov-1.csv"), "HDFC 1234")
	second := statementRows(t, p, "nov-2.csv", readStatementFixture(t, "acme-sandbox-statement-nov-2-overlap.csv"), "  hdfc   1234 ")

	firstIDs := lo.SliceToMap(first, func(r bankline.StatementRow) (string, bool) { return r.IdempotencyKey, true })
	repeated := lo.Filter(second, func(r bankline.StatementRow, _ int) bool { return firstIDs[r.IdempotencyKey] })
	require.Len(t, repeated, 4, "the first four rows of nov-2 repeat nov-1, whatever the label's case and spacing")

	// Another bank account never collides.
	other := statementRows(t, p, "x.csv", readStatementFixture(t, "acme-sandbox-statement-nov-1.csv"), "ICICI 9999")
	require.NotEqual(t, first[0].IdempotencyKey, other[0].IdempotencyKey)

	// The same rows written differently (a signed amount column, other number formats, a different column order)
	// get the same idempotency keys.
	rewritten := "Balance;Value Date;Narration;Reference No;Amount;Currency\n" +
		"259.065,00;20/11/2026;NEFT CR-HDFC0001234-EMBER FOODS-INV MOCK-ND-45;utr  hdfcn52026112000123;9.065,00;USD\n" +
		"264.065,00;20/11/2026;RTGS CR-GRANITE SYSTEMS INC-PART PAYMENT MOCK-ND-22;UTR ICICR52026112000456;5.000;USD\n"
	again := statementRows(t, p, "rewritten.csv", []byte(rewritten), "HDFC 1234")
	require.Equal(t, first[0].IdempotencyKey, again[0].IdempotencyKey)
	require.Equal(t, first[1].IdempotencyKey, again[1].IdempotencyKey)

	// Rows alike in every other field stay apart when the bank's id, reference or currency differs.
	alike := "Date,Narration,Txn ID,Reference,Amount,Currency\n" +
		"2026-11-20,UPI CR ACME,T1,,100.00,INR\n" +
		"2026-11-20,UPI CR ACME,T2,,100.00,INR\n" +
		"2026-11-20,UPI CR ACME,,UTR1,100.00,INR\n" +
		"2026-11-20,UPI CR ACME,,UTR1,100.00,USD\n"
	rows := statementRows(t, p, "alike.csv", []byte(alike), "HDFC 1234")
	require.Len(t, lo.Uniq(lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.IdempotencyKey })), 4)
	reordered := statementRows(t, p, "alike.csv", []byte("Date,Narration,Txn ID,Reference,Amount,Currency\n2026-11-20,UPI CR ACME,T2,,100.00,INR\n"), "HDFC 1234")
	require.Equal(t, rows[1].IdempotencyKey, reordered[0].IdempotencyKey, "a transaction id alone tells same-day twins apart across files")
}

func TestStatementParser_XLSXOfTheSameStatementKeysTheSame(t *testing.T) {
	p := &statementParser{}
	csvRows := statementRows(t, p, "nov-1.csv", readStatementFixture(t, "acme-sandbox-statement-nov-1.csv"), "HDFC 1234")

	header := []xlsxCell{{"A1", "s", "Date"}, {"B1", "s", "Description"}, {"C1", "s", "Reference No"}, {"D1", "s", "Debit"}, {"E1", "s", "Credit"}, {"F1", "s", "Balance"}, {"G1", "s", "Currency"}}
	data := buildXLSX(t, [][]xlsxCell{
		header,
		// 46346 is 2026-11-20; 9.065E3 and 259065.00000000003 are how spreadsheets write 9065 and 259065.
		{{"A2", "", "46346"}, {"B2", "s", "NEFT CR-HDFC0001234-EMBER FOODS-INV MOCK-ND-45"}, {"C2", "s", "UTR HDFCN52026112000123"}, {"E2", "", "9.065E3"}, {"F2", "", "259065.00000000003"}, {"G2", "s", "USD"}},
	})
	xlsxRows := statementRows(t, p, "nov-1.xlsx", data, "HDFC 1234")
	require.Len(t, xlsxRows, 1)
	require.Equal(t, "9065", xlsxRows[0].Amount)
	require.Equal(t, "259065", xlsxRows[0].Balance)
	require.Equal(t, csvRows[0].IdempotencyKey, xlsxRows[0].IdempotencyKey)
}

func TestStatementParser_IdenticalRowsSameDayAreKeptApart(t *testing.T) {
	p := &statementParser{}
	csv := "Date,Narration,Amount\n2026-11-20,UPI CR ACME,100.00\n2026-11-20,UPI CR ACME,100.00\n2026-11-21,UPI DR RENT,-50.00\n"
	table, err := p.read("s.csv", []byte(csv))
	require.NoError(t, err)
	rows := p.rows(statementRowsInput{table: table, mapping: p.detect(table.headers), account: "acct", defaultCurrency: "INR"})

	require.Equal(t, types.StatementRowStatusNew, rows[0].Status)
	require.Equal(t, types.StatementRowStatusNew, rows[1].Status)
	require.NotEqual(t, rows[0].IdempotencyKey, rows[1].IdempotencyKey)
	require.Equal(t, types.StatementRowStatusDebitIgnored, rows[2].Status)
	require.Equal(t, "inr", rows[0].Currency)
}

func TestStatementParser_Amounts(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		input  string
		format rune
		want   string
	}{
		{"1,234.50", '.', "1234.5"},
		{"₹ 1,234.50", '.', "1234.5"},
		{"(1,234.50)", '.', "-1234.5"},
		{"1234.50 DR", '.', "-1234.5"},
		{"1234.50 CR", '.', "1234.5"},
		{"$12,450.37", '.', "12450.37"},
		{"-12.30", '.', "-12.3"},
		{"1.234,50", ',', "1234.5"},
		{"1 234,50", ',', "1234.5"},
		{"1 234,50", ',', "1234.5"},
		{"1,50", ',', "1.5"},
		{"(1.234,50)", ',', "-1234.5"},
		{"1.234,50 DR", ',', "-1234.5"},
		{"1234", 0, "1234"},
		// The amount itself settles it when the file never does.
		{"1,234.50", 0, "1234.5"},
		{"1.234,50", 0, "1234.5"},
		{"12,5", 0, "12.5"},
		// Indian lakh grouping.
		{"1,23,456.00", '.', "123456"},
		{"12,34,56,789.50", 0, "123456789.5"},
		{"₹ 1,00,000", '.', "100000"},
	}
	for _, tt := range tests {
		got, err := p.parseAmount(tt.input, tt.format)
		require.NoError(t, err, tt.input)
		require.Equal(t, tt.want, got.String(), tt.input)
	}

	for _, bad := range []struct {
		input  string
		format rune
	}{
		{"n/a", '.'},
		{"1E3", '.'}, // an exponent is no bank's amount; dropping the letter would read 13
		{"2.5e-2", '.'},
		{"1,234", 0},        // a thousands group or three decimals: the file must say which
		{"1.234", 0},        // same
		{"1,50", '.'},       // a comma in a dot-decimal file must group thousands
		{"1.2.3,4", ','},    // a thousands group of one digit
		{"1,2,3", ','},      // two decimal commas
		{"1,23,45.00", '.'}, // neither thousands nor lakh groups
	} {
		_, err := p.parseAmount(bad.input, bad.format)
		require.Error(t, err, bad.input)
	}
}

func TestStatementParser_EuropeanFormatAfterATitleBlock(t *testing.T) {
	p := &statementParser{}
	table, err := p.read("eu.csv", readStatementFixture(t, "eu-format.csv"))
	require.NoError(t, err)
	require.Equal(t, []string{"Date", "Description", "Amount", "Balance", "Currency"}, table.headers, "the bank's title lines above the header are skipped")

	mapping := p.detect(table.headers)
	order, ambiguous := p.detectDateOrder(table, mapping)
	require.Equal(t, types.StatementDateOrderDayFirst, order)
	require.False(t, ambiguous)

	rows := p.rows(statementRowsInput{table: table, mapping: mapping, account: "Musterbank", dateOrder: order})
	got := lo.Map(rows, func(r bankline.StatementRow, _ int) string { return string(r.Status) + " " + r.Amount })
	require.Equal(t, []string{"new 9065", "new 1234.5", "debit_ignored -12.3", "debit_ignored -1000", "new 0.5"}, got)
	require.Equal(t, "eur", rows[0].Currency)
	require.Equal(t, "259065", rows[0].Balance)
	require.Equal(t, "2026-11-20", rows[0].ValueDate.Format("2006-01-02"))
}

func TestStatementParser_RoundsToTheCurrency(t *testing.T) {
	p := &statementParser{}
	csv := "Date,Narration,Amount,Currency\n2026-11-20,A,100.005,USD\n2026-11-20,B,1000.4,JPY\n2026-11-20,C,1.23456,KWD\n"
	rows := statementRows(t, p, "r.csv", []byte(csv), "acct")
	require.Equal(t, []string{"100.01", "1000", "1.235"}, lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Amount }))
}

func TestStatementParser_AmbiguousAmountsAreUnparseable(t *testing.T) {
	p := &statementParser{}
	// Every amount has exactly three digits after its one mark: thousands or decimals, the file never says.
	csv := "Date,Narration,Amount,Currency\n2026-11-20,A,\"1,234\",USD\n2026-11-21,B,\"5,000\",USD\n2026-11-22,C,100,USD\n"
	rows := statementRows(t, p, "a.csv", []byte(csv), "acct")
	require.Equal(t, types.StatementRowStatusUnparseable, rows[0].Status)
	require.Contains(t, rows[0].Error, "ambiguous amount")
	require.Equal(t, types.StatementRowStatusUnparseable, rows[1].Status)
	require.Equal(t, types.StatementRowStatusNew, rows[2].Status)

	// Rows the bank_transactions columns cannot hold, or in a currency Flexprice does not know.
	long := strings.Repeat("A", bankLinePayerNameMax+1)
	csv = "Date,Narration,Payer,Payer Account,Amount,Currency\n" +
		"2026-11-20,A," + long + ",,100,USD\n" +
		"2026-11-20,B,ACME," + strings.Repeat("9", bankLinePayerAccountMax+1) + ",100,USD\n" +
		"2026-11-20,C,ACME,,100,ABC\n" +
		"2026-11-20,E,ACME,,1000000000000.00,USD\n" +
		"2026-11-20,D,ACME,,100,USD\n"
	rows = statementRows(t, p, "b.csv", []byte(csv), "acct")
	require.Equal(t, []string{"payer is longer than 255 characters", "payer account is longer than 100 characters", `unknown currency "abc"`, "amount is too large", ""},
		lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Error }))
	require.Equal(t, types.StatementRowStatusNew, rows[4].Status)
}

// A payer with no letters is a number, not a name: the narration names the payer instead, and an account-shaped
// number fills an empty payer account.
func TestStatementParser_PayerNeedsLetters(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name        string
		narration   string
		payer       string
		account     string
		wantPayer   string
		wantGuessed bool
		wantAccount string
	}{
		{name: "a bank's card and reference narration names no payer", narration: "514834******0199#450943      #261125", wantPayer: ""},
		{name: "a digits-only payer column falls back to the narration", narration: "IMPS CR JUNIPER ENERGY PVT LTD", payer: "0000000000450943",
			wantPayer: "JUNIPER ENERGY PVT LTD", wantGuessed: true, wantAccount: "0000000000450943"},
		{name: "a digits-only payer with no name anywhere", narration: "514834******0199#450943", payer: "0000000000450943", wantAccount: "0000000000450943"},
		{name: "an account with dashes, slashes and spaces", narration: "#261125", payer: "1234-5678/90 12", wantAccount: "1234-5678/90 12"},
		{name: "the column's account is kept", narration: "#261125", payer: "0000000000450943", account: "50100012345678", wantAccount: "50100012345678"},
		{name: "marks are not an account", narration: "#261125", payer: "#450943", wantAccount: ""},
		{name: "masked numbers are not an account", narration: "#261125", payer: "514834******0199", wantAccount: ""},
		{name: "a name with digits is still a name", narration: "#261125", payer: "3M India Ltd", wantPayer: "3M India Ltd"},
		{name: "a narration segment of marks is skipped", narration: "*** ***/WIRE IN HOOLI INC", wantPayer: "HOOLI INC", wantGuessed: true},
		{name: "a hyphenated name stays whole", narration: "NEFT CR QA-UI ANCILE SYSTEMS", wantPayer: "QA-UI ANCILE SYSTEMS", wantGuessed: true},
		{name: "a hyphen before a stop word still ends the name", narration: "NEFT CR-HDFC0001234-EMBER FOODS-INV 45", wantPayer: "EMBER FOODS", wantGuessed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			csv := "Date,Narration,Payer,Payer Account,Amount,Currency\n" +
				"2026-11-25,\"" + tt.narration + "\"," + tt.payer + "," + tt.account + ",50685.60,INR\n"
			rows := statementRows(t, p, "p.csv", []byte(csv), "acct")
			require.Len(t, rows, 1)
			require.Equal(t, types.StatementRowStatusNew, rows[0].Status, rows[0].Error)
			require.Equal(t, tt.wantPayer, rows[0].Payer)
			require.Equal(t, tt.wantGuessed, rows[0].PayerGuessed)
			require.Equal(t, tt.wantAccount, rows[0].PayerAccount)
		})
	}
}

func TestStatementParser_DateOrder(t *testing.T) {
	p := &statementParser{}
	order := func(csv string) (types.StatementDateOrder, bool) {
		table, err := p.read("d.csv", []byte(csv))
		require.NoError(t, err)
		return p.detectDateOrder(table, p.detect(table.headers))
	}

	got, ambiguous := order("Date,Narration,Amount\n25/11/2026,A,1.00\n03/11/2026,B,1.00\n")
	require.Equal(t, types.StatementDateOrderDayFirst, got)
	require.False(t, ambiguous)

	got, ambiguous = order("Date,Narration,Amount\n11/25/2026,A,1.00\n")
	require.Equal(t, types.StatementDateOrderMonthFirst, got)
	require.False(t, ambiguous)

	_, ambiguous = order("Date,Narration,Amount\n03/11/2026,A,1.00\n04/11/2026,B,1.00\n")
	require.True(t, ambiguous, "every date reads both ways")

	got, ambiguous = order("Date,Narration,Amount\n2026-11-03,A,1.00\n")
	require.Equal(t, types.StatementDateOrder(""), got, "ISO dates need no order")
	require.False(t, ambiguous)

	_, ambiguous = order("Date,Narration,Amount\n32/01/2026,BAD,1.00\n03/11/2026,B,1.00\n")
	require.True(t, ambiguous, "a date that reads in neither order does not vote for day first")

	got, ambiguous = order("Date,Narration,Amount\n2026-11-03,A,1.00\n31/13/2026,BAD,1.00\n")
	require.Equal(t, types.StatementDateOrder(""), got, "a date that is wrong both ways does not make ISO dates ambiguous")
	require.False(t, ambiguous)

	got, ambiguous = order("Date,Narration,Amount\n25/11/2026,A,1.00\n31/13/2026,BAD,1.00\n")
	require.Equal(t, types.StatementDateOrderDayFirst, got, "nor flip a clear day-first statement")
	require.False(t, ambiguous)

	// A saved order is never flipped by the data: a date that does not fit it is unreadable.
	table, err := p.read("d.csv", []byte("Date,Narration,Amount,Currency\n25/11/2026,A,1.00,USD\n03/11/2026,B,1.00,USD\n"))
	require.NoError(t, err)
	rows := p.rows(statementRowsInput{table: table, mapping: p.detect(table.headers), account: "a", dateOrder: types.StatementDateOrderMonthFirst})
	require.Equal(t, types.StatementRowStatusUnparseable, rows[0].Status)
	require.Equal(t, "2026-03-11", rows[1].ValueDate.Format("2006-01-02"))
}

func TestStatementParser_MappingNeedsDateNarrationAndAmount(t *testing.T) {
	p := &statementParser{}
	headers := []string{"Date", "Credit", "Description"}
	require.NoError(t, p.validate(headers, types.StatementMapping{"date": "Date", "credit": "Credit", "narration": "Description"}))
	require.Error(t, p.validate(headers, types.StatementMapping{"date": "Date", "credit": "Credit"}), "no narration")
	require.Error(t, p.validate(headers, types.StatementMapping{"credit": "Credit", "narration": "Description"}), "no date")
	require.Error(t, p.validate(headers, types.StatementMapping{"date": "Date", "narration": "Description"}), "no amount")
	require.Error(t, p.validate(headers, types.StatementMapping{"date": "Date", "credit": "Missing", "narration": "Description"}), "unknown header")
}

func TestStatementParser_ReadsXLSX(t *testing.T) {
	p := &statementParser{}
	data := buildXLSX(t, [][]xlsxCell{
		{{"A1", "s", "Date"}, {"B1", "s", "Description"}, {"C1", "s", "Credit"}},
		{{"A2", "", "46346"}, {"B2", "s", "WIRE IN HOOLI INC"}, {"C2", "", "2000"}},
		// Cells without a reference follow the previous one, as the format allows.
		{{"", "", "46347"}, {"", "s", "WIRE IN GLOBEX CORP"}, {"", "", "1500.5"}},
	})
	table, err := p.read("statement.xlsx", data)
	require.NoError(t, err)
	require.Equal(t, []string{"Date", "Description", "Credit"}, table.headers)

	rows := p.rows(statementRowsInput{table: table, mapping: p.detect(table.headers), account: "acct", defaultCurrency: "usd"})
	require.Len(t, rows, 2)
	require.Equal(t, types.StatementRowStatusNew, rows[0].Status)
	require.Equal(t, "2026-11-20", rows[0].ValueDate.Format("2006-01-02"))
	require.Equal(t, "HOOLI INC", rows[0].Payer)
	require.Equal(t, "1500.5", rows[1].Amount)
}

func TestStatementParser_RejectsForgedXLSX(t *testing.T) {
	p := &statementParser{}
	header := []xlsxCell{{"A1", "s", "Date"}, {"B1", "s", "Description"}, {"C1", "s", "Credit"}}
	forged := []struct {
		name string
		cell xlsxCell
	}{
		{"column past XFD", xlsxCell{"XFE2", "", "1"}},
		{"three letters past the limit", xlsxCell{"ZZZ2", "", "1"}},
		{"beyond the statement column cap", xlsxCell{"AAA2", "", "1"}},
		{"no row number", xlsxCell{"C", "", "1"}},
		{"row zero", xlsxCell{"C0", "", "1"}},
		{"sign in it", xlsxCell{"C-2", "", "1"}},
		{"four letters", xlsxCell{"ABCD2", "", "1"}},
		{"decimal row", xlsxCell{"C2.5", "", "1"}},
	}
	for _, tt := range forged {
		t.Run(tt.name, func(t *testing.T) {
			data := buildXLSX(t, [][]xlsxCell{header, {tt.cell}})
			_, err := p.read("forged.xlsx", data)
			require.Error(t, err)
		})
	}

	// Cells the reader can place safely: a lower-case reference is its cell; a shared string that is not there is empty.
	for _, tt := range []struct {
		name string
		cell xlsxCell
		want string
	}{
		{"lower case", xlsxCell{"c2", "", "1"}, "1"},
		{"missing shared string", xlsxCell{"C2", "sindex", "99"}, ""},
		{"negative shared string", xlsxCell{"C2", "sindex", "-1"}, ""},
	} {
		book, err := p.workbook(buildXLSX(t, [][]xlsxCell{header, {{"A2", "", "46346"}, tt.cell}}))
		require.NoError(t, err, tt.name)
		require.Equal(t, tt.want, lo.NthOr(book.sheets[0].Records[1], 2, ""), tt.name)
	}

	// Large but legal references inside the cap are fine.
	data := buildXLSX(t, [][]xlsxCell{header, {{"A2", "", "46346"}, {"B2", "s", "X"}, {"IV2", "", "5"}}})
	_, err := p.read("ok.xlsx", data)
	require.NoError(t, err)

	// Parts each under the budget that unpack past it together are refused, however small the upload.
	big := strings.Repeat("A", xlsxMaxUnpackedBytes/2)
	data = zipParts(t, map[string]string{
		"xl/sharedStrings.xml":     "<sst xmlns=\"http://schemas.openxmlformats.org/spreadsheetml/2006/main\"><si><t>" + big + "</t></si></sst>",
		"xl/worksheets/sheet1.xml": `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>` + big + `</t></is></c></row></sheetData></worksheet>`,
	})
	require.Less(t, len(data), types.MaxBankStatementBytes)
	_, err = p.read("bomb.xlsx", data)
	require.True(t, ierr.IsValidation(err), "%v", err)
	require.Contains(t, cerrors.FlattenHints(err), "unpacks to more than")

	// A number too large to write out is not expanded.
	require.Equal(t, "#NUM!", p.normalizeNumber("1E999999999"))
	require.Equal(t, "#NUM!", p.normalizeNumber("1"+strings.Repeat("0", xlsxMaxDigits)+".5"))
}

func TestStatementParser_XLSXWorkbookNamesOrderAndDates(t *testing.T) {
	p := &statementParser{}
	parts := map[string]string{
		"xl/workbook.xml": `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><workbookPr date1904="1"/>` +
			`<sheets><sheet name="Summary" sheetId="1" r:id="rId2"/><sheet name="November USD" sheetId="2" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="/xl/worksheets/sheet2.xml"/><Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`,
		"xl/styles.xml":              `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><numFmts><numFmt numFmtId="164" formatCode="dd&quot;/&quot;mm&quot;/&quot;yyyy"/><numFmt numFmtId="165" formatCode="[Red]#,##0.00"/></numFmts><cellXfs><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="164"/><xf numFmtId="165"/></cellXfs></styleSheet>`,
		"xl/worksheets/sheet2.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>Totals only</t></is></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet1.xml": `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` +
			`<row r="1"><c r="A1" t="inlineStr"><is><t>Date</t></is></c><c r="B1" t="inlineStr"><is><t>Description</t></is></c><c r="C1" t="inlineStr"><is><t>Credit</t></is></c></row>` +
			`<row r="2"><c r="A2" s="1"><v>44884</v></c><c r="B2" t="inlineStr"><is><t>WIRE IN HOOLI INC</t></is></c><c r="C2" s="3"><v>1.234</v></c></row>` +
			`<row r="3"><c r="A3" s="2"><v>44885</v></c><c r="B3" t="inlineStr"><is><t>WIRE IN GLOBEX</t></is></c><c r="C3"><v>2</v></c></row>` +
			`</sheetData></worksheet>`,
	}
	book, err := p.workbook(zipParts(t, lo.Assign(xlsxPackageParts, parts)))
	require.NoError(t, err)
	require.Equal(t, []string{"Summary", "November USD"}, lo.Map(book.sheets, func(s bankline.StatementSheet, _ int) string { return s.Name }), "tab names in tab order")

	table, err := p.table(book.sheets, book.format, statementTableChoice{sheet: "November USD"})
	require.NoError(t, err)
	require.Equal(t, []string{"2026-11-20", "2026-11-21"}, []string{table.rows[0][0], table.rows[1][0]}, "date cells count from 1904")
	require.Equal(t, "1.2340", table.rows[0][2], "a number cell's dot is decimal even with three digits after it")
	require.Equal(t, table.headers, table.topRows[table.headerRow].Cells, "the second sheet's own rows, header included")
	require.Equal(t, table.rows[0], table.topRows[table.headerRow+1].Cells)

	rows := p.rows(statementRowsInput{table: table, mapping: p.detect(table.headers), account: "acct", defaultCurrency: "kwd"})
	require.Equal(t, []string{"1.234", "2"}, lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Amount }))
}

func TestStatementParser_DelimiterIgnoresQuotedText(t *testing.T) {
	p := &statementParser{}
	csv := "Date,Narration,Credit\n2026-11-20,\"NEFT;CR;HOOLI;INC;REF;1\",2000.00\n"
	require.Equal(t, ',', p.delimiter([]byte(csv)))
	require.Equal(t, ';', p.delimiter([]byte("Date;Narration;Credit\n2026-11-20;\"A,B,C,D\";5\n")))
}

func TestStatementParser_BoundsRows(t *testing.T) {
	p := &statementParser{}
	var csv strings.Builder
	csv.WriteString("Date,Narration,Amount\n")
	for i := 0; i <= statementMaxRows; i++ {
		csv.WriteString("2026-11-20,A,1.00\n")
	}
	_, err := p.read("big.csv", []byte(csv.String()))
	require.Error(t, err)

	wide := strings.Repeat("x,", statementMaxColumns+1) + "x\n"
	_, err = p.read("wide.csv", []byte(wide))
	require.Error(t, err)

	// A worksheet whose only row sits far past the cap is refused, not walked to the end.
	far := zipParts(t, lo.Assign(xlsxPackageParts, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="S" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1000000"><c r="A1000000"><v>1</v></c></row></sheetData></worksheet>`,
	}))
	_, err = p.read("far.xlsx", far)
	require.True(t, ierr.IsValidation(err), "%v", err)
}

func TestStatementParser_HeaderVariants(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name    string
		headers []string
		want    types.StatementMapping
	}{
		{
			name:    "HDFC",
			headers: []string{"Date", "Narration", "Chq./Ref.No.", "Value Dt", "Withdrawal Amt.", "Deposit Amt.", "Closing Balance"},
			want: types.StatementMapping{"date": "Value Dt", "narration": "Narration", "reference": "Chq./Ref.No.", "debit": "Withdrawal Amt.",
				"credit": "Deposit Amt.", "balance": "Closing Balance"},
		},
		{
			name:    "ICICI",
			headers: []string{"S No.", "Value Date", "Transaction Date", "Cheque Number", "Transaction Remarks", "Withdrawal Amount (INR )", "Deposit Amount (INR )", "Balance (INR )"},
			want: types.StatementMapping{"date": "Value Date", "narration": "Transaction Remarks", "reference": "Cheque Number",
				"debit": "Withdrawal Amount (INR )", "credit": "Deposit Amount (INR )", "balance": "Balance (INR )"},
		},
		{
			name:    "SBI",
			headers: []string{"Txn Date", "Value Date", "Description", "Ref No./Cheque No.", "Debit", "Credit", "Balance"},
			want: types.StatementMapping{"date": "Value Date", "narration": "Description", "reference": "Ref No./Cheque No.",
				"debit": "Debit", "credit": "Credit", "balance": "Balance"},
		},
		{
			name:    "Axis with Dr/Cr indicator",
			headers: []string{"Tran Date", "CHQNO", "PARTICULARS", "Amount", "DR/CR", "BAL"},
			want:    types.StatementMapping{"date": "Tran Date", "narration": "PARTICULARS", "amount": "Amount", "dr_cr": "DR/CR"},
		},
		{
			name:    "US bank",
			headers: []string{"Posting Date", "Description", "Amount", "Type", "Balance", "Check or Slip #"},
			want:    types.StatementMapping{"date": "Posting Date", "narration": "Description", "amount": "Amount", "balance": "Balance"},
		},
		{
			name:    "lower case with punctuation",
			headers: []string{"date of transaction", "remarks", "withdrawal (dr)", "deposit (cr)", "utr"},
			want:    types.StatementMapping{"date": "date of transaction", "narration": "remarks", "debit": "withdrawal (dr)", "credit": "deposit (cr)", "reference": "utr"},
		},
		{
			name:    "plain name is the payer when nothing better fits",
			headers: []string{"Date", "Name", "Description", "Credit"},
			want:    types.StatementMapping{"date": "Date", "payer": "Name", "narration": "Description", "credit": "Credit"},
		},
		{
			name:    "party name is the payer",
			headers: []string{"Date", "Party Name", "Description", "Credit"},
			want:    types.StatementMapping{"date": "Date", "payer": "Party Name", "narration": "Description", "credit": "Credit"},
		},
		{
			name:    "a payer column beats a name column",
			headers: []string{"Date", "Name", "Remitter", "Description", "Credit"},
			want:    types.StatementMapping{"date": "Date", "payer": "Remitter", "narration": "Description", "credit": "Credit"},
		},
		{
			name:    "account name is the statement's own, never the payer",
			headers: []string{"Date", "Account Name", "Description", "Credit"},
			want:    types.StatementMapping{"date": "Date", "narration": "Description", "credit": "Credit"},
		},
		{
			name:    "bank and branch names are never the payer",
			headers: []string{"Date", "Bank Name", "Branch Name", "Description", "Credit"},
			want:    types.StatementMapping{"date": "Date", "narration": "Description", "credit": "Credit"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, p.detect(tt.headers))
		})
	}

	// An unsigned amount takes its sign from the Dr/Cr column; a signed amount keeps its own.
	csv := "Tran Date,PARTICULARS,Amount,DR/CR,Currency\n2026-11-20,NEFT CR HOOLI,2000.00,CR,INR\n2026-11-21,ATM WDL,500.00,DR,INR\n" +
		"2026-11-22,ATM WDL,100.00,DR. WITHDRAWAL,INR\n2026-11-23,REVERSAL,-100.00,CR,INR\n"
	rows := statementRows(t, p, "axis.csv", []byte(csv), "acct")
	require.Equal(t, []string{"2000", "-500", "", "-100"}, lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Amount }))
	require.Equal(t, types.StatementRowStatusUnparseable, rows[2].Status, "a Dr/Cr value it cannot read is never a credit")

	// Two columns with one header: the first is read, as detection picked it.
	csv = "Date,Narration,Credit,Credit,Currency\n2026-11-20,NEFT CR HOOLI,100.00,5.00,INR\n"
	rows = statementRows(t, p, "twice.csv", []byte(csv), "acct")
	require.Equal(t, "100", rows[0].Amount)
}

// The header row picker's rows: metadata above the header, blank rows skipped but counted, cells trimmed and bounded.
func TestStatementParser_TopRows(t *testing.T) {
	p := &statementParser{}
	long := strings.Repeat("x", statementTopCellChars+50)
	// A CSV reader drops empty lines; a row of empty cells is a blank row the indexes still count.
	csv := "Bank of QA\n,,\n  Account No: 1234  ,\n , ,\nDate,Narration,Credit\n2026-11-20,  WIRE IN HOOLI INC  ," + long + "\n"
	table, err := p.read("meta.csv", []byte(csv))
	require.NoError(t, err)
	require.Equal(t, 4, table.headerRow)
	require.Equal(t, []bankline.RawRow{
		{Index: 0, Cells: []string{"Bank of QA"}},
		{Index: 2, Cells: []string{"Account No: 1234", ""}},
		{Index: 4, Cells: []string{"Date", "Narration", "Credit"}},
		{Index: 5, Cells: []string{"2026-11-20", "WIRE IN HOOLI INC", long[:statementTopCellChars]}},
	}, table.topRows)

	empty, err := p.table([]bankline.StatementSheet{{Records: [][]string{{"Date", "Credit"}}}}, statementFormatCSV, statementTableChoice{})
	require.NoError(t, err)
	require.NotNil(t, empty.topRows)
	require.Equal(t, []bankline.RawRow{{Index: 0, Cells: []string{"Date", "Credit"}}}, empty.topRows)
}

// The header row is the candidate that maps the most columns, so a summary row above the table loses.
func TestStatementParser_HeaderRowScoring(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name string
		csv  string
		want int
	}{
		{
			name: "summary row above the real header",
			csv: "Statement Date,Opening Balance,Total Amount\n2026-11-30,1000.00,5000.00\n" +
				"Txn Date,Value Date,Description,Ref No.,Debit,Credit,Balance\n2026-11-20,2026-11-20,WIRE IN HOOLI INC,UTR1,,2000.00,3000.00\n",
			want: 2,
		},
		{
			name: "a date and amount summary row loses to a header with a narration",
			csv:  "Date,Amount\n2026-11-30,5000.00\nDate,Particulars,Amount\n2026-11-20,WIRE IN HOOLI INC,2000.00\n",
			want: 2,
		},
		{
			name: "the first of two equal candidates wins",
			csv:  "Date,Narration,Credit\n2026-11-20,WIRE IN HOOLI INC,2000.00\nDate,Narration,Credit\n",
			want: 0,
		},
		{
			name: "a single header after a title",
			csv:  "Bank of QA\nDate,Narration,Credit\n2026-11-20,WIRE IN HOOLI INC,2000.00\n",
			want: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table, err := p.read("s.csv", []byte(tt.csv))
			require.NoError(t, err)
			require.Equal(t, tt.want, table.headerRow)
		})
	}
}

func TestStatementParser_FindsTheHeaderAfterALongPreamble(t *testing.T) {
	p := &statementParser{}
	var csv strings.Builder
	for i := 0; i < 45; i++ {
		csv.WriteString(fmt.Sprintf("Statement line %d of the bank's title block\n", i))
	}
	csv.WriteString("Txn Date,Description,Credit\n2026-11-20,WIRE IN HOOLI INC,2000.00\n")
	table, err := p.read("long.csv", []byte(csv.String()))
	require.NoError(t, err)
	require.Equal(t, []string{"Txn Date", "Description", "Credit"}, table.headers)
	require.Equal(t, 45, table.headerRow)
	require.Len(t, table.preamble, 45)
	require.Len(t, table.topRows, 47, "the picker shows every row detection searches, here the whole file")
	require.Equal(t, bankline.RawRow{Index: 0, Cells: []string{"Statement line 0 of the bank's title block"}}, table.topRows[0])
	require.Equal(t, 19, table.topRows[19].Index)
	require.Equal(t, 45, table.topRows[45].Index, "the detected header row is one the person can pick")
}

func TestStatementParser_UsesTheSheetThatHoldsTheTable(t *testing.T) {
	p := &statementParser{}
	sheets := []bankline.StatementSheet{
		{Name: "Summary", Records: [][]string{{"Account summary"}, {"Opening balance", "1000"}}},
		{Name: "Transactions", Records: [][]string{{"Date", "Description", "Credit"}, {"2026-11-20", "WIRE IN HOOLI INC", "2000"}}},
	}
	table, err := p.table(sheets, statementFormatXLSX, statementTableChoice{})
	require.NoError(t, err)
	require.Equal(t, "Transactions", table.sheet)
	require.Equal(t, 0, table.headerRow)
	require.Equal(t, []bankline.RawRow{{Index: 0, Cells: []string{"Date", "Description", "Credit"}}, {Index: 1, Cells: []string{"2026-11-20", "WIRE IN HOOLI INC", "2000"}}},
		table.topRows, "the rows of the sheet the table came from, the second one here")

	// A person can pick the sheet and header row.
	table, err = p.table(sheets, statementFormatXLSX, statementTableChoice{sheet: "Summary", headerRow: lo.ToPtr(1)})
	require.NoError(t, err)
	require.Equal(t, []string{"Opening balance", "1000"}, table.headers)
	require.Equal(t, []bankline.RawRow{{Index: 0, Cells: []string{"Account summary"}}, {Index: 1, Cells: []string{"Opening balance", "1000"}}},
		table.topRows, "a chosen sheet and header show the same rows as a detected one")
	_, err = p.table(sheets, statementFormatXLSX, statementTableChoice{sheet: "Missing"})
	require.Error(t, err)
	_, err = p.table(sheets, statementFormatXLSX, statementTableChoice{sheet: "Summary", headerRow: lo.ToPtr(9)})
	require.Error(t, err)
}

func TestStatementParser_DetectsTheBankAccount(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name     string
		preamble [][]string
		file     string
		want     bankline.DetectedBankAccount
	}{
		{
			name:     "HDFC title block",
			preamble: [][]string{{"HDFC BANK Ltd."}, {"Account Branch : MUMBAI"}, {"Account No :50100123456789", "", "IFSC : HDFC0001234"}},
			want:     bankline.DetectedBankAccount{Label: "Account XXXX6789", AccountNumberMasked: "XXXX6789", Source: types.BankAccountSourceStatement, Number: "50100123456789"},
		},
		{
			name:     "ICICI title block",
			preamble: [][]string{{"DETAILED STATEMENT"}, {"Account Number: 001234567890 ( INR ) - SAMPLE NAME"}},
			want:     bankline.DetectedBankAccount{Label: "Account XXXX7890", AccountNumberMasked: "XXXX7890", Source: types.BankAccountSourceStatement, Number: "001234567890"},
		},
		{
			name:     "SBI title block",
			preamble: [][]string{{"Account Name", ":", "ACME PVT LTD"}, {"Account Number", ":", "00000012345678901"}, {"IFS Code", ":", "SBIN0001234"}},
			want:     bankline.DetectedBankAccount{Label: "Account XXXX8901", AccountNumberMasked: "XXXX8901", Source: types.BankAccountSourceStatement, Number: "00000012345678901"},
		},
		{
			name:     "IBAN",
			preamble: [][]string{{"Deutsche Bank AG"}, {"IBAN: DE89 3704 0044 0532 0130 00"}},
			want:     bankline.DetectedBankAccount{Label: "Account XXXX3000", AccountNumberMasked: "XXXX3000", Source: types.BankAccountSourceStatement, Number: "DE89370400440532013000"},
		},
		{
			name:     "US bank, number ending",
			preamble: [][]string{{"JPMorgan Chase Bank, N.A."}, {"Account Number ending 1234"}},
			want:     bankline.DetectedBankAccount{Label: "Account XXXX1234", AccountNumberMasked: "XXXX1234", Source: types.BankAccountSourceStatement, Number: "1234"},
		},
		{
			name:     "masked number",
			preamble: [][]string{{"Statement for XXXXXXXX4321"}},
			want:     bankline.DetectedBankAccount{Label: "Account XXXX4321", AccountNumberMasked: "XXXX4321", Source: types.BankAccountSourceStatement, Number: "XXXX4321"},
		},
		{
			name: "file name with the number",
			file: "HDFC_50100123456789_Nov.xls",
			want: bankline.DetectedBankAccount{Label: "Account XXXX6789", AccountNumberMasked: "XXXX6789", Source: types.BankAccountSourceFilename, Number: "50100123456789"},
		},
		{
			name: "a dated file name has no account number",
			file: "statement_2026_20261130.csv",
			want: bankline.DetectedBankAccount{Source: types.BankAccountSourceNone},
		},
		{
			name: "file name with an account marker",
			file: "acct-1234 nov.csv",
			want: bankline.DetectedBankAccount{Label: "Account XXXX1234", AccountNumberMasked: "XXXX1234", Source: types.BankAccountSourceFilename, Number: "1234"},
		},
		{
			name: "a file name's words never name an account",
			file: "acme-ops-current.csv",
			want: bankline.DetectedBankAccount{Source: types.BankAccountSourceNone},
		},
		{
			name: "an export's date and time stamp is not an account number",
			file: "Acct Statement_2562_27112026_23.39.48.xls",
			want: bankline.DetectedBankAccount{Source: types.BankAccountSourceNone},
		},
		{
			name: "a timestamp run is not an account number",
			file: "open invoices 20261209153012.csv",
			want: bankline.DetectedBankAccount{Source: types.BankAccountSourceNone},
		},
		{
			name: "nothing to go on",
			file: "statement.csv",
			want: bankline.DetectedBankAccount{Source: types.BankAccountSourceNone},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := &statementTable{headers: []string{"Date", "Narration", "Credit"}, preamble: tt.preamble}
			got := p.detectBankAccount(table, p.detect(table.headers), lo.CoalesceOrEmpty(tt.file, "statement.csv"))
			require.Equal(t, tt.want, got)
		})
	}

	// An account number column, when the title block says nothing.
	table := &statementTable{headers: []string{"Account Number", "Date", "Narration", "Credit"}, rows: [][]string{{"50100123456789", "2026-11-20", "X", "1"}}}
	got := p.detectBankAccount(table, p.detect(table.headers), "statement.csv")
	require.Equal(t, bankline.DetectedBankAccount{Label: "Account XXXX6789", AccountNumberMasked: "XXXX6789", Source: types.BankAccountSourceColumn, Number: "50100123456789"}, got)
}

func TestStatementParser_DetectsTheCurrency(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name     string
		preamble [][]string
		want     string
	}{
		{"currency header", [][]string{{"Currency : INR"}}, "inr"},
		{"ICICI account line", [][]string{{"Account Number: 001234567890 ( INR ) - SAMPLE"}}, "inr"},
		{"an unknown code is not a currency", [][]string{{"Currency : ZZZ"}}, ""},
		{"nothing", [][]string{{"Statement"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := &statementTable{headers: []string{"Date", "Narration", "Credit"}, preamble: tt.preamble, rows: [][]string{{"2026-11-20", "X", "$1.00"}}}
			require.Equal(t, tt.want, p.detectCurrency(table))
		})
	}
}

// Each row takes its own currency: its currency cell, else a symbol or code in its own amount, else the statement's
// currency (the title block's, else the request's); a row with none of them is unparseable.
func TestStatementParser_CurrencyPerRow(t *testing.T) {
	p := &statementParser{}
	read := func(headers []string, rows [][]string, statementCurrency string) []bankline.StatementRow {
		table := &statementTable{headers: headers, rows: rows}
		return p.rows(statementRowsInput{table: table, mapping: p.detect(headers), account: "acct", defaultCurrency: statementCurrency, dateOrder: types.StatementDateOrderDayFirst})
	}
	currencies := func(rows []bankline.StatementRow) []string {
		return lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Currency })
	}

	mixed := [][]string{{"20/11/2026", "WIRE A", "₹1,18,000"}, {"21/11/2026", "WIRE B", "$1,200"}, {"22/11/2026", "WIRE C", "₹50,000"}, {"23/11/2026", "WIRE D", "75.00"}}
	rows := read([]string{"Date", "Narration", "Credit"}, mixed, "eur")
	require.Equal(t, []string{"inr", "usd", "inr", "eur"}, currencies(rows))
	require.Equal(t, []string{"118000", "1200", "50000", "75"}, lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Amount }))

	rows = read([]string{"Date", "Narration", "Credit", "Currency"}, [][]string{{"20/11/2026", "X", "$5", "GBP"}, {"21/11/2026", "X", "INR 7", ""}}, "")
	require.Equal(t, []string{"gbp", "inr"}, currencies(rows), "a currency cell wins over a symbol; an ISO code in the amount counts")

	rows = read([]string{"Date", "Narration", "Credit", "Debit"}, [][]string{
		{"20/11/2026", "X", "12.00", "USD 0.00"}, {"21/11/2026", "X", "", "GBP 5.00"}, {"22/11/2026", "X", "$12.00 CAD", ""},
	}, "eur")
	require.Equal(t, []string{"eur", "gbp", "cad"}, currencies(rows), "only the cell the amount came from counts; its code wins over a symbol")

	rows = read([]string{"Date", "Narration", "Credit"}, [][]string{{"20/11/2026", "X", "C$ 12.00"}, {"21/11/2026", "X", "12.00"}}, "")
	require.Equal(t, []types.StatementRowStatus{types.StatementRowStatusUnparseable, types.StatementRowStatusUnparseable},
		lo.Map(rows, func(r bankline.StatementRow, _ int) types.StatementRowStatus { return r.Status }))
	require.Equal(t, `unreadable amount "C$ 12.00"`, rows[0].Error, "another country's dollar is not usd")
	require.Equal(t, "no currency", rows[1].Error)
}

func TestStatementParser_LegacyAndDisguisedFormats(t *testing.T) {
	p := &statementParser{}
	read := func(name string, data []byte) (*statementTable, statementFormat) {
		book, err := p.workbook(data)
		require.NoError(t, err, name)
		table, err := p.table(book.sheets, book.format, statementTableChoice{})
		require.NoError(t, err, name)
		return table, book.format
	}

	t.Run("only CSV and .xlsx are read; the console converts the rest", func(t *testing.T) {
		html := `<html><body><table><tr><th>Txn Date</th><th>Narration</th><th>Deposit Amt.</th></tr>
<tr><td>20/11/2026</td><td>WIRE IN HOOLI INC</td><td>2,000.00</td></tr></table></body></html>`
		xmlss := `<?xml version="1.0"?><Workbook xmlns="urn:schemas-microsoft-com:office:spreadsheet">
<Worksheet ss:Name="Transactions"><Table><Row><Cell><Data ss:Type="String">Value Date</Data></Cell></Row></Table></Worksheet></Workbook>`
		corrupt := append(append([]byte{}, ole2Magic...), bytes.Repeat([]byte{0xFF}, 2048)...)
		for name, data := range map[string][]byte{
			"html table": []byte(html), "html after a BOM and blank lines": []byte("\xef\xbb\xbf\r\n  " + html),
			"xml spreadsheet": []byte(xmlss), "legacy binary .xls": ole2Magic, "corrupt legacy .xls": corrupt,
		} {
			_, err := p.workbook(data)
			require.True(t, ierr.IsValidation(err), "%s: %v", name, err)
			require.Equal(t, "This file isn't CSV or .xlsx. Upload it from the console, which converts it, or save it as .xlsx or CSV.",
				cerrors.FlattenHints(err), name)
		}
	})

	t.Run("XLSX saved as .xls", func(t *testing.T) {
		data := buildXLSX(t, [][]xlsxCell{{{"A1", "s", "Date"}, {"B1", "s", "Description"}, {"C1", "s", "Credit"}}, {{"A2", "", "46346"}, {"B2", "s", "X"}, {"C2", "", "5"}}})
		_, format := read("statement.xls", data)
		require.Equal(t, statementFormatXLSX, format)
	})
}

func TestStatementParser_DrCrIndicatorColumns(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name   string
		header string
		values []string
		want   string
	}{
		{"Cr/Dr", "Cr/Dr", []string{"CR", "DR"}, "Cr/Dr"},
		{"Dr/Cr", "Dr/Cr", []string{"DR", "CR"}, "Dr/Cr"},
		{"CR/DR upper case", "CR/DR", []string{"CR", "CR"}, "CR/DR"},
		{"Txn Type with CR/DR values", "Txn Type", []string{"CR", "DR", "CR"}, "Txn Type"},
		{"Type with C/D values", "Type", []string{"C", "D", "c.", ""}, "Type"},
		{"Type with credit/debit words", "Type", []string{"Credit", "Debit"}, "Type"},
		{"Debit/Credit is an indicator, not the credit column", "Debit/Credit", []string{"Credit", "Debit"}, "Debit/Credit"},
		{"Type with rails is not a Dr/Cr column", "Type", []string{"NEFT", "UPI", "IMPS"}, ""},
		{"Txn Type with rails is not a Dr/Cr column", "Txn Type", []string{"NEFT", "CR", "UPI", "ATM"}, ""},
		{"empty Type column", "Type", []string{"", ""}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := &statementTable{headers: []string{"Date", "Narration", "Amount", tt.header}}
			for i, v := range tt.values {
				table.rows = append(table.rows, []string{"2026-11-2" + strconv.Itoa(i), "X", "100.00", v})
			}
			require.Equal(t, tt.want, p.detectColumns(table)[types.StatementColumnDrCr])
		})
	}

	// Without a signed amount column there is nothing to sign, so a Type column stays unmapped.
	table := &statementTable{headers: []string{"Date", "Narration", "Credit", "Type"}, rows: [][]string{{"2026-11-20", "X", "1", "CR"}}}
	require.Empty(t, p.detectColumns(table)[types.StatementColumnDrCr])

	// The indicator signs the amount.
	csv := "Date,Narration,Amount,Type,Currency\n2026-11-20,NEFT CR HOOLI,2000.00,C,INR\n2026-11-21,ATM WDL,500.00,D,INR\n"
	rows := statementRows(t, p, "type.csv", []byte(csv), "acct")
	require.Equal(t, []string{"2000", "-500"}, lo.Map(rows, func(r bankline.StatementRow, _ int) string { return r.Amount }))
}

func TestStatementParser_CurrencyCode(t *testing.T) {
	p := &statementParser{}
	tests := []struct{ cell, want string }{
		{"USD", "usd"}, {" inr ", "inr"}, {"₹", "inr"}, {"Rs.", "inr"}, {"US$", "usd"}, {"€", "eur"}, {"Dollars", "dollars"},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, p.currencyCode(tt.cell), tt.cell)
	}
}

// A huge cell is cut when read, and the narration and currency scans stay linear, so no cell makes reading slow.
func TestStatementParser_LongCellsReadFast(t *testing.T) {
	p := &statementParser{}
	hyphens := strings.Repeat("AB-", 70_000)
	dollars := strings.Repeat("a $", 70_000)
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"a long cell is cut to the cap", func(t *testing.T) {
			table, err := p.read("a.csv", []byte("Date,Narration,Credit\n2026-11-20,"+hyphens+",\""+dollars+"\"\n"))
			require.NoError(t, err)
			for _, cell := range table.rows[0] {
				require.LessOrEqual(t, len([]rune(cell)), types.MaxBankStatementCellRunes)
			}
		}},
		{"a long hyphenated narration", func(t *testing.T) { p.keepHyphenatedWords(hyphens) }},
		{"a long amount of dollar signs", func(t *testing.T) { require.True(t, p.hasCurrencySymbol(dollars+" $5", "$")) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			tt.run(t)
			require.Less(t, time.Since(start), time.Second)
		})
	}
}

func TestStatementParser_RefusesMalformedAmounts(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		text string
		want string
	}{
		{"INR 1,234.00", "1234"},
		{"$1,200", "1200"},
		{"US$1,200.50", "1200.5"},
		{"1,18,000.00 Cr", "118000"},
		{"Rs. 500", "500"},
		{"500.00 DR", "-500"},
		{"12abc", ""},
		{"1E3", ""},
		{"1,,234", ""},
		{"1,234,,567.00", ""},
		{"C$ 12.00", ""},
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			got, err := p.parseAmount(tt.text, '.')
			if tt.want == "" {
				require.True(t, ierr.IsValidation(err), "%q read as %s", tt.text, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.String())
		})
	}
}

func TestStatementParser_IdempotencyKeyFieldsCannotShift(t *testing.T) {
	p := &statementParser{}
	date := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		a, b bankline.StatementRow
	}{
		{"narration into balance", bankline.StatementRow{ValueDate: &date, Amount: "1", Narration: "X|Y", Balance: "1"},
			bankline.StatementRow{ValueDate: &date, Amount: "1", Narration: "X", Balance: "Y|1"}},
		{"amount into currency", bankline.StatementRow{ValueDate: &date, Amount: "1|usd", Currency: ""},
			bankline.StatementRow{ValueDate: &date, Amount: "1", Currency: "usd"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotEqual(t, p.idempotencyKeyBase("acct", tt.a), p.idempotencyKeyBase("acct", tt.b))
		})
	}
}

func TestStatementParser_OnlyRealDatesVoteOnDateOrder(t *testing.T) {
	p := &statementParser{}
	tests := []struct {
		name          string
		dates         []string
		want          types.StatementDateOrder
		wantAmbiguous bool
	}{
		{"a day past the month's end is no date month first", []string{"04/31/2026", "05/06/2026"}, types.StatementDateOrderDayFirst, true},
		{"30 February is no date day first", []string{"30/02/2026", "05/06/2026"}, types.StatementDateOrderDayFirst, true},
		{"a real day above 12 still votes", []string{"13/02/2026", "05/06/2026"}, types.StatementDateOrderDayFirst, false},
		{"a real month-first date still votes", []string{"02/29/2024", "05/06/2026"}, types.StatementDateOrderMonthFirst, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := []string{"Date", "Narration", "Credit"}
			table := &statementTable{headers: headers, rows: lo.Map(tt.dates, func(d string, _ int) []string { return []string{d, "X", "1.00"} })}
			order, ambiguous := p.detectDateOrder(table, p.detect(headers))
			require.Equal(t, tt.want, order)
			require.Equal(t, tt.wantAmbiguous, ambiguous)
		})
	}
}

func TestStatementParser_EmptyMappingValueBindsNoColumn(t *testing.T) {
	p := &statementParser{}
	headers := []string{"Date", "Narration", "Credit", ""}
	table := &statementTable{headers: headers, rows: [][]string{{"2026-11-20", "WIRE IN HOOLI INC", "1.00", "UNNAMED COLUMN"}}}
	tests := []struct {
		name   string
		column types.StatementColumn
	}{
		{"payer", types.StatementColumnPayer},
		{"reference", types.StatementColumnReference},
		{"transaction id", types.StatementColumnTxnID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapping := types.StatementMapping{types.StatementColumnDate: "Date", types.StatementColumnNarration: "Narration",
				types.StatementColumnCredit: "Credit", tt.column: ""}
			require.NoError(t, p.validate(headers, mapping))
			require.Empty(t, p.columns(table, mapping).cell(table.rows[0], tt.column))
		})
	}
}

func TestStatementParser_RefusesUnknownMappingColumn(t *testing.T) {
	p := &statementParser{}
	headers := []string{"Date", "Narration", "Credit"}
	mapping := types.StatementMapping{types.StatementColumnDate: "Date", types.StatementColumnNarration: "Narration",
		types.StatementColumnCredit: "Credit", "nickname": "Narration"}
	require.True(t, ierr.IsValidation(p.validate(headers, mapping)))
}
