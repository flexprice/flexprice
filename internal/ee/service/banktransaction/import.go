package banktransaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// PaymentImportService turns bank statement files into bank transactions: staged lines a person confirms before any
// payment or invoice changes. Nothing about an upload is stored: a preview reads the file and says what importing it
// would do; a commit reads the same file again with the person's choices and writes its credits as PENDING lines, each
// recording the file it came from (file_name, file_sha256). Each bank account's settled mapping, date order and
// currency are remembered in the bank_statement_accounts setting.
type PaymentImportService interface {
	// Preview returns what importing the file would do. It fails only for a file that is not a readable table;
	// columns it could not map are listed in missing_columns.
	Preview(ctx context.Context, upload PaymentImportUpload) (*dto.PaymentImportResponse, error)
	// Commit re-reads the file, requires a complete mapping, an account and a confirmed date order, writes the new
	// credits as bank transactions and classifies them.
	Commit(ctx context.Context, upload PaymentImportUpload) (*dto.PaymentImportResponse, error)
	// Progress is how far a file's lines got through classification; not found when the file created none.
	Progress(ctx context.Context, fileSHA256 string) (*dto.PaymentImportProgressResponse, error)
	// Resume classifies a file's lines that are still unclassified, unless the file is already being classified.
	Resume(ctx context.Context, fileSHA256 string) (*dto.PaymentImportProgressResponse, error)
	// ListImports lists the statement files imported in the environment, newest first.
	ListImports(ctx context.Context, filter *types.QueryFilter) (*dto.ListPaymentImportsResponse, error)
}

// PaymentImportUpload is a statement file and the choices sent with it.
type PaymentImportUpload struct {
	FileName string
	Data     []byte
	Request  dto.PaymentImportRequest
}

type paymentImportService struct {
	service.ServiceParams
	reclassifier *PaymentReclassifier
	matcher      *PaymentPayerMatcher
	parser       *statementParser
}

func NewPaymentImportService(params service.ServiceParams, reclassifier *PaymentReclassifier, matcher *PaymentPayerMatcher, xls *LegacyXLSReader) PaymentImportService {
	return &paymentImportService{ServiceParams: params, reclassifier: reclassifier, matcher: matcher, parser: &statementParser{xls: xls}}
}

// invoiceNumberRuns finds each letter run of an invoice number and whether digits follow it.
var invoiceNumberRuns = regexp.MustCompile(`([A-Z]+)[-_/ ]?(\d)?`)

const (
	// paymentImportMaxRows caps the data rows of a statement, so a commit stays one request.
	paymentImportMaxRows = 50_000
	// paymentImportBatch is how many lines one insert writes.
	paymentImportBatch = 500
	// invoicePrefixSample is how many recent invoices the invoice-number prefixes are read from.
	invoicePrefixSample = 1000
	// defaultInvoicePrefix is the invoice config's default prefix, stripped even before any invoice exists.
	defaultInvoicePrefix = "INV"
)

func (s *paymentImportService) Preview(ctx context.Context, upload PaymentImportUpload) (*dto.PaymentImportResponse, error) {
	imp, _, err := s.load(ctx, upload)
	if err != nil {
		return nil, err
	}
	return dto.NewPaymentImportResponse(imp), nil
}

