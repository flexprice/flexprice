# Daily usage checkpoints (FLE-2405 redesign)

Status: proposal, for review. Replaces the line-item segment checkpoints in #3680.

## 1. The problem

Today a checkpoint row holds a customer's usage of one meter **for one price**: from the line item's start to its end.

So when a price changes, the stored rows become wrong and must be repaired:

- A plan price change rewrites the rows of every checkpointed customer on that plan.
- Each repair re-reads ClickHouse from the customer's own period start. That is about one query per customer.
- A backdated subscription edit is never repaired, so the wallet stays wrong until the period ends.

Sarvam numbers: 2.63M subscriptions with 974k different period starts. Their Dec-1 price change created about 20M new line items. With the current design, a change like that means about 100k ClickHouse queries at once.

## 2. The idea

Store **usage per time range** (one UTC day by default), not per price. Apply prices only when the wallet is read.

A row is: customer, meter, start time, end time, total.

A row never mentions a price, a line item or a subscription. So a price change never makes it wrong, and nothing ever needs repairing.

| | Today (segments) | Daily rows |
|---|---|---|
| A row holds | usage of one meter for one price | usage of one meter for one time range (a UTC day by default) |
| Plan price change | repair every customer's rows | nothing to do |
| Backdated subscription edit | wallet wrong until period end | correct, prices are applied at read time |
| Hourly job | reads subscriptions and line items | reads only usage |

## 3. How it works

### Tables

- **New `meter_usage_daily_rollup`**: `customer_id, meter_id, start_time, end_time, total`, plus tenant and environment. Unique on (tenant, environment, customer, meter, start_time).
  - Today every row is one whole UTC day: `start_time` is midnight and `end_time` the next midnight.
  - Timestamps, not dates, so a row can later be split at any instant. For example, a day can be split at a price change into 00:00-15:22 and 15:22-24:00, and then that day needs no ClickHouse read. Not built now.
- **Existing watermark table, kept as is**: one row per customer, "usage is checkpointed up to this time". No watermark means the customer has never been checkpointed.
- **`meter_usage_checkpoints` goes back to never-reset meters only.** Those rows (`period_start IS NULL`) are a separate feature and are not touched.

### Hourly job

Every hour, for the customers who had usage in the hour being finalized, plus up to 500 customers evaluated as eligible that have an active or trialing subscription and no watermark, in batches of 500:

1. **Customer already has a watermark:** read usage from the watermark to the cutoff from ClickHouse, grouped by customer, meter and UTC day. Add it to the row covering that day. Move the watermark. This is one query per batch, because every customer reads the same hour.
2. **Customer has no watermark (first checkpoint):** find their earliest period start among active and trialing subscriptions. Read from the earliest start in the batch to the cutoff, grouped by customer, meter and UTC day. Skip days before each customer's own start. Write one row per day and set the watermark. Still one query per batch.

Every checkpointable meter is stored: SUM, COUNT and MAX. COUNT_UNIQUE, bucketed and never-reset meters are left out, as today. Subscriptions are only used to find where the first checkpoint starts.

The watermark moves with the same compare-and-set as today, so a re-run never adds the same hour twice.

Without the second group, an eligible customer with no usage since usage rollup started never gets a watermark, and every wallet read reads its whole period from ClickHouse. The cap spreads a backlog of them over several runs. They are found by paging eligible customers by id and dropping those with a watermark, about one page of 500 per 115k customers scanned.

The job reads ClickHouse **with `FINAL`**. `meter_usage` is a ReplacingMergeTree: a redelivered event leaves a duplicate row until ClickHouse merges it. A total stored in Postgres stays forever, so it must not count a duplicate.

### Wallet read

For each usage line item of the current period:

1. **Rows fully inside the line item's dates:** sum them from Postgres.
2. **Partial rows at the edges:** read that part of the day directly from ClickHouse, on every read. No cache. Two cases:
   - the period starts mid-day (for example 09:30 UTC);
   - a price changed mid-day (for example 15:22 UTC).
3. **After the watermark:** ClickHouse gap read and Redis hours, as today.

Then price each line item on its own quantity, as today.

The partial-day and gap reads run **without `FINAL`**, like today's wallet read. They are read again on every request, so a duplicate that is not merged yet is a short overcount that goes away after the merge. Effects:

- **Split day:** both parts of the day are read from ClickHouse. A duplicate not merged yet overcounts that day for a short time: a stored 10 can read as 6 + 6 = 12.
- **First day:** a short overcount until the merge, the same as today's wallet.
- These days are at least 3 hours old, so most of their duplicates are already merged.

Today's gap read in `PeriodQuantities` uses `FINAL`; it is dropped as part of this change.

### Example

Period starts Nov 29 09:30 UTC. Plan price changes from A to B on Dec 1 at 15:22 UTC. Watermark is Dec 10 08:00.

