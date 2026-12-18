package export

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	maxScopedReportCustomers = types.MaxReportFilteredCustomers
)

// customerScope restricts exports to filtered customers.
type customerScope struct {
	repo customer.Repository
	max  int
}

func newCustomerScope(repo customer.Repository, max int) customerScope {
	return customerScope{repo: repo, max: max}
}

// scoped is false without a filter.
func (s customerScope) resolve(ctx context.Context, request *dto.ExportRequest) (refs []customer.Ref, scoped bool, err error) {
	filter := request.SourceConfig.GetCustomerFilter()
	if filter == nil {
		return nil, false, nil
	}
	if s.repo == nil {
		return nil, true, ierr.NewError("customer repository not configured").
			WithHint("Customer filters are unavailable").
			Mark(ierr.ErrSystem)
	}
	ctx = types.SetTenantID(ctx, request.TenantID)
	ctx = types.SetEnvironmentID(ctx, request.EnvID)
	refs, err = s.repo.ListRefsByFilter(ctx, filter, s.max)
	return refs, true, err
}

// idListFilter keeps the stored filter's status.
func idListFilter(stored *types.CustomerFilter, ids []string) *types.CustomerFilter {
	f := statusFilter(stored)
	f.CustomerIDs = ids
	return f
}

// statusFilter is an unpaged filter with the stored filter's status.
func statusFilter(stored *types.CustomerFilter) *types.CustomerFilter {
	f := &types.CustomerFilter{QueryFilter: types.NewNoLimitQueryFilter()}
	status := stored.GetStatus()
	if status == "" {
		f.Filters = []*types.FilterCondition{}
		return f
	}
	f.QueryFilter.Status = lo.ToPtr(types.Status(status))
	return f
}

func refIDs(refs []customer.Ref) []string {
	return lo.Map(refs, func(r customer.Ref, _ int) string { return r.ID })
}

// externalIDs returns the filtered customers' external ids; matchesNone is true when a filter matches no one.
func (s customerScope) externalIDs(ctx context.Context, request *dto.ExportRequest) (ids []string, matchesNone bool, err error) {
	refs, scoped, err := s.resolve(ctx, request)
	if err != nil || !scoped {
		return nil, false, err
	}

	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if ref.ExternalID == "" {
			continue
		}
		if _, ok := seen[ref.ExternalID]; ok {
			continue
		}
		seen[ref.ExternalID] = struct{}{}
		ids = append(ids, ref.ExternalID)
	}
	return ids, len(ids) == 0, nil
}
