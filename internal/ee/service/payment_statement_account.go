package service

import (
	"path"
	"regexp"
	"strings"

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
	// fileDigitsPattern is the last four digits of a number in a file name: "HDFC_50100123456789_Nov.xls".
	fileDigitsPattern = regexp.MustCompile(`\d{4,}`)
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

// genericFileNames are file names that say nothing about the account.
var genericFileNames = map[string]bool{
	"statement": true, "export": true, "download": true, "transactions": true, "file": true, "upload": true,
	"bank": true, "report": true, "account": true, "acct": true, "data": true, "sheet": true,
}

// detectBankAccount reads the account a statement belongs to: from its title block (a labelled account number, an
// IBAN or a masked number, with the bank from a name, IFSC or SWIFT code), else from an account column, else from
// the file name. Only the last four digits are kept.
func (p *statementParser) detectBankAccount(table *statementTable, mapping types.StatementMapping, fileName string) types.DetectedBankAccount {
	lines := lo.Map(table.preamble, func(row []string, _ int) string { return strings.Join(row, " ") })
	bank := p.bankName(lines)

	if last4 := p.accountDigits(lines); last4 != "" {
		return p.account(last4, bank, types.BankAccountSourceStatement)
	}
	if header := mapping[types.StatementColumnAccount]; header != "" {
		cols := p.columns(table, mapping)
		for _, raw := range table.rows {
			if last4 := p.lastFour(cols.cell(raw, types.StatementColumnAccount)); last4 != "" {
				return p.account(last4, bank, types.BankAccountSourceColumn)
			}
		}
	}

	base := strings.TrimSuffix(path.Base(strings.ReplaceAll(fileName, `\`, "/")), path.Ext(fileName))
	if digits := fileDigitsPattern.FindAllString(base, -1); len(digits) > 0 {
		return p.account(p.lastFour(digits[len(digits)-1]), lo.CoalesceOrEmpty(bank, p.bankName([]string{base})), types.BankAccountSourceFilename)
	}
	words := strings.Fields(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return ' '
	}, base))
	if lo.SomeBy(words, func(w string) bool { return !genericFileNames[strings.ToLower(w)] }) {
		return types.DetectedBankAccount{Label: strings.Join(words, " "), BankName: bank, Source: types.BankAccountSourceFilename}
	}
	return types.DetectedBankAccount{BankName: bank, Source: types.BankAccountSourceNone}
}

func (p *statementParser) account(last4, bank string, source types.BankAccountSource) types.DetectedBankAccount {
	masked := "XXXX" + last4
	return types.DetectedBankAccount{
		Label:               lo.CoalesceOrEmpty(bank, "Account") + " " + masked,
		AccountNumberMasked: masked,
		BankName:            bank,
		Source:              source,
	}
}

// accountDigits finds the last four digits of the account number written in the title block.
func (p *statementParser) accountDigits(lines []string) string {
	for _, line := range lines {
		if match := ibanPattern.FindStringSubmatch(line); match != nil {
			return p.lastFourChars(strings.ReplaceAll(match[1], " ", ""))
		}
	}
	for _, line := range lines {
		if match := accountNumberPattern.FindStringSubmatch(line); match != nil {
			if last4 := p.lastFour(match[1]); last4 != "" {
				return last4
			}
		}
	}
	for _, line := range lines {
		if match := maskedNumberPattern.FindStringSubmatch(line); match != nil {
			return match[1]
		}
	}
	return ""
}

// lastFour is the last four digits of a number, or "" when it has fewer than four.
func (p *statementParser) lastFour(text string) string {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, text)
	if len(digits) < 4 {
		return ""
	}
	return digits[len(digits)-4:]
}

func (p *statementParser) lastFourChars(text string) string {
	if len(text) < 4 {
		return ""
	}
	return strings.ToUpper(text[len(text)-4:])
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
func (p *statementParser) detectCurrency(table *statementTable, mapping types.StatementMapping) types.DetectedCurrency {
	cols := p.columns(table, mapping)
	if mapping[types.StatementColumnCurrency] != "" {
		counts := map[string]int{}
		for _, raw := range table.rows {
			if c := strings.ToUpper(cols.cell(raw, types.StatementColumnCurrency)); len(c) == 3 {
				counts[c]++
			}
		}
		if len(counts) > 0 {
			return types.DetectedCurrency{Value: strings.ToLower(p.mostCommon(counts)), Source: types.CurrencySourceColumn}
		}
	}

	for _, row := range table.preamble {
		if match := currencyHeaderPattern.FindStringSubmatch(strings.Join(row, " ")); match != nil {
			code := lo.CoalesceOrEmpty(match[1], match[2])
			if p.knownCurrency(code) {
				return types.DetectedCurrency{Value: strings.ToLower(code), Source: types.CurrencySourceHeader}
			}
		}
	}

	counts := map[string]int{}
	for _, raw := range table.rows {
		for _, column := range []types.StatementColumn{types.StatementColumnCredit, types.StatementColumnDebit, types.StatementColumnAmount, types.StatementColumnBalance} {
			cell := cols.cell(raw, column)
			for symbol, code := range currencySymbols {
				if strings.Contains(cell, symbol) {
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
	if len(counts) > 0 {
		return types.DetectedCurrency{Value: strings.ToLower(p.mostCommon(counts)), Source: types.CurrencySourceSymbol}
	}
	return types.DetectedCurrency{Source: types.CurrencySourceNone}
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

// knownCurrency is a currency code Flexprice has a configuration for.
func (p *statementParser) knownCurrency(code string) bool {
	_, ok := types.CURRENCY_CONFIG[strings.ToLower(code)]
	return ok
}
