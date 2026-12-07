# FLE-2405: Price changes in the usage rollup

Extends `2026-11-17-FLE-2405-usage-rollup-lld.md`. Today eligibility rejects any subscription whose line items
changed mid-period (`price_changed`, `override` in `usage_rollup.go`). This removes those rules by pricing the
wallet the way billing does: from the subscription's line items, each over its own time range.

## Decisions

| # | Decision |
|---|---|
| 1 | Price from subscription line items, not plan prices. Line items carry the time range, overrides and sync state. |
| 2 | Each meter's billing period is cut into **segments** at that meter's line-item starts/ends. Checkpoints store one total per segment. |
| 3 | The hourly job and the wallet read split their windows at segment boundaries. |
| 4 | A change behind a customer's watermark **recomputes that meter's segments** at change time. The watermark does not move. |
| 5 | Changes ahead of the watermark (future-dated, or within ~3h10m of now) need nothing; the job splits on arrival. |
| 6 | The Redis hour containing a boundary is priced at the line item active at the hour's start until the job splits it. |
| 7 | A failed recompute is logged with an error metric; the old row stays. |

## Schema

```
meter_usage_checkpoint (period rows)
  + segment_start, segment_end  timestamptz   -- the meter's usage line item dates, clipped to the period
  unique (tenant, env, customer, meter, period_start, segment_start) WHERE period_start IS NOT NULL
  -- replaces meterusagecheckpoint_period_total; index built CONCURRENTLY (statement_timeout=0)
```

A row holds the meter's usage in [segment_start, segment_end) up to the customer's watermark. Watermark stays one
per customer. The migration drops existing period rows and watermarks; the next job run rebuilds them.

## Segments

```
meterSegments(subs, line items) -> []{meter, periodStart, start, end}:
  per period and meter: cut [periodStart, periodEnd) at the usage line items' start and end dates;
  keep the spans a line item covers
```

## Hourly checkpoint job (`meter_usage_checkpoint.go`)

```
per batch of 500 customers:
  load customers, subscriptions, usage line items, watermarks
  for each customer, each segment:
    window = [max(watermark, segment.start), min(to, segment.end))   # skip if empty
  group the windows: one ClickHouse query per window and aggregation, shared by the batch
  add each (customer, meter) total to its segment's row
```

Segments are read from line items on every run, so a change ahead of the watermark is picked up with no trigger.

Example: meter A, period from Nov 1, rate change at Nov 10 14:00, watermark Nov 10 13:00, `to` Nov 10 15:00.
Segments [Nov 1, Nov 10 14:00) and [Nov 10 14:00, Dec 1); the job adds [13:00, 14:00) to the first row, creates
the second with [14:00, 15:00), and moves the watermark to 15:00.

## Wallet read (`usage_rollup.go`)

```
eligibility: drop price_changed, mid-period line item and override reasons;
             keep commitment, price unit, bucketed, unsupported aggregation.

for li in active usage line items of the period:
  qty  = Σ segment rows of li.meter with segment_start in [li.Start, li.End)
  qty += gap usage in [max(watermark, li.Start), min(now, li.End))
         # ClickHouse gap windows cut at boundaries, one query per piece and aggregation (pieces are rare);
         # a Redis hour containing a boundary goes wholly to the line item active at the hour's start
  cost += price(li).Calculate(qty)                 # same per-line-item pricing as billing
```

## Change ahead of the watermark, inside the Redis window

The read's gap has two parts: ClickHouse for [watermark, cutoff) and Redis hours for [cutoff, now).

| Where T falls | Read |
|---|---|
| [watermark, cutoff) | exact: the ClickHouse gap read is cut at T |
| Redis hours | hours before T at the old line item, hours after T at the new one; the hour containing T wholly at the line item active at its start (old price) |

Once the cutoff passes T (~3h10m later) the job splits at T exactly and reads use the segment rows. So at most one
hour of usage is priced at the old rate, for ~3h after a change; none if T is on the hour. Invoices are unaffected.
Reading that hour from ClickHouse instead would make it exact but adds a query per read for ~3h; not done.

Example: change at 14:20, watermark 11:00, now 16:05. [11:00, cutoff) from ClickHouse at old; 13:00–14:00 old;
14:00–15:00 all old (the approximation); 15:00–16:05 new. ~17:30 the job splits at 14:20 and the wallet is exact.

## Recompute at change time

```
RecomputeCustomerSegments(ctx, customerIDs):          # meter_usage_checkpoint.go
  for each customer batch (500), up to 3 attempts while a watermark moved:
    load the batch (same loader as the job) and the customers' stored period rows
    for each customer with a watermark, comparing segments that start before it:
      stored row whose (meter, period, start, end) is not a current segment -> delete
      current segment with no stored row -> read [start, min(end, watermark)) from ClickHouse, insert
    UpdateCustomerCheckpoints with From = To = watermark: applies only if the watermark is still at From,
      locks it until commit, deletes the rows, inserts the new ones
```

Only changed segments are read, so a price change on one meter rereads that meter alone. A removed boundary needs no
special case: the two old rows are deleted and the merged segment is read. Idempotent: a rerun finds nothing to change.

Example: meter A has a row for [1, 31) and the price changes at day 10, watermark day 15. The row is deleted;
[1, 10) and [10, 15) are read and inserted as rows [1, 10) and [10, 31). The watermark stays at 15.

## Triggers

`UsageRollupService.LineItemsChanged(ctx, subscriptionIDs)` drops the subscriptions' cached line items and runs the
recompute for their customers. Failures are logged and counted (`usage_checkpoint.segment_recomputes`, outcome
`error`); the customer keeps the old rows until the next change or period end.

| Change | Call site |
|---|---|
| Plan price sync V2 | after each page is stamped, for that page's subscriptions |
| Plan price sync V1 | at the end, for every active subscription of the plan, when the tenant has the rollup on |
| Override / version, addon add/remove, plan change, subscription create (backdated included) | `ClearEligibility(subscription)` already runs after each of these commits (`publishSystemEvent`); it now also calls `LineItemsChanged` asynchronously with a 2-minute timeout |

## Tests

| Case | Proves |
|---|---|
| Rate change at T mid-window | job writes two segment rows; read = old×before + new×after |
| Backdated sync behind watermark | meter's row split at sync time; watermark unchanged; other meters not reread |
| Hourly job advances during recompute | watermark check fails, the replacement is skipped and retried (real Postgres test) |
| Future-dated change | the shortened segment is reread with the same total; job splits on arrival |
| Change reverted | both rows replaced by one segment |
| Override from T and backdated override | same as sync, inline trigger |
| Backdated subscription create | new meters filled from start; previously missed usage is counted |
| MAX / COUNT_UNIQUE meter split | segments read directly, totals correct |
| Boundary inside a Redis hour | whole hour at old line item until job splits |
| Parity | wallet cost == invoice compute for the same period |

## PR split

| PR | Contents | Est. lines |
|---|---|---|
| PR5: segments | schema + index, repo (`segment_start`, `segment_end`, `DeleteTotalIDs`), hourly job per segment, `RecomputeCustomerSegments`, snapshot merges a meter's segment rows, metrics | ~400 + tests |
| PR6: line items and triggers | price the read from the subscription's line items (cached per subscription), per-line-item usage; drop `price_changed` / mid-period / override eligibility; `LineItemsChanged` from plan sync and subscription writes | ~250 + tests |

Eligibility stays until PR6, so PR5 changes nothing customer-facing: subscriptions with price changes only join
the rollup once their segments are kept correct.

## Out of scope

Late events, event deletion and the snapshot race stay as listed in the LLD.
