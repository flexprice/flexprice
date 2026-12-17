package banktransaction

import (
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

var (
	// accountNumberPattern is a labelled account number: "Account No :50100123456789", "A/C No. XXXX1234",
	// "Account Number ending 1234", "Acct # ****5678".
	accountNumberPattern = regexp.MustCompile(`(?i)\b(?:account|a/c|acct)\.?\s*(?:no\.?|number|num|#)?\s*(?:ending(?:\s+in)?|ending\s+with)?\s*[:#.\-]*\s*([X*•x\d][X*•x\d \-]{3,})`)
	// ibanPattern is an IBAN, spaces allowed: "DE89 3704 0044 0532 0130 00".
	ibanPattern = regexp.MustCompile(`(?i)\biban\b\s*[:.\-]?\s*([A-Z]{2}\d{2}(?:\s?[A-Z0-9]){11,30})`)
	// maskedNumberPattern is an account number shown masked: "XXXXXX1234", "****1234", "••1234".
	maskedNumberPattern = regexp.MustCompile(`(?i)(?:x{2,}|\*{2,}|•{2,})\s?(\d{4})\b`)
	// currencyHeaderPattern is a currency named in the title block: "Currency: INR", "Account currency - USD", "( INR )".
	currencyHeaderPattern = regexp.MustCompile(`(?i)\bcurrency\b[^A-Za-z]{0,5}([A-Z]{3})\b|\(\s*([A-Z]{3})\s*\)`)
	// isoAmountPattern is an ISO code written with an amount: "INR 1,234.00", "1,234.00 USD".
	isoAmountPattern = regexp.MustCompile(`\b([A-Z]{3})\s*[\d(]|[\d)]\s*([A-Z]{3})\b`)
	// fileAccountPattern is an account number in a file name: "HDFC_50100123456789_Nov", "acct-1234".
	fileAccountPattern = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:account|acct|acc|ac)[\s_\-#.:]*(?:no[\s_\-#.:]*)?(\d{4,})|(?:^|\D)(\d{9,})(?:\D|$)`)
)

// currencySymbols maps symbols seen in amounts to currencies.
var currencySymbols = map[string]string{"₹": "INR", "€": "EUR", "£": "GBP", "¥": "JPY", "$": "USD"}

// hasCurrencySymbol reports the symbol standing alone or as "US$": "C$", "A$" or "HK$" is another dollar.
func (p *statementParser) hasCurrencySymbol(cell, symbol string) bool {
	if symbol != "$" {
		return strings.Contains(cell, symbol)
	}
	for i := strings.Index(cell, "$"); i >= 0; i = p.nextIndex(cell, "$", i) {
		// Only the few characters before the "$" can make it another country's dollar ("HK $"), so only they are read.
		before := strings.ToUpper(strings.TrimRightFunc(cell[max(0, i-8):i], unicode.IsSpace))
		if before == "" || !unicode.IsLetter(rune(before[len(before)-1])) || strings.HasSuffix(before, "US") {
			return true
		}
	}
	return false
}

func (p *statementParser) nextIndex(s, sub string, after int) int {
	next := strings.Index(s[after+len(sub):], sub)
	if next < 0 {
		return -1
	}
	return after + len(sub) + next
}

// detectBankAccount reads the account a statement belongs to: from its title block (an IBAN, a labelled account
// number or a masked number), else from an account column, else from an account number in the file name. The file
// name's words never name an account: with no number, Source is NONE.
func (p *statementParser) detectBankAccount(table *statementTable, mapping types.StatementMapping, fileName string) bankline.DetectedBankAccount {
	lines := lo.Map(table.preamble, func(row []string, _ int) string { return strings.Join(row, " ") })
	if number := p.accountNumber(lines); number != "" {
		return p.account(number, types.BankAccountSourceStatement)
	}
	if header := mapping[types.StatementColumnAccount]; header != "" {
		cols := p.columns(table, mapping)
		for _, raw := range table.rows {
			if number := p.normalizeAccountNumber(cols.cell(raw, types.StatementColumnAccount)); number != "" {
				return p.account(number, types.BankAccountSourceColumn)
			}
		}
	}

	base := strings.TrimSuffix(path.Base(strings.ReplaceAll(fileName, `\`, "/")), path.Ext(fileName))
	if number := p.fileAccountNumber(base); number != "" {
		return p.account(number, types.BankAccountSourceFilename)
	}
	return bankline.DetectedBankAccount{Source: types.BankAccountSourceNone}
}

func (p *statementParser) account(number string, source types.BankAccountSource) bankline.DetectedBankAccount {
	masked := "XXXX" + number[len(number)-4:]
	return bankline.DetectedBankAccount{Label: "Account " + masked, AccountNumberMasked: masked, Source: source, Number: number}
}

// accountNumber finds the account number written in the title block, normalized.
func (p *statementParser) accountNumber(lines []string) string {
	for _, line := range lines {
		if match := ibanPattern.FindStringSubmatch(line); match != nil {
			if iban := strings.ToUpper(strings.ReplaceAll(match[1], " ", "")); len(iban) >= 4 {
				return iban
			}
		}
	}
	for _, line := range lines {
		if match := accountNumberPattern.FindStringSubmatch(line); match != nil {
			if number := p.normalizeAccountNumber(match[1]); number != "" {
				return number
			}
		}
	}
	for _, line := range lines {
		if match := maskedNumberPattern.FindStringSubmatch(line); match != nil {
			return "XXXX" + match[1]
		}
	}
	return ""
}

// fileAccountNumber is an account number in a file name: a run of 9 or more digits, or digits after an account
// marker or a mask ("acct_1234", "XXXX1234"). Dates and years ("statement_2026", "20261130") are not account numbers.
func (p *statementParser) fileAccountNumber(base string) string {
	if match := maskedNumberPattern.FindStringSubmatch(base); match != nil {
		return "XXXX" + match[1]
	}
	if match := fileAccountPattern.FindStringSubmatch(base); match != nil {
		if match[1] == "" && p.isDateStamp(match[2]) {
			return ""
		}
		return p.normalizeAccountNumber(lo.CoalesceOrEmpty(match[1], match[2]))
	}
	return ""
}

// isDateStamp reports a digit run that starts with a date, as exports name files: "20261209", "271120262339".
func (p *statementParser) isDateStamp(digits string) bool {
	if len(digits) < 8 {
		return false
	}
	for _, layout := range []string{"20060102", "02012006"} {
		if t, err := time.Parse(layout, digits[:8]); err == nil && t.Year() >= 1990 && t.Year() <= 2099 {
			return true
		}
	}
	return false
}

// normalizeAccountNumber keeps an account number's digits, with any masked digits as X ("**** 5678" → "XXXX5678");
// "" when it ends in fewer than four digits.
func (p *statementParser) normalizeAccountNumber(text string) string {
	number := strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9':
			return r
		case r == 'x' || r == 'X' || r == '*' || r == '•':
			return 'X'
		}
		return -1
	}, text)
	digits := strings.TrimLeft(number, "X")
	if len(digits) < 4 || strings.Contains(digits, "X") {
		return ""
	}
	return number
}

// detectCurrency reads the currency written in the statement's title block ("Currency: INR") as a lower-case code. A row
// with no currency of its own takes it; "" leaves the fallback to the caller.
func (p *statementParser) detectCurrency(table *statementTable) string {
	for _, row := range table.preamble {
		if match := currencyHeaderPattern.FindStringSubmatch(strings.Join(row, " ")); match != nil {
			code := lo.CoalesceOrEmpty(match[1], match[2])
			if p.knownCurrency(code) {
				return strings.ToLower(code)
			}
		}
	}
	return ""
}

// rowCurrency is the currency a row states itself: its currency cell, else an ISO code or symbol written in the cell
// its amount came from ("1,200 CAD", "$1,200"); the code wins over a symbol ("$12.00 CAD" is cad). amount is the
// row's read amount: positive came from the credit cell, otherwise from the debit cell. "" leaves the row to the
// statement's currency.
func (p *statementParser) rowCurrency(cols statementColumns, raw []string, amount decimal.Decimal) string {
	if cell := cols.cell(raw, types.StatementColumnCurrency); cell != "" {
		return p.currencyCode(cell)
	}
	cell := cols.cell(raw, types.StatementColumnAmount)
	if credit, debit := cols.cell(raw, types.StatementColumnCredit), cols.cell(raw, types.StatementColumnDebit); credit != "" || debit != "" {
		cell = lo.Ternary(amount.IsPositive(), credit, debit)
	}
	if match := isoAmountPattern.FindStringSubmatch(cell); match != nil {
		if code := lo.CoalesceOrEmpty(match[1], match[2]); p.knownCurrency(code) {
			return strings.ToLower(code)
		}
	}
	symbols := lo.Keys(currencySymbols)
	sort.Strings(symbols)
	for _, symbol := range symbols {
		if p.hasCurrencySymbol(cell, symbol) {
			return strings.ToLower(currencySymbols[symbol])
		}
	}
	return ""
}

// currencyAliases are how statements write a currency other than its ISO code or symbol.
var currencyAliases = map[string]string{"RS": "inr", "RS.": "inr", "RUPEES": "inr", "US$": "usd"}

// currencyCode reads a currency cell as a lower-case code: an ISO code, a symbol or an alias. Anything else is
// returned lower-cased, for the row to report as unknown.
func (p *statementParser) currencyCode(cell string) string {
	text := strings.ToUpper(strings.TrimSpace(cell))
	if code, ok := currencyAliases[text]; ok {
		return code
	}
	if code, ok := currencySymbols[text]; ok {
		return strings.ToLower(code)
	}
	return strings.ToLower(text)
}

// knownCurrency is a currency code Flexprice has a configuration for.
func (p *statementParser) knownCurrency(code string) bool {
	_, ok := types.CURRENCY_CONFIG[strings.ToLower(code)]
	return ok
}