// Commit settles the person's choices exactly as a preview with the same file and choices would, then writes every
// NEW credit as a PENDING bank transaction in batched inserts; nothing reaches payments or invoices until a person
// confirms a line. A choice that does not work is a 400 and writes nothing. A file with no NEW row writes nothing
// either: 409 when its credits are already imported (the same file again), 400 when it has no readable credit.
func (s *paymentImportService) Commit(ctx context.Context, upload PaymentImportUpload) (*dto.PaymentImportResponse, error) {
	imp, saved, err := s.load(ctx, upload)
	if err != nil {
		return nil, err
	}
	if err := s.parser.validate(imp.Headers, imp.Mapping); err != nil {
		return nil, err
	}
	if imp.NewLines == 0 {
		return nil, s.errNothingToImport(imp)
	}
	if warning := imp.DateOrderWarning; warning != nil && !upload.Request.ConfirmDateOrder {
		return nil, ierr.NewErrorf("%d credits do not read as %s dates", warning.UnreadableCredits, lo.FromPtr(imp.DateOrder)).
			WithHintf("%d credits have dates that only read as %s; choose that date order, or send confirm_date_order to import without them",
				warning.UnreadableCredits, warning.ReadableWith).
			WithReportableDetails(map[string]any{"readable_with": warning.ReadableWith, "unreadable_credits": warning.UnreadableCredits}).
			Mark(ierr.ErrValidation)
	}
	if lo.FromPtr(imp.DateOrderSource) == types.StatementDateOrderSourceGuessed {
		return nil, ierr.NewError("date order is ambiguous").
			WithHint("Every numeric date in this statement reads both ways; send date_order DAY_FIRST or MONTH_FIRST").
			WithReportableDetails(map[string]any{"guessed": lo.FromPtr(imp.DateOrder)}).
			Mark(ierr.ErrValidation)
	}

	ctx = types.WithForceWriter(ctx)
	started := clock.Now()
	created, err := s.writeLines(ctx, imp)
	if err != nil {
		// Lines written before the failure stay; classify them now so a retry finds them done, not stuck.
		if len(created) > 0 {
			s.classifyImported(ctx, imp.ContentSHA256, created)
		}
		return nil, err
	}
	imp.ImportStatus = types.PaymentImportStatusCommitted
	imp.Summary = s.summarize(imp.Rows)
	imp.Summary["created"] = len(created)

	// Best effort from here: the lines are in. The account's settings help the next upload; classification also
	// runs on its own schedule.
	if err := s.rememberAccount(ctx, imp, saved); err != nil {
		s.Logger.Error(ctx, "failed to remember the bank account of a statement import", "error", err, "file_sha256", imp.ContentSHA256)
	}
	written := clock.Now()
	resp := dto.NewPaymentImportResponse(imp)
	if len(created) > 0 {
		s.classifyImported(ctx, imp.ContentSHA256, created)
		resp.ClassificationPending = true
		if resp.Progress, err = s.Progress(ctx, imp.ContentSHA256); err != nil {
			s.Logger.Error(ctx, "failed to read a statement import's progress", "error", err, "file_sha256", imp.ContentSHA256)
		}
		// Classified before answering (no background classifier), the file is already ready.
		if resp.Progress != nil {
			resp.ClassificationPending = resp.Progress.State != types.PaymentImportRunStateReady
		}
	}
	s.Logger.Info(ctx, "statement import committed", "file_sha256", imp.ContentSHA256, "rows", len(imp.Rows),
		"created", len(created), "write_ms", written.Sub(started).Milliseconds())
	return resp, nil
}

// classifyImported classifies the lines an import created, the AI reading each first: in the background on a server
// that runs the background classifier, else before answering. A failure is logged; Resume picks it up.
func (s *paymentImportService) classifyImported(ctx context.Context, fileSHA256 string, lineIDs []string) {
	matching := NewPaymentMatchingService(s.ServiceParams, s.reclassifier, s.matcher).(*paymentMatchingService)
	if s.reclassifier != nil {
		s.reclassifier.StartImport(ctx, matching, fileSHA256, lineIDs)
		return
	}
	if _, err := matching.classify(ctx, classifyScope{lineIDs: lineIDs, useAI: true, storeCustomerStage: true, autoApply: true}); err != nil {
		s.Logger.Error(ctx, "failed to classify bank transactions after a statement import", "error", err, "file_sha256", fileSHA256)
	}
}

