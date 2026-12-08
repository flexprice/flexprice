package recognition

import (
	"context"
	"errors"
	"testing"
	"time"

	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type stubRecognizer struct {
	kind       RecognizerKind
	due        []string
	matched    []string
	prepared   []string
	recognized []string
	entries    map[string][]*domainJournal.Entry
	fail       string
	failPrep   string
}

func (s *stubRecognizer) Kind() RecognizerKind     { return s.kind }
func (s *stubRecognizer) LockKey(id string) string { return "test:" + string(s.kind) + ":" + id }
func (s *stubRecognizer) Due(context.Context, time.Time, time.Time, Scope) ([]string, error) {
	return s.due, nil
}
func (s *stubRecognizer) Match(context.Context, ForecastFilter) ([]string, error) {
	return s.matched, nil
}
func (s *stubRecognizer) Prepare(_ context.Context, id string) error {
	s.prepared = append(s.prepared, id)
	if id == s.failPrep {
		return errors.New("prepare failed")
	}
	return nil
}
func (s *stubRecognizer) Recognize(_ context.Context, id string, _ time.Time, _ RecognizeOptions) ([]*domainJournal.Entry, error) {
	s.recognized = append(s.recognized, id)
	if id == s.fail {
		return nil, errors.New("recognize failed")
	}
	return s.entries[id], nil
}
func (s *stubRecognizer) ReplaceFilter(id string, statuses []types.JournalEntryStatus) *journalRepo.Filter {
	return &journalRepo.Filter{SourceEntityIDs: []string{id}, EntryStatuses: statuses}
}

type stubBillingJournal struct {
	journalsvc.BillingJournalService
	calls int
}

func (r *stubBillingJournal) Reconcile(context.Context, time.Time, Scope) error {
	r.calls++
	return nil
}

func TestRecognitionService_CursorResumesAcrossRecognizers(t *testing.T) {
	ctx := testutil.SetupContext()
	envID := types.GetEnvironmentID(ctx)
	asOf := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name          string
		resume        *RecognitionCursor
		failContract  string
		failPrepare   string
		wantContracts []string
		wantInvoices  []string
		wantCursors   []RecognitionCursor
	}{
		{
			name:          "fresh run processes contracts then invoices",
			wantContracts: []string{"c_1", "c_2"},
			wantInvoices:  []string{"inv_1", "inv_2"},
			wantCursors: []RecognitionCursor{
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_1"},
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_2"},
				{EnvironmentID: envID, Kind: RecognizerKindInvoice, UnitID: "inv_1"},
				{EnvironmentID: envID, Kind: RecognizerKindInvoice, UnitID: "inv_2"},
			},
		},
		{
			name:          "resume mid-contracts skips finished contract and runs invoices",
			resume:        &RecognitionCursor{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_1"},
			wantContracts: []string{"c_2"},
			wantInvoices:  []string{"inv_1", "inv_2"},
			wantCursors: []RecognitionCursor{
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_2"},
				{EnvironmentID: envID, Kind: RecognizerKindInvoice, UnitID: "inv_1"},
				{EnvironmentID: envID, Kind: RecognizerKindInvoice, UnitID: "inv_2"},
			},
		},
		{
			name:          "resume mid-invoices skips contracts and finished invoice",
			resume:        &RecognitionCursor{EnvironmentID: envID, Kind: RecognizerKindInvoice, UnitID: "inv_1"},
			wantContracts: nil,
			wantInvoices:  []string{"inv_2"},
			wantCursors: []RecognitionCursor{
				{EnvironmentID: envID, Kind: RecognizerKindInvoice, UnitID: "inv_2"},
			},
		},
		{
			name:          "a failed unit holds the cursor before it, so a retry redoes it",
			failContract:  "c_2",
			wantContracts: []string{"c_1", "c_2"},
			wantInvoices:  []string{"inv_1", "inv_2"},
			wantCursors: []RecognitionCursor{
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_1"},
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_1"},
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_1"},
				{EnvironmentID: envID, Kind: RecognizerKindContract, UnitID: "c_1"},
			},
		},
		{
			name:          "a unit that failed to prepare is not recognized, and the cursor stays at the start",
			failPrepare:   "c_2",
			wantContracts: []string{"c_1"},
			wantInvoices:  []string{"inv_1", "inv_2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			settingsStore := testutil.NewInMemorySettingsStore()
			require.NoError(t, settingsStore.Create(ctx, &settings.Setting{
				ID:            "setting_revrec",
				Key:           types.SettingKeyRevenueRecognitionConfig,
				Value:         map[string]any{"enabled": true},
				EnvironmentID: envID,
				BaseModel:     types.GetDefaultBaseModel(ctx),
			}))

			periodStore := testutil.NewInMemoryAccountingPeriodStore()
			journal := journalsvc.NewJournalService(testutil.NewInMemoryJournalStore(periodStore), accountingperiodsvc.NewAccountingPeriodService(periodStore))
			cRec := &stubRecognizer{kind: RecognizerKindContract, due: []string{"c_1", "c_2"}, fail: tt.failContract, failPrep: tt.failPrepare}
			iRec := &stubRecognizer{kind: RecognizerKindInvoice, due: []string{"inv_1", "inv_2"}}
			billing := &stubBillingJournal{}

			svc := NewRecognitionService(testutil.NewMockPostgresClient(nil), []Recognizer{cRec, iRec}, journal, billing, nil, nil, nil, settingsStore)

			var unitCursors []RecognitionCursor
			err := svc.RunRecognition(ctx, RecognitionRunRequest{
				AsOf:   asOf,
				Resume: tt.resume,
				OnProgress: func(c RecognitionCursor) {
					if c.UnitID != "" && (tt.resume == nil || c != *tt.resume) {
						unitCursors = append(unitCursors, c)
					}
				},
			})
			if failed := tt.failContract + tt.failPrepare; failed != "" {
				require.ErrorContains(t, err, failed)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantContracts, cRec.recognized)
			require.Equal(t, tt.wantInvoices, iRec.recognized)
			require.Equal(t, tt.wantCursors, unitCursors)
			require.Equal(t, 1, billing.calls)
		})
	}
}

func TestRecognitionService_ForecastCombinesAllRecognizers(t *testing.T) {
	ctx := testutil.SetupContext()
	asOf := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	makeEntry := func(srcType types.RevRecEntityType, srcID string, amount int64) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(srcType, srcID).
			WithBusinessDate(time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)).
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
				{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-amount)},
				{Account: types.LedgerAccountRevenue, Amount: decimal.NewFromInt(amount)},
			})).
			Build()
	}

	cRec := &stubRecognizer{
		kind:    RecognizerKindContract,
		matched: []string{"c_1"},
		entries: map[string][]*domainJournal.Entry{"c_1": {makeEntry(types.RevRecEntityTypePOB, "pob_1", 100)}},
	}
	iRec := &stubRecognizer{
		kind:    RecognizerKindInvoice,
		matched: []string{"inv_1"},
		entries: map[string][]*domainJournal.Entry{"inv_1": {makeEntry(types.RevRecEntityTypeInvoice, "inv_1", 50)}},
	}

	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	journal := journalsvc.NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))

	svc := NewRecognitionService(testutil.NewMockPostgresClient(nil), []Recognizer{cRec, iRec}, journal, nil, nil, nil, nil, nil)
	got, err := svc.Forecast(ctx, ForecastRequest{Filter: ForecastFilter{Currency: "usd"}, AsOf: asOf})
	require.NoError(t, err)
	require.Len(t, got, 2)

	saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
	require.NoError(t, err)
	require.Empty(t, saved, "Forecast never writes to the ledger")
}
