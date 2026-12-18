package testutil

import (
	"context"

	domainAnalytics "github.com/flexprice/flexprice/internal/domain/analytics"
)

var _ domainAnalytics.ReportsRepository = (*InMemoryReportsRepo)(nil)

// InMemoryReportsRepo returns canned report rows.
type InMemoryReportsRepo struct {
	On                bool
	Max               int
	Columns           []domainAnalytics.ReportColumn
	Rows              [][]string
	Err               error
	Last              *domainAnalytics.ResolvedView
	LastTenantID      string
	LastEnvironmentID string
	ARRResult         *domainAnalytics.ARRWaterfallResult
	LastARRQuery      *domainAnalytics.ARRWaterfallQuery
}

func (r *InMemoryReportsRepo) Enabled() bool { return r.On }

func (r *InMemoryReportsRepo) MaxRows() int { return r.Max }

func (r *InMemoryReportsRepo) ReportColumns(_ *domainAnalytics.ResolvedView, _, _ string) ([]domainAnalytics.ReportColumn, error) {
	return r.Columns, r.Err
}

func (r *InMemoryReportsRepo) RunReport(_ context.Context, rv *domainAnalytics.ResolvedView, tenantID, environmentID string) (*domainAnalytics.ReportResult, error) {
	r.Last, r.LastTenantID, r.LastEnvironmentID = rv, tenantID, environmentID
	if r.Err != nil {
		return nil, r.Err
	}
	return &domainAnalytics.ReportResult{Columns: r.Columns, Rows: r.Rows}, nil
}

func (r *InMemoryReportsRepo) QueryARRWaterfall(_ context.Context, q *domainAnalytics.ARRWaterfallQuery) (*domainAnalytics.ARRWaterfallResult, error) {
	r.LastARRQuery = q
	if r.Err != nil {
		return nil, r.Err
	}
	if r.ARRResult == nil {
		return &domainAnalytics.ARRWaterfallResult{
			Currencies: []string{},
			Totals:     []domainAnalytics.ARRWaterfallPeriodTotal{},
			Items:      []domainAnalytics.ARRWaterfallItem{},
		}, nil
	}
	return r.ARRResult, nil
}