// load reads the file and the account's saved settings, then settles mapping, account, currency and date order and
// plans the rows. Missing columns never fail it; commit enforces them.
func (s *paymentImportService) load(ctx context.Context, upload PaymentImportUpload) (*paymentmatching.Import, *types.BankStatementAccount, error) {
	req := upload.Request
	if err := req.Validate(); err != nil {
		return nil, nil, err
	}
	if len(upload.Data) == 0 || len(upload.Data) > types.MaxBankStatementBytes {
		return nil, nil, ierr.NewError("statement file is empty or too large").
			WithHint("Upload a CSV, XLS or XLSX statement up to 10 MB").
			Mark(ierr.ErrValidation)
	}
	if len(upload.FileName) > 255 {
		return nil, nil, ierr.NewError("file name is too long").
			WithHint("Use a file name up to 255 characters").
			Mark(ierr.ErrValidation)
	}
	book, err := s.parser.workbook(ctx, upload.Data)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(upload.Data)
	imp := &paymentmatching.Import{
		FileName:      upload.FileName,
		ContentSHA256: hex.EncodeToString(sum[:]),
		ImportStatus:  types.PaymentImportStatusPreviewed,
		Sheets:        book.sheets,
	}

	table, err := s.parser.table(imp.Sheets, "", statementTableChoice{sheet: lo.FromPtr(req.Sheet), headerRow: req.HeaderRowIndex})
	if err != nil {
		return nil, nil, err
	}
	if len(table.rows) > paymentImportMaxRows {
		return nil, nil, ierr.NewErrorf("statement has %d rows", len(table.rows)).
			WithHintf("Upload a statement with up to %d rows; split a longer one by date", paymentImportMaxRows).
			Mark(ierr.ErrValidation)
	}
	imp.Headers, imp.RawRows = table.headers, table.rows
	imp.Sheet, imp.HeaderRowIndex = lo.EmptyableToPtr(table.sheet), lo.ToPtr(table.headerRow)
	imp.TopRows = table.topRows

	hints, err := s.invoiceHints(ctx)
	if err != nil {
		return nil, nil, err
	}
	detectMapping := s.parser.detectColumns(table)
	account := s.parser.detectBankAccount(table, detectMapping, imp.FileName)
	saved, err := s.chooseAccount(ctx, imp, account, req.BankAccountLabel)
	if err != nil {
		return nil, nil, err
	}

	switch {
	case len(req.Mapping) > 0:
		if err := s.parser.checkHeaders(table.headers, req.Mapping); err != nil {
			return nil, nil, err
		}
		imp.Mapping = req.Mapping
	case saved != nil && len(saved.Mapping) > 0 && saved.HeaderSignature == s.parser.headerSignature(table.headers):
		imp.Mapping = lo.CoalesceMapOrEmpty(s.parser.bindMapping(saved.Mapping, table.headers), detectMapping)
	default:
		imp.Mapping = detectMapping
	}

	currency := s.parser.detectCurrency(table, imp.Mapping)
	switch {
	case req.Currency != "":
		currency = types.DetectedCurrency{Value: strings.ToLower(req.Currency), Source: types.CurrencySourceRequest}
	case currency.Source != types.CurrencySourceNone:
	case saved != nil && saved.Currency != "":
		currency = types.DetectedCurrency{Value: saved.Currency, Source: types.CurrencySourceMapping}
	case hints.currency != "":
		currency = types.DetectedCurrency{Value: hints.currency, Source: types.CurrencySourceDefault}
	}
	imp.DetectedCurrency = &currency
	imp.Currency = lo.EmptyableToPtr(currency.Value)

	var savedOrder *types.StatementDateOrder
	if saved != nil {
		savedOrder = lo.EmptyableToPtr(saved.DateOrder)
	}
	s.chooseDateOrder(imp, savedOrder, req.DateOrder)
	if err := s.plan(ctx, imp, hints, req.EnteredLines); err != nil {
		return nil, nil, err
	}
	imp.NewLines = imp.Summary[string(types.StatementRowStatusNew)]
	if imp.AlreadyImportedFile, err = s.importedFile(ctx, imp.ContentSHA256); err != nil {
		return nil, nil, err
	}
	return imp, saved, nil
}

func (s *paymentImportService) ListImports(ctx context.Context, filter *types.QueryFilter) (*dto.ListPaymentImportsResponse, error) {
	if filter == nil {
		filter = types.NewDefaultQueryFilter()
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, err
	}
	files, total, err := s.BankTransactionRepo.ListImports(ctx, filter)
	if err != nil {
		return nil, err
	}
	return dto.NewListPaymentImportsResponse(files, total, filter), nil
}

// valueDateAtNoon stores a statement's calendar date at 12:00 UTC: it reads as that same date in every timezone from
// UTC-11 to UTC+12, where midnight UTC shows as the day before anywhere west of UTC.
func valueDateAtNoon(date time.Time) time.Time {
	return time.Date(date.Year(), date.Month(), date.Day(), 12, 0, 0, 0, time.UTC)
}

// importedFile is the earlier import of a file with this content hash, or nil when it was never imported.
func (s *paymentImportService) importedFile(ctx context.Context, fileSHA256 string) (*paymentmatching.ImportedFile, error) {
	counts, err := s.BankTransactionRepo.ImportProgress(ctx, fileSHA256)
	if err != nil || counts.Total == 0 {
		return nil, err
	}
	return &paymentmatching.ImportedFile{FirstImportedAt: counts.CreatedAt, Lines: counts.Total, FileName: counts.FileName}, nil
}

// errNothingToImport refuses a commit that would write no bank transaction: 409 when its credits are all imported
// already (or conflict with earlier rows), 400 when the file has no readable credit at all.
func (s *paymentImportService) errNothingToImport(imp *paymentmatching.Import) error {
	details := map[string]any{"summary": imp.Summary}
	imported := imp.Summary[string(types.StatementRowStatusAlreadyImported)] + imp.Summary[string(types.StatementRowStatusConflict)]
	if imported == 0 {
		return ierr.NewError("statement has no credit to import").
			WithHint("Every row is a debit or unreadable; check the column mapping and the unreadable rows").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}
	hint := "Every credit in this statement is already imported; there is nothing new to import"
	if f := imp.AlreadyImportedFile; f != nil {
		details["already_imported_file"] = f
		hint = fmt.Sprintf("This file was already imported on %s as %s (%d bank transactions); there is nothing new to import",
			f.FirstImportedAt.Format("2 Jan 2006"), f.FileName, f.Lines)
	}
	return ierr.NewError("statement is already imported").WithHint(hint).WithReportableDetails(details).Mark(ierr.ErrAlreadyExists)
}

