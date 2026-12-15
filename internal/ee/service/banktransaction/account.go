package banktransaction

import (
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"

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
	// ifscPattern and swiftPattern name the bank: "HDFC0001234", "SBIN0000123"; "CHASUS33".
	ifscPattern  = regexp.MustCompile(`\b([A-Z]{4})0[A-Z0-9]{6}\b`)
	swiftPattern = regexp.MustCompile(`(?i)\b(?:swift|bic)(?:\s*code)?\s*[:.\-]?\s*([A-Z]{4})[A-Z]{2}[A-Z0-9]{2}(?:[A-Z0-9]{3})?\b`)
	// currencyHeaderPattern is a currency named in the title block: "Currency: INR", "Account currency - USD", "( INR )".
	currencyHeaderPattern = regexp.MustCompile(`(?i)\bcurrency\b[^A-Za-z]{0,5}([A-Z]{3})\b|\(\s*([A-Z]{3})\s*\)`)
	// isoAmountPattern is an ISO code written with an amount: "INR 1,234.00", "1,234.00 USD".
	isoAmountPattern = regexp.MustCompile(`\b([A-Z]{3})\s*[\d(]|[\d)]\s*([A-Z]{3})\b`)
	// fileAccountPattern is an account number in a file name: "HDFC_50100123456789_Nov", "acct-1234".
	fileAccountPattern = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:account|acct|acc|ac)[\s_\-#.:]*(?:no[\s_\-#.:]*)?(\d{4,})|(?:^|\D)(\d{9,})(?:\D|$)`)
)

// bankNames maps IFSC and SWIFT bank codes, and names seen in title blocks, to a bank's display name.
var bankNames = []struct {
	code, name string
	words      []string
}{
	{"HDFC", "HDFC Bank", []string{"HDFC BANK", "HDFC"}},
	{"ICIC", "ICICI Bank", []string{"ICICI BANK", "ICICI"}},
	{"SBIN", "State Bank of India", []string{"STATE BANK OF INDIA", "SBI"}},
	{"UTIB", "Axis Bank", []string{"AXIS BANK"}},
	{"KKBK", "Kotak Mahindra Bank", []string{"KOTAK MAHINDRA", "KOTAK"}},
	{"YESB", "Yes Bank", []string{"YES BANK"}},
	{"INDB", "IndusInd Bank", []string{"INDUSIND"}},
	{"IDFB", "IDFC First Bank", []string{"IDFC FIRST", "IDFC"}},
	{"PUNB", "Punjab National Bank", []string{"PUNJAB NATIONAL BANK"}},
	{"BARB", "Bank of Baroda", []string{"BANK OF BARODA"}},
	{"CHAS", "JPMorgan Chase", []string{"JPMORGAN CHASE", "CHASE"}},
	{"BOFA", "Bank of America", []string{"BANK OF AMERICA"}},
	{"WFBI", "Wells Fargo", []string{"WELLS FARGO"}},
	{"CITI", "Citibank", []string{"CITIBANK", "CITI BANK"}},
	{"HSBC", "HSBC", []string{"HSBC"}},
	{"BARC", "Barclays", []string{"BARCLAYS"}},
	{"SVBK", "Silicon Valley Bank", []string{"SILICON VALLEY BANK"}},
	{"DEUT", "Deutsche Bank", []string{"DEUTSCHE BANK"}},
}

// currencySymbols maps symbols seen in amounts to currencies.
var currencySymbols = map[string]string{"₹": "INR", "€": "EUR", "£": "GBP", "¥": "JPY", "$": "USD"}

