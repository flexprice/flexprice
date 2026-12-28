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

// A Nylas notification names only the grant, so the reads here find its mailboxes, threads and emails across tenants
// through the filters' AcrossTenants flag. Each row is kept only when it shares its mailbox's tenant and environment,
// and every follow-up runs scoped to them. They read the writer: a row committed moments ago may not have reached a
// replica yet.

// grantThreadMatch is a live thread of a grant's provider conversation, found across tenants.
type grantThreadMatch struct {
	ThreadID       string
	TenantID       string
	EnvironmentID  string
	EntityType     types.SystemEntityType
	EntityID       string
	ConnectionID   string
	MailboxAddress string
}

// grantMailboxes are the published Nylas mailboxes holding a grant, in any tenant, by id.
type grantMailboxes map[string]*connection.Connection

// grantHolders returns the published Nylas mailboxes, in any tenant, whose grant has hash grantHash.
func grantHolders(ctx context.Context, p service.ServiceParams, grantHash string) (grantMailboxes, error) {
	conns, err := p.ConnectionRepo.List(types.WithForceWriter(ctx), &types.ConnectionFilter{
		ProviderType: types.SecretProviderNylas, GrantHash: grantHash, AcrossTenants: true,
	})
	if err != nil {
		return nil, err
	}
	return lo.KeyBy(conns, func(c *connection.Connection) string { return c.ID }), nil
}

// holder returns the mailbox a row names when the row shares its tenant and environment, or nil.
func (m grantMailboxes) holder(connectionID, tenantID, environmentID string) *connection.Connection {
	c := m[connectionID]
	if c == nil || c.TenantID != tenantID || c.EnvironmentID != environmentID {
		return nil
	}
	return c
}

// grantThreads returns up to two live threads of the provider thread in the grant's mailboxes.
func grantThreads(ctx context.Context, p service.ServiceParams, mailboxes grantMailboxes, providerThreadID string) ([]*grantThreadMatch, error) {
	if len(mailboxes) == 0 {
		return nil, nil
	}
	threads, err := p.EmailThreadRepo.List(types.WithForceWriter(ctx), &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), AcrossTenants: true, ConnectionIDs: lo.Keys(mailboxes),
		Provider: types.EmailProviderNylas, ProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil {
		return nil, err
	}
	return matchGrantThreads(threads, mailboxes), nil
}

// providerThreads returns the live Nylas threads, in any tenant, recorded for the provider thread. A provider thread
// id is unique only within one mailbox, so the caller keeps a thread only when its mailbox holds the webhook's grant.
func providerThreads(ctx context.Context, p service.ServiceParams, providerThreadID string) ([]*emailthread.EmailThread, error) {
	return p.EmailThreadRepo.List(types.WithForceWriter(ctx), &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), AcrossTenants: true,
		Provider: types.EmailProviderNylas, ProviderThreadIDs: []string{providerThreadID},
	})
}

// grantThreadMailboxes loads the published Nylas mailboxes the threads name, by id, and keeps those holding the grant
// whose hash is grantHash.
func grantThreadMailboxes(ctx context.Context, p service.ServiceParams, threads []*emailthread.EmailThread, grantHash string) (grantMailboxes, error) {
	ids := lo.Uniq(lo.FilterMap(threads, func(t *emailthread.EmailThread, _ int) (string, bool) {
		return lo.FromPtr(t.ConnectionID), lo.FromPtr(t.ConnectionID) != ""
	}))
	if len(ids) == 0 {
		return nil, nil
	}
	conns, err := p.ConnectionRepo.List(types.WithForceWriter(ctx), &types.ConnectionFilter{
		ProviderType: types.SecretProviderNylas, ConnectionIDs: ids, AcrossTenants: true,
	})
	if err != nil {
		return nil, err
	}
	held := lo.Filter(conns, func(c *connection.Connection, _ int) bool {
		return utils.MapString(c.Metadata, "grant_hash") == grantHash
	})
	return lo.KeyBy(held, func(c *connection.Connection) string { return c.ID }), nil
}

// matchGrantThreads keeps up to two threads whose mailbox is one of mailboxes, in the mailbox's tenant and environment.
func matchGrantThreads(threads []*emailthread.EmailThread, mailboxes grantMailboxes) []*grantThreadMatch {
	var matches []*grantThreadMatch
	for _, t := range threads {
		c := mailboxes.holder(lo.FromPtr(t.ConnectionID), t.TenantID, t.EnvironmentID)
		if c == nil {
			continue
		}
		matches = append(matches, &grantThreadMatch{
			ThreadID: t.ID, TenantID: t.TenantID, EnvironmentID: t.EnvironmentID, EntityType: t.EntityType, EntityID: t.EntityID,
			ConnectionID: c.ID, MailboxAddress: utils.MapString(c.Metadata, "email_address"),
		})
		if len(matches) == 2 {
			break
		}
	}
	return matches
}

// grantEmails returns the grant's mailbox emails matching filter, each in its mailbox's tenant and environment.
func grantEmails(ctx context.Context, p service.ServiceParams, mailboxes grantMailboxes, filter *types.EmailLogFilter) ([]*emaillog.EmailLog, error) {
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

// unmatchedGrantThread is what is stored about a grant's provider thread that had no dunning thread.
type unmatchedGrantThread struct {
	// threadVisible is whether a live thread is now recorded for it.
	threadVisible bool
	// marked lists up to two sent emails whose pending provider thread it is.
	marked []*emaillog.EmailLog
	// sendActive is whether a send from one of the grant's mailboxes may be out and is not yet recorded.
	sendActive bool
}

// readUnmatchedGrantThread reads the in-progress sends, then the marks, then the thread. A send ends by recording its
// thread or marking itself in one commit, and a mark is cleared only once its thread exists, so reading in that
// order cannot miss a send that moves on between the reads.
func readUnmatchedGrantThread(ctx context.Context, p service.ServiceParams, grantHash, providerThreadID string) (*unmatchedGrantThread, error) {
	mailboxes, err := grantHolders(ctx, p, grantHash)
	if err != nil {
		return nil, err
	}
	// A queued email with a stamped key may be out unrecorded: the stamp is committed before each send.
	queued, err := grantEmails(ctx, p, mailboxes, &types.EmailLogFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
	})
	if err != nil {
		return nil, err
	}
	state := &unmatchedGrantThread{
		sendActive: lo.SomeBy(queued, func(l *emaillog.EmailLog) bool { return l.Metadata[service.EmailMetaKeyFirstUsed] != "" }),
	}
	marked, err := grantEmails(ctx, p, mailboxes, &types.EmailLogFilter{
		QueryFilter: &types.QueryFilter{Limit: lo.ToPtr(2)}, PendingProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil {
		return nil, err
	}
	state.marked = marked
	threads, err := grantThreads(ctx, p, mailboxes, providerThreadID)
	if err != nil {
		return nil, err
	}
	state.threadVisible = len(threads) > 0
	return state, nil
}