// bankStatementAccounts reads the environment's remembered bank accounts.
func (s *paymentImportService) bankStatementAccounts(ctx context.Context) (types.BankStatementAccountsConfig, error) {
	return service.BankStatementAccounts(ctx, s.ServiceParams)
}

// chooseAccount settles the account the statement's lines belong to and returns its remembered settings. A label
// the person chose wins: a remembered account with that label keeps its key; a new label names the detected account
// number, or stands alone when the file has none. Without a choice the account number read from the file decides;
// with neither the person must choose, and the 400 lists the remembered accounts.
func (s *paymentImportService) chooseAccount(ctx context.Context, imp *paymentmatching.Import, account types.DetectedBankAccount, chosen string) (*types.BankStatementAccount, error) {
	cfg, err := s.bankStatementAccounts(ctx)
	if err != nil {
		return nil, err
	}
	imp.KnownAccounts = s.knownAccounts(cfg)

	var saved *types.BankStatementAccount
	switch {
	case chosen != "":
		label := s.parser.accountLabel(chosen)
		imp.BankAccountLabel, imp.BankAccountChosen = &label, true
		key, remembered := s.accountByLabel(cfg, label)
		switch {
		case remembered != nil:
			imp.AccountKey, saved = key, remembered
		case account.Number != "":
			imp.AccountKey = account.AccountKey("")
		default:
			imp.AccountKey = account.AccountKey(label)
		}
	case account.Number != "":
		imp.AccountKey = account.AccountKey("")
		if remembered, ok := cfg.Accounts[imp.AccountKey]; ok {
			saved = &remembered
		}
		imp.BankAccountLabel = lo.ToPtr(account.Label)
		if saved != nil && saved.Label != "" {
			imp.BankAccountLabel = lo.ToPtr(saved.Label)
		}
	default:
		return nil, ierr.NewError("bank account is unknown").
			WithHint("Choose the bank account this statement is from").
			WithReportableDetails(map[string]any{"known_accounts": imp.KnownAccounts}).
			Mark(ierr.ErrValidation)
	}
	account.KnownAccount = saved != nil
	imp.DetectedBankAccount = &account
	return saved, nil
}

// accountByLabel is the remembered account with this label, and its key; nil when none has it.
func (s *paymentImportService) accountByLabel(cfg types.BankStatementAccountsConfig, label string) (string, *types.BankStatementAccount) {
	name := (&types.DetectedBankAccount{}).AccountKey(label)
	if saved, ok := cfg.Accounts[name]; ok {
		return name, &saved
	}
	for key, saved := range cfg.Accounts {
		if strings.EqualFold(saved.Label, label) {
			return key, &saved
		}
	}
	return "", nil
}

// knownAccounts lists the remembered accounts by label.
func (s *paymentImportService) knownAccounts(cfg types.BankStatementAccountsConfig) []types.KnownBankAccount {
	known := make([]types.KnownBankAccount, 0, len(cfg.Accounts))
	for _, saved := range cfg.Accounts {
		known = append(known, types.KnownBankAccount{
			Label: saved.Label, AccountNumberMasked: saved.AccountNumberMasked, BankName: saved.BankName, Currency: saved.Currency,
		})
	}
	sort.Slice(known, func(i, j int) bool { return strings.ToLower(known[i].Label) < strings.ToLower(known[j].Label) })
	return known
}

// rememberAccount saves what this commit settled for its bank account: mapping, date order, currency. A date order
// the person never confirmed is not saved, and neither is anything when nothing changed.
func (s *paymentImportService) rememberAccount(ctx context.Context, imp *paymentmatching.Import, saved *types.BankStatementAccount) error {
	next := types.BankStatementAccount{
		Label:               lo.FromPtr(imp.BankAccountLabel),
		AccountNumberMasked: imp.DetectedBankAccount.MaskedNumber(),
		BankName:            imp.DetectedBankAccount.Bank(),
		Currency:            lo.FromPtr(imp.Currency),
		DateOrder:           lo.FromPtr(imp.DateOrder),
		Mapping:             imp.Mapping,
		HeaderSignature:     s.parser.headerSignature(imp.Headers),
	}
	if lo.FromPtr(imp.DateOrderSource) == types.StatementDateOrderSourceGuessed {
		next.DateOrder = ""
	}
	if saved != nil {
		next.BankName = lo.CoalesceOrEmpty(next.BankName, saved.BankName)
		next.AccountNumberMasked = lo.CoalesceOrEmpty(next.AccountNumberMasked, saved.AccountNumberMasked)
		next.UpdatedAt = saved.UpdatedAt
		if sameAccountSettings(*saved, next) {
			return nil
		}
	}
	next.UpdatedAt = clock.Now().UTC().Truncate(time.Second)
	return service.MergeBankStatementAccounts(ctx, s.ServiceParams, map[string]*types.BankStatementAccount{imp.AccountKey: &next})
}