// hasCurrencySymbol reports the symbol standing alone or as "US$": "C$", "A$" or "HK$" is another dollar.
func (p *statementParser) hasCurrencySymbol(cell, symbol string) bool {
	if symbol != "$" {
		return strings.Contains(cell, symbol)
	}
	for i := strings.Index(cell, "$"); i >= 0; i = p.nextIndex(cell, "$", i) {
		before := strings.ToUpper(strings.TrimRightFunc(cell[:i], unicode.IsSpace))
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

// detectBankAccount reads the account a statement belongs to: from its title block (a labelled account number, an
// IBAN or a masked number, with the bank from a name, IFSC or SWIFT code), else from an account column, else from
// an account number in the file name. The file name's words never name an account: with no number, Source is NONE.
func (p *statementParser) detectBankAccount(table *statementTable, mapping types.StatementMapping, fileName string) bankline.DetectedBankAccount {
	lines := lo.Map(table.preamble, func(row []string, _ int) string { return strings.Join(row, " ") })
	bank := p.bankName(lines)

	if number := p.accountNumber(lines); number != "" {
		return p.account(number, bank, types.BankAccountSourceStatement)
	}
	if header := mapping[types.StatementColumnAccount]; header != "" {
		cols := p.columns(table, mapping)
		for _, raw := range table.rows {
			if number := p.normalizeAccountNumber(cols.cell(raw, types.StatementColumnAccount)); number != "" {
				return p.account(number, bank, types.BankAccountSourceColumn)
			}
		}
	}

	base := strings.TrimSuffix(path.Base(strings.ReplaceAll(fileName, `\`, "/")), path.Ext(fileName))
	if number := p.fileAccountNumber(base); number != "" {
		return p.account(number, lo.CoalesceOrEmpty(bank, p.bankName([]string{base})), types.BankAccountSourceFilename)
	}
	return bankline.DetectedBankAccount{BankName: bank, Source: types.BankAccountSourceNone}
}

func (p *statementParser) account(number, bank string, source types.BankAccountSource) bankline.DetectedBankAccount {
	masked := "XXXX" + number[len(number)-4:]
	return bankline.DetectedBankAccount{
		Label:               lo.CoalesceOrEmpty(bank, "Account") + " " + masked,
		AccountNumberMasked: masked,
		BankName:            bank,
		Source:              source,
		Number:              number,
	}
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

// bankName names the bank from an IFSC or SWIFT code in the title block, else from a bank name written in it.
func (p *statementParser) bankName(lines []string) string {
	byCode := lo.SliceToMap(bankNames, func(b struct {
		code, name string
		words      []string
	}) (string, string) {
		return b.code, b.name
	})
	for _, line := range lines {
		if match := ifscPattern.FindStringSubmatch(line); match != nil && byCode[match[1]] != "" {
			return byCode[match[1]]
		}
		if match := swiftPattern.FindStringSubmatch(line); match != nil && byCode[strings.ToUpper(match[1])] != "" {
			return byCode[strings.ToUpper(match[1])]
		}
	}
	text := " " + strings.ToUpper(strings.Join(lines, " ")) + " "
	for _, bank := range bankNames {
		for _, word := range bank.words {
			if regexp.MustCompile(`[^A-Z]` + regexp.QuoteMeta(word) + `[^A-Z]`).MatchString(text) {
				return bank.name
			}
		}
	}
	return ""
}

// detectCurrency reads the statement's currency: a currency column, else a currency in the title block, else a
// symbol or ISO code written with the amounts. NONE leaves the fallback to the caller.
func (p *statementParser) detectCurrency(table *statementTable, mapping types.StatementMapping) bankline.DetectedCurrency {
	cols := p.columns(table, mapping)
	if mapping[types.StatementColumnCurrency] != "" {
		counts := map[string]int{}
		for _, raw := range table.rows {
			if c := p.currencyCode(cols.cell(raw, types.StatementColumnCurrency)); p.knownCurrency(c) {
				counts[strings.ToUpper(c)]++
			}
		}
		if len(counts) > 0 {
			return bankline.DetectedCurrency{Value: strings.ToLower(p.mostCommon(counts)), Source: types.CurrencySourceColumn}
		}
	}

	for _, row := range table.preamble {
		if match := currencyHeaderPattern.FindStringSubmatch(strings.Join(row, " ")); match != nil {
			code := lo.CoalesceOrEmpty(match[1], match[2])
			if p.knownCurrency(code) {
				return bankline.DetectedCurrency{Value: strings.ToLower(code), Source: types.CurrencySourceHeader}
			}
		}
	}

	if counts := p.amountCurrencies(table, cols); len(counts) > 0 {
		return bankline.DetectedCurrency{Value: strings.ToLower(p.mostCommon(counts)), Source: types.CurrencySourceSymbol}
	}
	return bankline.DetectedCurrency{Source: types.CurrencySourceNone}
}

// amountCurrencies counts the currencies written with the amounts, as a symbol or an ISO code.
func (p *statementParser) amountCurrencies(table *statementTable, cols statementColumns) map[string]int {
	counts := map[string]int{}
	for _, raw := range table.rows {
		for _, column := range []types.StatementColumn{types.StatementColumnCredit, types.StatementColumnDebit, types.StatementColumnAmount, types.StatementColumnBalance} {
			cell := cols.cell(raw, column)
			for symbol, code := range currencySymbols {
				if p.hasCurrencySymbol(cell, symbol) {
					counts[code]++
				}
			}
			if match := isoAmountPattern.FindStringSubmatch(cell); match != nil {
				if code := lo.CoalesceOrEmpty(match[1], match[2]); p.knownCurrency(code) {
					counts[code]++
				}
			}
		}
	}
	return counts
}

func (p *statementParser) mostCommon(counts map[string]int) string {
	best := ""
	for value, n := range counts {
		if n > counts[best] || n == counts[best] && value < best {
			best = value
		}
	}
	return best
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