| Line item | Dates | Quantity comes from |
|---|---|---|
| A | Nov 29 09:30 to Dec 1 15:22 | ClickHouse for Nov 29 09:30-24:00, Nov 30 row, ClickHouse for Dec 1 00:00-15:22 |
| B | Dec 1 15:22 to now | ClickHouse for Dec 1 15:22-24:00, Dec 2 to Dec 9 rows, Dec 10 row (up to 08:00), then ClickHouse gap and Redis after 08:00 |

A split day is read from ClickHouse in two parts, one query per part and aggregation. The stored Dec 1 row is not used.

### Price changes

Nothing runs when a price changes. The next wallet read uses the new line items:

- If the change is on a day boundary, there is no extra query.
- If it is mid-day, each read of that customer makes two small ClickHouse queries for that day (one per side of the change), until the period ends.

Sarvam's Dec-1 change happened at 10:11, 10:12 and 15:22 UTC, when plan sync ran. So mid-day is the normal case.

### Cost of reading partial days without a cache

Each partial day is one single-customer ClickHouse query over less than 24 hours, without `FINAL`, on every wallet read:

- About half of Sarvam's subscriptions (1.4M) start mid-day, so their reads always make this query for the first day.
- After a mid-day price change, every read makes two more for that day.

This is far cheaper than today's month-long read, but a fast read is no longer free of ClickHouse for those customers. If it shows up in latency or ClickHouse load, split rows at those instants (the timestamp columns allow it) rather than adding a cache.

## 4. Load for Sarvam

From the last 30 days: about 20k to 34k active customers a day, about 4.7 meters each.

| | Daily rows |
|---|---|
| New rows per day | 96k to 159k |
| Rows after two months | about 8 to 9M, 2 to 3 GB with the index (no cleanup yet, see section 8) |
| Hourly writes | same as today: one upsert per active customer and meter |
| Wallet read | about 150 rows summed (5 meters × 30 days), one index scan, plus one small ClickHouse query per partial-day piece |
| First checkpoint | about 4M rows written once, in batches, off-peak |
| ClickHouse, first checkpoint | one query per 500 customers instead of one per customer |

## 5. What changes in the code

Only three changes. Everything else in usage rollup stays as it is: Redis ingestion, eligibility and its write hooks, shadow mode, metrics, and pricing each line item at read time.

**1. Checkpoint job: store usage per day.**

- New `meter_usage_daily_rollup` table and repository.
- The job writes day rows instead of one total per segment, as in section 3. It keeps the watermark table and its compare-and-set.
- Segment logic leaves the job: `meterSegments` in the job, per-segment windows, period-end clamping.

**2. Read path: read the day rows.**

- `PeriodQuantities` sums the day rows inside each line item's dates instead of reading segment rows.
- Partial days at the edges are read from ClickHouse, without `FINAL`, no cache.
- The gap read after the watermark drops `FINAL`.

**3. Remove the price-change repair.**

- `RecomputeCustomerSegments`, `recomputeSegments`, the shrink path, `LineItemsChanged` and its plan sync triggers.
- The segment columns on `meter_usage_checkpoints` and the three #3680 migrations that add them (not released yet).

Net: about 300 fewer lines, and the job no longer knows about subscriptions or prices.

## 6. Migrations

1. Create `meter_usage_daily_rollup`.
2. Delete the existing usage rollup watermarks. They come from the old job (only the e2e shadow tenants have them) and have no day rows behind them, so the next active hour runs a first checkpoint for those customers.

The old period rows in `meter_usage_checkpoints` (`period_start IS NOT NULL`) are no longer read. Deleting them and dropping `period_start` can be done later.

## 7. Rollout

1. Turn usage rollup off (`usage_rollup.enabled: false`) before the deploy, and deploy outside :10-:20. The migration deletes the watermarks; a checkpoint run of the old version committing after that would write a watermark with no daily rows behind it. Check migrations ran, then turn usage rollup back on.
2. Shadow on the e2e tenants. Compare shadow reads for a few days.
3. Sarvam shadow. Enable at night IST, because the first checkpoint lands in the first runs.
4. Sarvam served. Roll back by removing the tenant from the list: reads go back to ClickHouse at once, invoices are never affected.

## 8. Known gaps (handled later)

- **Backdated new subscription before the first checkpoint:** if a subscription's period starts before the customer's first checkpoint, the days in between have no rows. The wallet under-counts them until the period renews. Fix later with a "covered from" date on the watermark.
- **Missed eligibility hook:** if a write path forgets `ClearEligibility`, the customer stays eligible. Fix later with an expiry on the eligibility flag.
- **India consumer metrics are off:** ingestion cannot be seen or alerted on in India.
- **Retention:** day rows are never deleted yet, about 150k a day for Sarvam. Add a daily cleanup of rows older than about two periods before the table gets large.
- **Partial-day reads are one ClickHouse query per window per aggregation:** usually 1 to 3 per read for Sarvam. If that shows up in latency, read all of a customer's partial windows (and the gap after the watermark) in one query, grouped by meter and window.