func sameAccountSettings(a, b types.BankStatementAccount) bool {
	return a.Label == b.Label && a.AccountNumberMasked == b.AccountNumberMasked && a.BankName == b.BankName &&
		a.Currency == b.Currency && a.DateOrder == b.DateOrder && a.HeaderSignature == b.HeaderSignature &&
		lo.ElementsMatch(lo.Entries(a.Mapping), lo.Entries(b.Mapping)) && len(a.Mapping) == len(b.Mapping)
}

// chooseDateOrder sets how numeric dates are read: a person's choice, else the account's saved order, else what the
// file proves; a file that proves nothing gets a guess that commit must confirm. A saved order is never flipped by
// the data: dates that do not fit it are unreadable.
func (s *paymentImportService) chooseDateOrder(imp *paymentmatching.Import, saved *types.StatementDateOrder, requested types.StatementDateOrder) {
	detected, ambiguous := s.parser.detectDateOrder(&statementTable{headers: imp.Headers, rows: imp.RawRows}, imp.Mapping)
	order, source := detected, types.StatementDateOrderSourceDetected
	switch {
	case requested != "":
		order, source = requested, types.StatementDateOrderSourceRequested
	case lo.FromPtr(saved) != "":
		order, source = *saved, types.StatementDateOrderSourceSaved
	case detected == "":
		order, source = "", types.StatementDateOrderSourceNone
	case ambiguous:
		source = types.StatementDateOrderSourceGuessed
	}
	imp.DateOrder, imp.DateOrderSource = lo.EmptyableToPtr(order), lo.EmptyableToPtr(source)
	// A file whose dates prove their order never overrides the person's or the saved choice; it is offered instead.
	if detected != "" && !ambiguous && detected != order {
		imp.SuggestedDateOrder = &detected
	}
}

// dateOrderWarning counts the file's credits the chosen date order cannot read but the other order can. rows are the
// file's rows under the chosen order, other the same rows under the other order; a row a typed line replaced is
// readable and not counted.
func (s *paymentImportService) dateOrderWarning(rows, other []types.StatementRow, otherOrder types.StatementDateOrder) *types.DateOrderWarning {
	warning := &types.DateOrderWarning{ReadableWith: otherOrder, ByCurrency: []types.DateOrderWarningCurrency{}}
	byCurrency := map[string]int{}
	for i, alt := range other {
		row := rows[i]
		if row.Status != types.StatementRowStatusUnparseable || row.Error != statementErrUnreadableDate {
			continue
		}
		if alt.Status == types.StatementRowStatusUnparseable || alt.Status == types.StatementRowStatusDebitIgnored {
			continue
		}
		amount, err := decimal.NewFromString(alt.Amount)
		if err != nil || !amount.IsPositive() {
			continue
		}

		warning.UnreadableCredits++
		index, ok := byCurrency[alt.Currency]
		if !ok {
			index = len(warning.ByCurrency)
			byCurrency[alt.Currency] = index
			warning.ByCurrency = append(warning.ByCurrency, types.DateOrderWarningCurrency{Currency: alt.Currency})
		}
		warning.ByCurrency[index].Count++
		warning.ByCurrency[index].Amount = warning.ByCurrency[index].Amount.Add(amount)
	}
	if warning.UnreadableCredits == 0 {
		return nil
	}
	sort.Slice(warning.ByCurrency, func(i, j int) bool { return warning.ByCurrency[i].Currency < warning.ByCurrency[j].Currency })
	return warning
}

