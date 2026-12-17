package banktransaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// importLookupBatch is how many idempotency keys one lookup of already imported lines takes.
const importLookupBatch = 1000

func (s *bankTransactionService) PreviewImport(ctx context.Context, req *bankline.StatementImportRequest) (*bankline.StatementImport, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	return s.read(ctx, req)
}

func (s *bankTransactionService) ImportStatement(ctx context.Context, req *bankline.StatementImportRequest) (*bankline.StatementImport, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	imp, err := s.read(ctx, req)
	if err != nil {
		return nil, err
	}
	base := types.GetDefaultBaseModel(ctx)
	var lines []*bankline.BankTransaction
	for _, row := range imp.Rows {
		if row.Status != types.StatementRowStatusNew {
			continue
		}
		lines = append(lines, &bankline.BankTransaction{
			ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_BANK_TRANSACTION),
			IdempotencyKey:       row.IdempotencyKey,
			FileSHA256:           imp.FileSHA256,
			FileName:             imp.FileName,
			Amount:               decimal.RequireFromString(row.Amount),
			Currency:             row.Currency,
			ValueDate:            lo.FromPtr(row.ValueDate),
			Narration:            row.Narration,
			PayerName:            row.Payer,
			Source:               types.BankTransactionSourceStatementUpload,
			ReconciliationStatus: types.BankTransactionStatusPending,
			EnvironmentID:        types.GetEnvironmentID(ctx),
			BaseModel:            base,
		})
	}
	if err := s.BankTransactionRepo.CreateBulk(ctx, lines); err != nil {
		return nil, err
	}
	imp.LineIDs = lo.Map(lines, func(l *bankline.BankTransaction, _ int) string { return l.ID })
	if len(lines) > 0 {
		// A failure to start leaves the lines unclassified for a retry; the import stands.
		if err := s.startClassification(ctx, imp.FileSHA256); err != nil {
			s.Logger.Error(ctx, "failed to start statement classification", "error", err, "file_sha256", imp.FileSHA256)
		}
	}
	return imp, nil
}

// read reads the file with the request's choices over what was detected, and marks rows whose line was imported
// before, from this file or another.
func (s *bankTransactionService) read(ctx context.Context, req *bankline.StatementImportRequest) (*bankline.StatementImport, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	table, err := s.parser.read(req.FileName, req.Data)
	if err != nil {
		return nil, err
	}
	// The person's columns win; detection fills the ones they did not send. An empty value is not sent, so it never
	// unbinds a detected column, and a header the person bound is not left bound to another column. A sent signed
	// amount displaces the detected credit and debit; a sent credit or debit displaces the detected signed amount.
	mapping := s.parser.detectColumns(table)
	sentSigned := req.Mapping[types.StatementColumnAmount] != ""
	sentPair := req.Mapping[types.StatementColumnCredit] != "" || req.Mapping[types.StatementColumnDebit] != ""
	for column := range mapping {
		if req.Mapping[column] != "" {
			continue
		}
		if (sentSigned && column.IsCreditOrDebit()) || (sentPair && column == types.StatementColumnAmount) {
			delete(mapping, column)
		}
	}
	for column, header := range req.Mapping {
		if header == "" {
			if _, detected := mapping[column]; !detected {
				mapping[column] = ""
			}
			continue
		}
		for detectedColumn, detectedHeader := range mapping {
			if req.Mapping[detectedColumn] == "" && detectedHeader == header {
				delete(mapping, detectedColumn)
			}
		}
		mapping[column] = header
	}
	if err := s.parser.validate(table.headers, mapping); err != nil {
		return nil, err
	}
	dateOrder := req.DateOrder
	if dateOrder == "" {
		dateOrder, _ = s.parser.detectDateOrder(table, mapping)
	}
	sum := sha256.Sum256(req.Data)
	imp := &bankline.StatementImport{
		FileName:         req.FileName,
		FileSHA256:       hex.EncodeToString(sum[:]),
		Headers:          table.headers,
		Mapping:          mapping,
		DateOrder:        dateOrder,
		Account:          s.parser.detectBankAccount(table, mapping, req.FileName),
		DetectedCurrency: s.parser.detectCurrency(table),
		Counts:           map[types.StatementRowStatus]int{},
	}
	// Rows with no currency of their own take the title block's, else the request's.
	imp.Rows = s.parser.rows(statementRowsInput{
		table: table, mapping: mapping, account: imp.Account.Number, defaultCurrency: lo.CoalesceOrEmpty(imp.DetectedCurrency, strings.ToLower(req.Currency)), dateOrder: dateOrder,
	})

	newKeys := lo.FilterMap(imp.Rows, func(r bankline.StatementRow, _ int) (string, bool) {
		return r.IdempotencyKey, r.Status == types.StatementRowStatusNew
	})
	imported := map[string]string{}
	for _, keys := range lo.Chunk(newKeys, importLookupBatch) {
		existing, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
			QueryFilter: types.NewNoLimitQueryFilter(), IdempotencyKeys: keys,
		})
		if err != nil {
			return nil, err
		}
		for _, line := range existing {
			imported[line.IdempotencyKey] = line.ID
		}
	}
	for i := range imp.Rows {
		if id, ok := imported[imp.Rows[i].IdempotencyKey]; ok && imp.Rows[i].Status == types.StatementRowStatusNew {
			imp.Rows[i].Status = types.StatementRowStatusAlreadyImported
			imp.Rows[i].ExistingBankTransactionID = id
		}
		imp.Counts[imp.Rows[i].Status]++
	}
	return imp, nil
}
