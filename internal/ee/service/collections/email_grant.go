package collections

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// A Nylas notification names only the grant, so these reads go across tenants, keep only rows in their mailbox's
// tenant and environment, and read the writer since a replica may lag.

type grantThreadMatch struct {
	ThreadID       string
	TenantID       string
	EnvironmentID  string
	EntityType     types.SystemEntityType
	EntityID       string
	ConnectionID   string
	MailboxAddress string
}

type grantMailboxes map[string]*connection.Connection

func (m grantMailboxes) holder(connectionID, tenantID, environmentID string) *connection.Connection {
	c := m[connectionID]
	if c == nil || c.TenantID != tenantID || c.EnvironmentID != environmentID {
		return nil
	}

	return c
}

func (p *conversationService) grantThreads(ctx context.Context, mailboxes grantMailboxes, providerThreadID string) ([]*grantThreadMatch, error) {
	if len(mailboxes) == 0 {
		return nil, nil
	}

	threads, err := p.EmailThreadRepo.List(types.WithForceWriter(ctx), &types.EmailThreadFilter{
		QueryFilter:       types.NewNoLimitQueryFilter(),
		AcrossTenants:     true,
		ConnectionIDs:     lo.Keys(mailboxes),
		Provider:          types.EmailProviderNylas,
		ProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil {
		return nil, err
	}

	return matchGrantThreads(threads, mailboxes), nil
}

// threadConnectionIDs is each mailbox the threads were sent from, once.
func threadConnectionIDs(threads []*emailthread.EmailThread) []string {
	ids := make([]string, 0, len(threads))
	seen := make(map[string]bool, len(threads))

	for _, t := range threads {
		id := lo.FromPtr(t.ConnectionID)
		if id == "" || seen[id] {
			continue
		}

		seen[id] = true
		ids = append(ids, id)
	}

	return ids
}

func (p *conversationService) grantThreadMailboxes(ctx context.Context, threads []*emailthread.EmailThread, grantHash string) (grantMailboxes, error) {
	ids := threadConnectionIDs(threads)
	if len(ids) == 0 {
		return nil, nil
	}

	conns, err := p.ConnectionRepo.List(types.WithForceWriter(ctx), &types.ConnectionFilter{
		ProviderType:  types.SecretProviderNylas,
		ConnectionIDs: ids,
		AcrossTenants: true,
	})
	if err != nil {
		return nil, err
	}

	held := lo.Filter(conns, func(c *connection.Connection, _ int) bool {
		return utils.MapString(c.Metadata, "grant_hash") == grantHash
	})

	return lo.KeyBy(held, func(c *connection.Connection) string { return c.ID }), nil
}

func matchGrantThreads(threads []*emailthread.EmailThread, mailboxes grantMailboxes) []*grantThreadMatch {
	var matches []*grantThreadMatch

	for _, t := range threads {
		c := mailboxes.holder(lo.FromPtr(t.ConnectionID), t.TenantID, t.EnvironmentID)
		if c == nil {
			continue
		}

		matches = append(matches, &grantThreadMatch{
			ThreadID:       t.ID,
			TenantID:       t.TenantID,
			EnvironmentID:  t.EnvironmentID,
			EntityType:     t.EntityType,
			EntityID:       t.EntityID,
			ConnectionID:   c.ID,
			MailboxAddress: utils.MapString(c.Metadata, "email_address"),
		})

		if len(matches) == 2 {
			break
		}
	}

	return matches
}

func (p *conversationService) grantEmails(ctx context.Context, mailboxes grantMailboxes, filter *types.EmailLogFilter) ([]*emaillog.EmailLog, error) {
	if len(mailboxes) == 0 {
		return nil, nil
	}

	filter.AcrossTenants, filter.AllDirections = true, true
	filter.ConnectionIDs, filter.Provider = lo.Keys(mailboxes), types.EmailProviderNylas

	logs, err := p.EmailLogRepo.List(types.WithForceWriter(ctx), filter)
	if err != nil {
		return nil, err
	}

	return lo.Filter(logs, func(l *emaillog.EmailLog, _ int) bool {
		return mailboxes.holder(lo.FromPtr(l.ConnectionID), l.TenantID, l.EnvironmentID) != nil
	}), nil
}

type unmatchedGrantThread struct {
	threadVisible bool
	marked        []*emaillog.EmailLog
	sendActive    bool
}

// readUnmatchedGrantThread reads sends, then marks, then the thread: a send records or marks in one commit and a
// mark clears only once its thread exists, so this order misses no send moving on between reads.
func (p *conversationService) readUnmatchedGrantThread(ctx context.Context, grantHash, providerThreadID string) (*unmatchedGrantThread, error) {
	holders, err := service.NewMailboxService(p.ServiceParams).GrantHolders(ctx, grantHash)
	if err != nil {
		return nil, err
	}

	mailboxes := grantMailboxes(holders)
	// A queued email with a stamped key may be out unrecorded: the stamp is committed before each send.
	queued, err := p.grantEmails(ctx, mailboxes, &types.EmailLogFilter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
	})
	if err != nil {
		return nil, err
	}

	state := &unmatchedGrantThread{
		sendActive: lo.SomeBy(queued, func(l *emaillog.EmailLog) bool { return l.Metadata[types.EmailMetaKeyFirstUsed] != "" }),
	}

	marked, err := p.grantEmails(ctx, mailboxes, &types.EmailLogFilter{
		QueryFilter:              &types.QueryFilter{Limit: lo.ToPtr(2)},
		PendingProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil {
		return nil, err
	}

	state.marked = marked

	threads, err := p.grantThreads(ctx, mailboxes, providerThreadID)
	if err != nil {
		return nil, err
	}

	state.threadVisible = len(threads) > 0

	return state, nil
}