// plan re-parses the rows with the import's mapping and marks each new, already imported, conflicting (the bank
// re-sent a transaction id with other details), a debit, or unreadable; then counts them. While required
// columns are unmapped every row is unreadable.
func (s *paymentImportService) plan(ctx context.Context, imp *paymentmatching.Import, hints invoiceHints, entered []dto.EnteredStatementLine) error {
	table := &statementTable{headers: imp.Headers, rows: imp.RawRows}
	account := imp.AccountKey
	rows := s.parser.withInvoicePrefixes(hints.prefixes, hints.fragments).rows(statementRowsInput{
		table:           table,
		mapping:         imp.Mapping,
		account:         account,
		defaultCurrency: lo.FromPtr(imp.Currency),
		dateOrder:       lo.FromPtr(imp.DateOrder),
	})

	if missing := imp.Mapping.MissingColumns(); len(missing) > 0 {
		reason := fmt.Sprintf("map the %s column first", strings.Join(lo.Map(missing, func(c types.StatementColumn, _ int) string { return string(c) }), ", "))
		for i := range rows {
			rows[i].Status, rows[i].Error, rows[i].ExternalID = types.StatementRowStatusUnparseable, reason, ""
		}
		imp.Rows, imp.Summary = rows, s.summarize(rows)
		return nil
	}
	rows, err := s.enterLines(rows, entered, account, lo.FromPtr(imp.Currency))
	if err != nil {
		return err
	}
	if order := lo.FromPtr(imp.DateOrder); order != "" {
		otherOrder := lo.Ternary(order == types.StatementDateOrderDayFirst, types.StatementDateOrderMonthFirst, types.StatementDateOrderDayFirst)
		other := s.parser.rows(statementRowsInput{
			table:           table,
			mapping:         imp.Mapping,
			account:         account,
			defaultCurrency: lo.FromPtr(imp.Currency),
			dateOrder:       otherOrder,
		})
		imp.DateOrderWarning = s.dateOrderWarning(rows, other, otherOrder)
	}

	byExternalID, byTransaction, err := s.existingLines(ctx, account, rows)
	if err != nil {
		return err
	}
	seenKeys := map[string]bool{}
	for i := range rows {
		row := &rows[i]
		if row.Status != types.StatementRowStatusNew {
			continue
		}
		if line, ok := byExternalID[row.ExternalID]; ok {
			row.ExistingBankTransactionID, row.Status = line.ID, types.StatementRowStatusAlreadyImported
			continue
		}
		key := s.parser.transactionKey(account, row.TransactionID)
		if line, ok := byTransaction[key]; ok {
			row.ExistingBankTransactionID, row.Status = line.ID, types.StatementRowStatusConflict
			row.Error = "the bank sent this transaction id before with a different date, amount, narration or balance"
			continue
		}
		if key != "" && seenKeys[key] {
			row.Status, row.Error = types.StatementRowStatusConflict, "an earlier row of this file has the same transaction id"
			continue
		}
		seenKeys[key] = key != ""
	}
	imp.Rows, imp.Summary = rows, s.summarize(rows)
	return nil
}

// enterLines adds the credits a person typed to the file's rows: one with source_row_index replaces that UNPARSEABLE
// row and keeps its index, any other is appended after the file's rows. Each is fingerprinted like a parsed row, so a
// later upload holding the same credit dedupes against it. A line that cannot be a credit is a 400.
func (s *paymentImportService) enterLines(rows []types.StatementRow, entered []dto.EnteredStatementLine, account, defaultCurrency string) ([]types.StatementRow, error) {
	if len(entered) == 0 {
		return rows, nil
	}
	occurrences := map[string]int{}
	for _, row := range rows {
		if row.ExternalID != "" && row.ValueDate != nil && row.Status != types.StatementRowStatusUnparseable {
			occurrences[s.parser.fingerprintBase(account, row)]++
		}
	}

	replaced := map[int]bool{}
	for i, line := range entered {
		row, err := s.enteredRow(i+1, line, defaultCurrency)
		if err != nil {
			return nil, err
		}
		base := s.parser.fingerprintBase(account, row)
		occurrences[base]++
		row.ExternalID = s.parser.fingerprint(base, occurrences[base])

		if line.SourceRowIndex == nil {
			row.Index = len(rows) + 1
			rows = append(rows, row)
			continue
		}
		index := *line.SourceRowIndex
		if index > len(rows) || rows[index-1].Entered || rows[index-1].Status != types.StatementRowStatusUnparseable || replaced[index] {
			return nil, ierr.NewErrorf("row %d is not an unreadable row of the statement", index).
				WithHintf("Entered line %d can only replace an unreadable row, once", i+1).
				Mark(ierr.ErrValidation)
		}
		replaced[index] = true
		row.Index = index
		rows[index-1] = row
	}
	return rows, nil
}

