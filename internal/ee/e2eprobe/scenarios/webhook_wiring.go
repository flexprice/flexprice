package scenarios

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
)

// webhookWiring notices a region whose webhooks never reach the probe: every
// clone must produce at least a customer.created and every alert a webhook,
// so a long silence after one was owed means the tenant is not wired to this
// inbox, which is a setup need for the operator rather than a product failure.
type webhookWiring struct{}

func newWebhookWiring(scenario.Deps) *webhookWiring { return &webhookWiring{} }

func (*webhookWiring) Name() string               { return "webhook-wiring" }
func (*webhookWiring) Kind() e2eprobe.Kind        { return e2eprobe.KindProbe }
func (*webhookWiring) Requires() []e2eprobe.Trait { return nil }

func (*webhookWiring) Run(_ context.Context, sc *scenario.Context) e2eprobe.Result {
	silence := sc.Suite().Tenant.Webhooks.SilenceAfter.Duration
	uptime := sc.Now().Sub(sc.StartedAt())
	if uptime < silence {
		return sc.Skip("warmup", fmt.Sprintf("probe up for %s, silence threshold %s", uptime.Round(time.Minute), silence))
	}
	last := sc.Inbox().LastReceived()
	if sc.World().Ephemerals().Registered("customer") == 0 {
		// Without clones the only webhooks owed are the ones other scenarios
		// noted; silence counts from the first of them.
		owed := sc.Inbox().FirstDue()
		switch {
		case owed.IsZero():
			return sc.Skip("warmup", "no customer created and no alert fired yet, so no webhook was due")
		case last.IsZero() && sc.Now().Sub(owed) < silence:
			return sc.Skip("warmup", fmt.Sprintf("a webhook has been owed for %s, silence threshold %s", sc.Now().Sub(owed).Round(time.Minute), silence))
		}
	}
	if !last.IsZero() {
		sc.Attr("last_webhook", last.UTC().Format(time.RFC3339))
	}
	if last.IsZero() || sc.Now().Sub(last) > silence {
		return sc.Blocked("webhook_silence", fmt.Sprintf("no webhook reached this probe in %s; route the tenant's webhooks to this probe's /webhook (webhook.tenants in the server config, or a Svix endpoint)", silence))
	}
	return sc.Result("webhook_wiring")
}