// enteredRow is a typed credit as a NEW statement row, its currency defaulting to the statement's.
func (s *paymentImportService) enteredRow(number int, line dto.EnteredStatementLine, defaultCurrency string) (types.StatementRow, error) {
	date, err := time.Parse("2006-01-02", line.Date)
	if err != nil {
		return types.StatementRow{}, ierr.WithError(err).WithHintf("Entered line %d: enter the date as YYYY-MM-DD", number).Mark(ierr.ErrValidation)
	}
	currency := strings.ToLower(lo.CoalesceOrEmpty(strings.TrimSpace(line.Currency), defaultCurrency))
	if !s.parser.knownCurrency(currency) {
		return types.StatementRow{}, ierr.NewErrorf("unknown currency %q", currency).WithHintf("Entered line %d: enter its currency", number).Mark(ierr.ErrValidation)
	}
	if !line.Amount.IsPositive() {
		return types.StatementRow{}, ierr.NewError("amount is not a credit").WithHintf("Entered line %d: enter an amount greater than zero", number).Mark(ierr.ErrValidation)
	}

	payer := strings.TrimSpace(line.Payer)
	guessed := false
	if payer == "" {
		payer = s.parser.payerFromNarration(line.Narration)
		guessed = payer != "" && utf8.RuneCountInString(payer) <= bankLinePayerNameMax
		if !guessed {
			payer = ""
		}
	}
	return types.StatementRow{
		Status:       types.StatementRowStatusNew,
		ValueDate:    &date,
		Amount:       types.RoundToCurrencyPrecision(line.Amount, currency).String(),
		Currency:     currency,
		Narration:    strings.TrimSpace(line.Narration),
		Reference:    strings.TrimSpace(line.Reference),
		Payer:        payer,
		PayerGuessed: guessed,
		Entered:      true,
	}, nil
}

func (s *paymentImportService) summarize(rows []types.StatementRow) map[string]int {
	summary := map[string]int{}
	for _, row := range rows {
		summary[string(row.Status)]++
	}
	return summary
}

// invoiceHints is what the environment's recent invoices say about statements: the letter runs invoice numbers start
// with ("INV", "MOCK"), the later letter runs that precede digits ("CH" in "MOCK-CH-37-2", which people write on
// their own), and the most used invoice currency (the fallback when a statement never states its currency).
type invoiceHints struct {
	prefixes  []string
	fragments []string
	currency  string
}

func (s *paymentImportService) invoiceHints(ctx context.Context) (invoiceHints, error) {
	filter := types.NewInvoiceFilter()
	filter.Limit = lo.ToPtr(invoicePrefixSample)
	filter.SkipLineItems = true
	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return invoiceHints{}, err
	}

	hints := invoiceHints{prefixes: []string{defaultInvoicePrefix}}
	currencies := map[string]int{}
	for _, inv := range invoices {
		currencies[strings.ToLower(inv.Currency)]++
		runs := invoiceNumberRuns.FindAllStringSubmatch(strings.ToUpper(lo.FromPtr(inv.InvoiceNumber)), -1)
		for i, run := range runs {
			if i == 0 {
				hints.prefixes = append(hints.prefixes, run[1])
				continue
			}
			if run[2] != "" {
				hints.fragments = append(hints.fragments, run[1])
			}
		}
	}
	delete(currencies, "")
	if len(currencies) > 0 {
		hints.currency = s.parser.mostCommon(currencies)
	}
	hints.prefixes, hints.fragments = lo.Uniq(hints.prefixes), lo.Uniq(hints.fragments)
	return hints, nil
}

// existingLines finds bank transactions already holding these rows' fingerprints, and ones holding their bank
// transaction ids.
func (s *paymentImportService) existingLines(ctx context.Context, account string, rows []types.StatementRow) (map[string]*bankline.BankTransaction, map[string]*bankline.BankTransaction, error) {
	var externalIDs, transactionKeys []string
	for _, row := range rows {
		if row.ExternalID != "" {
			externalIDs = append(externalIDs, row.ExternalID)
		}
		if key := s.parser.transactionKey(account, row.TransactionID); key != "" {
			transactionKeys = append(transactionKeys, key)
		}
	}
	byExternalID, byTransaction := map[string]*bankline.BankTransaction{}, map[string]*bankline.BankTransaction{}
	// 5,000 values per query keeps each IN list far below Postgres's parameter limit.
	for _, chunk := range lo.Chunk(lo.Uniq(externalIDs), 5000) {
		filter := types.NewNoLimitBankTransactionFilter()
		filter.Fingerprints = chunk
		lines, err := s.BankTransactionRepo.List(ctx, filter)
		if err != nil {
			return nil, nil, err
		}
		for _, line := range lines {
			byExternalID[line.Fingerprint] = line
		}
	}
	for _, chunk := range lo.Chunk(lo.Uniq(transactionKeys), 5000) {
		filter := types.NewNoLimitBankTransactionFilter()
		filter.TransactionKeys = chunk
		lines, err := s.BankTransactionRepo.List(ctx, filter)
		if err != nil {
			return nil, nil, err
		}
		for _, line := range lines {
			byTransaction[lo.FromPtr(line.TransactionKey)] = line
		}
	}
	return byExternalID, byTransaction, nil
}

// writeLines writes every NEW row as a PENDING bank transaction, 500 per insert. When another upload wrote some of a
// batch's rows in the meantime (the fingerprint index refuses the insert), that batch is written row by row and those
// rows become ALREADY_IMPORTED.
func (s *paymentImportService) writeLines(ctx context.Context, imp *paymentmatching.Import) ([]string, error) {
	var pending []*types.StatementRow
	for i := range imp.Rows {
		if row := &imp.Rows[i]; row.Status == types.StatementRowStatusNew {
			pending = append(pending, row)
		}
	}
	var created []string
	for start := 0; start < len(pending); start += paymentImportBatch {
		rows := pending[start:min(start+paymentImportBatch, len(pending))]
		lines := make([]*bankline.BankTransaction, len(rows))
		for i, row := range rows {
			line, err := s.newLine(ctx, imp, row)
			if err != nil {
				return created, err
			}
			lines[i] = line
		}
		err := s.BankTransactionRepo.CreateBulk(ctx, lines)
		switch {
		case err == nil:
			for i, row := range rows {
				row.BankTransactionID = lines[i].ID
				created = append(created, row.BankTransactionID)
			}
		case ierr.IsAlreadyExists(err):
			for i, row := range rows {
				if err := s.createLine(ctx, imp, row, lines[i]); err != nil {
					return created, err
				}
				if row.BankTransactionID != "" {
					created = append(created, row.BankTransactionID)
				}
			}
		default:
			return created, err
		}
	}
	return created, nil
}

// newLine is one credit as a PENDING bank transaction, waiting to be matched and confirmed.
func (s *paymentImportService) newLine(ctx context.Context, imp *paymentmatching.Import, row *types.StatementRow) (*bankline.BankTransaction, error) {
	amount, err := decimal.NewFromString(row.Amount)
	if err != nil {
		return nil, ierr.WithError(err).WithHintf("Row %d has an unreadable amount", row.Index).Mark(ierr.ErrValidation)
	}
	if row.ValueDate == nil {
		return nil, ierr.NewErrorf("row %d has no value date", row.Index).WithHintf("Row %d has an unreadable date", row.Index).Mark(ierr.ErrValidation)
	}
	account := imp.AccountKey
	return &bankline.BankTransaction{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_BANK_TRANSACTION),
		Fingerprint:          row.ExternalID,
		TransactionKey:       lo.EmptyableToPtr(s.parser.transactionKey(account, row.TransactionID)),
		FileSHA256:           lo.EmptyableToPtr(imp.ContentSHA256),
		FileName:             lo.EmptyableToPtr(imp.FileName),
		Amount:               amount,
		Currency:             row.Currency,
		ValueDate:            valueDateAtNoon(*row.ValueDate),
		Narration:            lo.EmptyableToPtr(s.narration(row)),
		PayerName:            lo.EmptyableToPtr(row.Payer),
		PayerAccount:         lo.EmptyableToPtr(strings.TrimSpace(row.PayerAccount)),
		Source:               types.BankTransactionSourceStatementUpload,
		MatchEvidence:        &types.MatchEvidence{PayerGuessed: row.PayerGuessed},
		ReconciliationStatus: types.BankTransactionStatusPending,
		EnvironmentID:        types.GetEnvironmentID(ctx),
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}, nil
}

// narration is the row's narration with its reference column after it ("narration · reference"), so matching reads
// both from one field.
func (s *paymentImportService) narration(row *types.StatementRow) string {
	narration, reference := strings.TrimSpace(row.Narration), strings.TrimSpace(row.Reference)
	switch {
	case reference == "" || strings.Contains(narration, reference):
		return narration
	case narration == "":
		return reference
	default:
		return narration + " · " + reference
	}
}

// createLine writes one row on its own. When a unique index refuses it, another upload wrote it first: the same row
// (fingerprint) becomes ALREADY_IMPORTED, the same bank transaction id with other details a CONFLICT.
func (s *paymentImportService) createLine(ctx context.Context, imp *paymentmatching.Import, row *types.StatementRow, line *bankline.BankTransaction) error {
	err := s.BankTransactionRepo.CreateBulk(ctx, []*bankline.BankTransaction{line})
	if err == nil {
		row.BankTransactionID = line.ID
		return nil
	}
	if !ierr.IsAlreadyExists(err) {
		return err
	}
	byExternalID, byTransaction, lookupErr := s.existingLines(ctx, imp.AccountKey, []types.StatementRow{*row})
	if lookupErr != nil {
		return lookupErr
	}
	if existing, ok := byExternalID[row.ExternalID]; ok {
		row.ExistingBankTransactionID, row.Status = existing.ID, types.StatementRowStatusAlreadyImported
		return nil
	}
	if existing, ok := byTransaction[lo.FromPtr(line.TransactionKey)]; ok {
		row.ExistingBankTransactionID, row.Status = existing.ID, types.StatementRowStatusConflict
		row.Error = "the bank sent this transaction id before with a different date, amount, narration or balance"
		return nil
	}
	return err
}
