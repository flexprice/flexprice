# Transactions: Bank Statement Matching — Design ERD

Status: Implemented on `dev-payment` · Owner: Transactions · Last updated: 2026-12-04

Scope: the Transactions surface. Bank statement lines are imported, matched to a customer and that customer's
invoices, and confirmed by a person into payments, invoices and wallets. Payments that already name their invoice
(gateways, payment links, Record payment, API) are matched by the system and only listed.

---

## 1. Problem statement

Finance teams receive customer money by bank transfer and must tie each statement line to the right invoices. Lines
rarely carry a clean invoice number: the payer name is abbreviated, the reference is free text, and one transfer may
pay several invoices or more than is owed. Unconfirmed money must never reach `payments` or invoices: a person decides
where each line's money goes, and only that decision writes.

## 2. Goals and non-goals

Goals:

- Import CSV, XLSX, legacy XLS and HTML/XML statement exports; detect columns, account, currency and date order.
- Stage every credit as a bank line; suggest a customer and a split; never move money before a person confirms.
- Confirm writes payments, invoice balances and wallet credit in one transaction; undo reverses it while every effect
  is still internal.
- One Transactions list: every bank line and every payment that arrived without one, with per-currency totals.
- AI reads every imported line to name the payer, with rules as the fallback.

Non-goals:

- Processor payout settlement (Stripe/Razorpay batch payouts). A payout line is reviewed and ignored by hand.
- Reversing what an invoice becoming paid triggered (subscription activation, provider mark-paid) on undo.
- Debit rows, refunds and chargebacks: debits are skipped at import.
- Journal entries for money kept as wallet credit (§14).

## 3. Bank lines and payments

Cash application lists only bank statement lines: every row is a `bank_transactions` row (`kind: bank_transaction`),
confirmed by a person (`matched_by: USER`) or by auto-apply (`matched_by: SYSTEM`). Gateway, payment-link, recorded and
API payments live in `payments` and are listed on the Payments tab (`GET /payments`), never here.

A confirmed line writes payments with `bank_transaction_id` set; they are not rows of their own, the line shows them.
Payments never go through matching: classify, the AI, the reclassify on invoice change and Resume read only
`bank_transactions`, and confirm, edit, ignore, duplicate and reopen take a bank line id (a payment id is 404).

## 4. Data model

### 4.1 Tables

**`bank_transactions`** (tenant, environment and base columns, plus):

| Group | Column | Meaning |
| --- | --- | --- |
| Line as read | `fingerprint` | `fp:` + 40 hex over account key, value date, signed amount, currency, the bank's transaction id (else the reference/UTR), normalized narration, balance and occurrence; unique per environment while published |
| | `transaction_key` | `txn:` + 40 hex over account key and the bank's transaction id; unique per environment while published, so a repeat with other details is `CONFLICT` at import, in the same file too |
| | `file_sha256`, `file_name` | the statement file |
| | `amount`, `currency`, `value_date` | the credit |
| | `narration` | the narration, then ` · ` and the reference column when the statement has one |
| | `payer_name` | from a payer column, else read out of the narration; a row whose payer is longer than 255 characters is `UNPARSEABLE` |
| | `payer_account` | from a payer/remitter account column, when present; longer than 100 characters is `UNPARSEABLE` |
| | `source` | how the line reached flexprice, set on every write and immutable: `statement_upload` (an uploaded statement or a line typed in the upload); bank feeds and gateway payouts would be later values. Shown on the bank line in the transactions list and detail; not a filter |
| State | `reconciliation_status` | `PENDING`, `CONFIRMED`, `IGNORED`, `DUPLICATE` |
| | `ignore_reason` | the reason a person gave for the last ignore or undo |
| | `duplicate_of_id` | the line this one repeats |
| Suggestion (matching only, only while PENDING) | `classification`, `classification_version`, `classified_at` | the verdict (§6) and when |
| | `suggested_customer_id`, `suggested_split` | where matching would put the money |
| | `match_evidence` | JSON: `customer_source`, `customer_signals`, `reasons`, `ai_status`, `ai`, `confidence`, `rule_fired`, `candidates`, `payer_guessed`, `displaced_by`, `auto_applied`, `auto_apply_error` |
| Person's choice (frozen once CONFIRMED) | `customer_id`, `split` | the customer and split to confirm |
| | `confirmed_by`, `confirmed_at` | set on confirm, cleared on undo; responses add `confirmed_by_name` (the user's name, else email; "Bank auto-apply" for the system) and `ignore.by_name`, read once per page |

A split is `{lines: [{invoice_id, amount}], credit_amount, written_off_amount}`; the parts add up to the line's amount.

**`payments`** gains `bank_transaction_id` (nullable). A confirmation writes one payment per invoice (destination
`INVOICE`) and, for money kept as credit, one with destination `WALLET` (`destination_id` = the prepaid wallet).

**`customer_aliases`**: `customer_id`, `kind` (`ACCOUNT`, `NAME`), `value_normalized`, `source_type`
(`BANK_TRANSACTION`), `source_id` (the line). One published alias per kind and value. Learned on confirm (the payer
account; a name only from a payer column and never a generic one); the latest confirmation wins; undo turns the
line's aliases off. A name is stored as `customerdirectory.NormalizeName` gives it (lower case, punctuation as
spaces, trailing legal suffixes dropped), the same normalizer the contract customer match and the name stage use.

**Setting `bank_statement_accounts`** remembers each bank account's mapping, date order and currency, keyed by the
account key. The account key is `acct:` + 32 hex of the whole normalized account number (digits, masked digits as `X`,
or the IBAN) when the statement states one, else the label in lower case; only `XXXX` + the last four digits is shown or
stored, so two accounts ending in the same digits stay apart. Digits in a file name count only as a run of nine or more
that does not start with a date (`27112026…`, `20261209153012` are export stamps), after an account marker (`acct_1234`)
or after a mask (`XXXX1234`); the file name's words never name an account. Every write (commit, or the settings API)
merges the accounts it names under an advisory lock; the settings API forgets an account sent as `null`.

**Which account an upload is under.** A `bank_account_label` the person sends wins on preview and commit: a remembered
account with that label (case ignored) keeps its key, so a renamed file's rows read `ALREADY_IMPORTED` or `CONFLICT`; a
new label names the detected account number, or is an account of its own when the file has none. Without a choice the
account number the statement names decides. With neither, preview and commit are a 400 ("Choose the bank account this
statement is from") whose `details.known_accounts` lists the remembered accounts. The response's `bank_account_label`
is the account in use, `bank_account_chosen` says it is the person's, and `known_accounts` (label, masked number, bank,
currency) feeds the picker.

| Index | Query it serves |
| --- | --- |
| `bank_transactions (tenant, env, fingerprint) WHERE published`, unique | import dedupe; concurrent uploads |
| `bank_transactions (tenant, env, transaction_key) WHERE transaction_key IS NOT NULL AND published`, unique | one line per bank transaction id, enforced at insert |
| `bank_transactions (tenant, env, file_sha256)` | import progress, Resume, the imports list, the `file_sha256` filter |
| `bank_transactions (tenant, env, reconciliation_status, value_date)` | classify's walk over pending lines; invoice candidates |
| `payments (tenant, env, bank_transaction_id) WHERE NOT NULL` | a line's payments (drawer, undo, `can_undo`) |
| `customer_aliases (tenant, env, kind, value_normalized) WHERE published`, unique | alias lookup |

### 4.2 Diagram

```mermaid
erDiagram
  bank_transactions ||--o{ payments : "confirm writes"
  bank_transactions }o--o| customers : "customer_id, suggested_customer_id"
  customer_aliases }o--|| customers : "resolves to"
  customer_aliases }o--o| bank_transactions : "learned from"
  payments }o--o| invoices : "destination INVOICE"
  payments }o--o| wallets : "destination WALLET"
  wallet_transactions }o--|| wallets : ""
  wallet_transactions }o--o| payments : "credit for"
  invoices }o--|| customers : ""
  wallets }o--|| customers : ""

  bank_transactions {
    string id PK
    string fingerprint
    string transaction_key
    string file_sha256
    decimal amount
    string currency
    timestamptz value_date
    text narration
    string payer_name
    string payer_account
    string source
    string reconciliation_status
    string classification
    jsonb suggested_split
    jsonb match_evidence
    string customer_id
    jsonb split
    timestamptz confirmed_at
  }
  payments {
    string id PK
    string destination_type
    string destination_id
    string bank_transaction_id FK
    decimal amount
    string payment_status
  }
  customer_aliases {
    string id PK
    string customer_id FK
    string kind
    string value_normalized
    string source_id
  }
```

## 5. Import flow

```mermaid
flowchart LR
  F[Statement file] --> P[preview, commit]
  P --> L[bank_transactions PENDING]
  L --> A[AI reads each line] --> M[rules: customer, then invoices]
  M --> S[suggested customer and split]
  S --> H{person}
  H -->|edit| S
  H -->|ignore, duplicate| X[IGNORED or DUPLICATE]
  H -->|confirm| C[one tx: payments, invoices, wallet credit]
  C --> D[CONFIRMED]
  D -->|undo while internal| R[unapply invoices, debit wallet, void payments] --> L
  X -->|reopen| L
```

- Preview and commit read the same file with the same choices. Commit requires date, narration and amount columns,
  an account and a confirmed date order; caps files at 10 MB and 50,000 rows; marks rows already present
  `ALREADY_IMPORTED` (fingerprint) or `CONFLICT` (transaction key, also a second row of the same file); writes each
  `NEW` row as a PENDING line; remembers the account's settings. Preview and commit report `new_lines` (the `NEW`
  rows) and, when this same file (by `content_sha256`) was imported before, `already_imported_file`
  (`first_imported_at`, `lines`, `file_name` at first import). A commit with no `NEW` row writes nothing: 409 when its credits are
  already imported or conflict, 400 when the file has no readable credit. Lines written before a failed insert are still
  classified. A row in a currency Flexprice does not know is `UNPARSEABLE`.
- Currency: a mapped currency column gives each row its own currency (ISO code, symbol, `Rs.`); the statement's
  currency (request, title block, symbols, saved account, most used invoice currency) only fills blank cells. Preview
  and commit report `currency_totals`: per currency, the readable credits (`NEW`, `ALREADY_IMPORTED`, `CONFLICT`) and
  the `NEW` ones, count and amount, never summed across currencies.
- Typed lines: preview and commit take `entered_lines` (JSON form field, at most 500): `date` (YYYY-MM-DD), `amount`
  (> 0), optional `currency` (default the statement's), `payer`, `reference`, `narration`, and `source_row_index` to
  stand for an `UNPARSEABLE` row of the file (keeping its index, once). Any other is appended after the file's rows.
  Each is a `NEW` row with `entered: true`, fingerprinted like a parsed row, so it dedupes and is written and classified
  the same way; a line that cannot be a credit is a 400.
- Date order: the person picks it (DAY_FIRST or MONTH_FIRST); requested beats saved beats detected, and a guess must be
  confirmed. A row whose date does not read in the chosen order is `UNPARSEABLE` ("unreadable date") but keeps its
  amount, so `unreadable_credits` (and `unreadable_count`/`unreadable_amount` per currency) counts unreadable credits
  apart from other unreadable rows. When the other order reads credits the chosen one cannot, preview returns
  `date_order_warning` (`readable_with`, `unreadable_credits`, `by_currency`) and commit is a 400 until the order changes
  or `confirm_date_order` is sent (those credits are left out). A file whose dates prove their order (a day above 12)
  never overrides the person's or the saved order; it comes back as `suggested_date_order` for the picker.
- Header row: among the first 60 rows, the one naming a date and an amount column that maps the most columns, with a
  narration column counting extra; the first wins a tie, so a summary row ("Statement Date | Total Amount") loses. A
  plain "Name" header is the payer only when no payer header (payer, counterparty, remitter, beneficiary) matched,
  never "Account Name", "Bank Name" or "Branch Name".
- Readers: XLSX with excelize (`xuri/excelize/v2`), CSV, HTML tables and XML Spreadsheet 2003 files (both often saved
  as .xls by Indian banks) with our own readers. A legacy binary .xls (Excel 97-2003, OLE2) is read with
  `pbnjay/grate` in a child process, because that parser follows the file's sector chains without loop checks and sizes
  allocations from the file's own counts. The child is the server binary re-executed (`/proc/self/exe` on Linux) with
  `FLEXPRICE_XLS_CHILD=1` and none of the server's environment, in its own process group; it reads the upload from a
  private temp file and writes the worksheets as JSON, which the server decodes as it streams, stopping at the first
  worksheet, row or column past the caps. Limits: at most `bank_statement.xls_max_concurrent` children per pod
  (default 8); a request waits at most 5 s for a slot, then gets 429; once it has one the child gets 10 s wall clock
  (then its group is killed) and as much CPU time; its live heap is capped at `bank_statement.xls_max_heap_mb`
  (default 192 MB) by a watchdog, plus an address-space limit on Linux; 40 MB of output. A cancelled request kills the
  child. Any failure is a 400 "We couldn't read this .xls file. Save it as .xlsx or .csv and upload that."; only the
  child's crash or last stderr line, cut to 160 characters, reaches the logs. A process that did not call
  `RunXLSChildIfRequested` first in main refuses .xls files instead of re-running itself.
- Parsing limits: an XLSX's parts may unpack to 64 MB together (excelize's unzip limit) and a worksheet may have 50,000
  rows and 256 columns; worksheets are read in tab order with their tab names;
  date-formatted cells become ISO dates (1900 or 1904 base); a number cell is written plainly, a three-digit fraction
  with a fourth zero so it never reads as a thousands group, and a number with an exponent beyond ±30 or more than 40
  digits is `#NUM!`. Amounts accept thousands and Indian
  lakh grouping. The CSV delimiter is counted outside quoted fields. A `Debit/Credit` header is the Dr/Cr indicator.
- Classification runs in the background after commit (§7, §8). A server without the background runner classifies
  before answering.

## 6. Matching

Every PENDING line is walked in value-date order, so two lines are never proposed the same invoice. IGNORED,
DUPLICATE and CONFIRMED lines are left alone. Before the stages: an earlier pending line with the same amount, date
and narration gives `DUPLICATE_SUSPECT`; a narration that reads as a tax refund or bank interest gives
`NOT_CUSTOMER_PAYMENT`.

### 6.1 Stage A — identify the customer

Every signal is collected.

| Order | `customer_source` | Rule |
| --- | --- | --- |
| 1 | `payment` | the customer a person chose on the line; always wins |
| 2 | `alias` | a learned alias: account, then name |
| 3 | `reference` | invoice numbers in the narration (open or recently paid) belong to one customer; otherwise those the AI read |
| 4 | `ai` | the AI's pick, which must be an existing customer |
| 5 | `name` | the payer name, or its leading words, equals exactly one customer's name; candidates are the invoices' customers plus, in one bounded query per run (at most 1,000), the customers whose name starts with a payer's first word, so a customer with no open invoice is still recognised |

Agreeing signals give the strongest one's customer. Signals 2–5 naming different customers give `CUSTOMER_UNCLEAR`; no
signal gives `UNKNOWN_CUSTOMER`. Neither carries invoice candidates. Invoice amounts never pick the customer.

### 6.2 Stage B — match that customer's invoices

| Order | Rule | Result |
| --- | --- | --- |
| 1 | invoice number in the narration, or read by the AI | paid already or claimed earlier in the run → `DOUBLE_PAYMENT`; other currency → `CURRENCY_MISMATCH`; several adding up → `MULTIPLE_INVOICES`, else `AMBIGUOUS_MATCH`; one → `EXACT_MATCH` (digits only → `LIKELY_MATCH`), `PARTIAL_PAYMENT` or `OVERPAYMENT` |
| 2 | one open invoice with the exact amount | `EXACT_MATCH`; several → `AMBIGUOUS_MATCH` |
| 3 | one set of 2–5 invoices (from the 20 oldest) adding up exactly | `MULTIPLE_INVOICES`; several → `AMBIGUOUS_MATCH` |
| 4 | less than the oldest open invoice | `PARTIAL_PAYMENT` |
| 5 | more than everything owed | `OVERPAYMENT`; the rest is suggested as credit |
| 6 | open invoices only in another currency | `CURRENCY_MISMATCH` |
| 7 | no open invoice | `NO_MATCHING_INVOICE`; "earlier payments already pay…" when earlier lines of the run reserved them |

Within one run, lines are classified oldest first, and a result that pays invoices in full (`EXACT_MATCH`,
`MULTIPLE_INVOICES`, `OVERPAYMENT`, or `LIKELY_MATCH`, the capped form of the first two) reserves them: a later line
naming one is a `DOUBLE_PAYMENT`, and the amount rules no longer offer it. `AMBIGUOUS_MATCH` and `PARTIAL_PAYMENT`
reserve nothing.

**A customer a person chose that the matcher did not find.** When the customer comes from `payment` and none of the
matcher's own signals (alias, payer name, invoice number, AI) names the same customer, the matcher does not decide
which invoices are paid: the candidates are every open invoice of that customer in the line's currency, oldest first,
each with `amount_to_apply` 0, its `remaining_seen` and `due_date`, the match's reasons kept on the invoices it
proposed; there is no `suggested_split` and the evidence says `split_left_to_person`. The person enters the amounts.
The classification is kept (it still says, for example, that the amount equals an invoice); confirm-batch skips such
a line because it has no split. A currency mismatch keeps its other-currency invoices. When a matcher signal agrees,
the split is suggested as usual.

### 6.3 Confidence and the suggested split

- `EXACT_MATCH` and `MULTIPLE_INVOICES` need a customer from `payment` or a written `reference`; otherwise they cap at
  `LIKELY_MATCH`. Confidence by rule: `REFERENCE` 0.95, `ALIAS` 0.90, `DUPLICATE` 0.80, `SUBSET` 0.75, `AMOUNT` 0.70,
  `AI` 0.60, `NONE` 0. `classification_version` is `v4`.
- `suggested_split` is built for EXACT, LIKELY, MULTIPLE, PARTIAL and OVERPAYMENT: the candidates' amounts, and the
  rest of the line as `credit_amount`. Verdicts that need a person suggest none.
- Needs review is every PENDING line, whatever its classification (`UNKNOWN_CUSTOMER` and `NO_MATCHING_INVOICE`
  included): each one waits for a person.
- An invoice finalized or voided re-classifies that customer's pending lines.
- A suppressed customer (`status = suppressed`, not readable through the customer repository) is never suggested:
  aliases naming one and invoices of one are dropped before classifying, and the AI directory reads customers through
  the same guard.

## 7. AI

- Identifies the payer's customer and extracts invoice references; never picks an invoice. References feed Stage B
  rule 1, where the rules check them against real invoices.
- Shared OpenRouter client (`internal/ee/agents/providers/openrouter`) with the `customer_match` agent, prompt
  `payment-v3`, model `openai/gpt-4.1-mini`. Requests set `provider.data_collection = "deny"` and, with
  `openrouter.zdr`, `provider.zdr`. Calls are logged without request or response bodies: status, latency, request id,
  and the model per completion.
- Every line of an import: up to `payment_ai_concurrency` calls at once, `payment_ai_retries` retries, each bounded by
  the agent timeout; per environment `payment_calls_per_hour` and `payment_cost_usd_per_day`.
- `match_evidence.ai_status` is `OK`, `FAILED`, `TIMED_OUT`, `SKIPPED_BUDGET` or `NOT_CONFIGURED`. Anything but `OK`
  classifies by rules only; `ai_status` says so and nothing is added to `reasons` (rows stored earlier may still carry
  "AI unavailable; customer found by rules only"). A failed call never fails the run.
- Every attempt, retries included, takes one call from the hourly allowance; with none left a retry stops.
  `payment_ai_retries: 0` turns retries off. A deadline that passes while waiting to retry is `TIMED_OUT`.
- Answers are cached for 24 h by the full question (at most 10,000; expired answers are swept when full) and stored in
  `match_evidence.ai`, so request-time classify and reclassify reuse them. A cached customer no longer in the
  directory is dropped from the answer. `POST /bank-transactions/classify` never calls the AI in the request; lines it cannot place
  are queued for the background AI.

## 8. Import progress

`GET /bank-transactions/imports/{content_sha256}/progress` (404 when the file created no lines) returns `state`
(`running`, `ready`, `interrupted`), five steps (`reading_file`, `saving_transactions`, `identifying_customers`,
`matching_invoices`, `ready_for_review`; each `queued`, `working` or `done` with done, total and percent, 0 percent
while queued), `ai` counts, classification `counts` of the lines still pending, and `eta_seconds` while running.

- Derived from rows by `file_sha256`: identified when `match_evidence.customer_signals` is an array, matched when
  `classified_at` is set; a line a person decided counts as done.
- A file's classification run holds a lease while it runs: a Postgres session advisory lock on
  `bank_import:<tenant>|<environment>|<file_sha256>`, taken with `pg_try_advisory_lock` on a connection pinned for the
  run and released when it ends, or by Postgres when the connection dies (a crashed pod). A commit or Resume on any pod
  starts a run only if it takes the lease, so a file is never classified (and its AI calls paid) twice. Progress on
  the pod running it shows the run's start and ETA; on any other pod a held lease reads as `running` without an ETA.
- `processing` is true on a pending, unclassified line whose file has a run in flight; such lines stay out of the
  Needs review tab until classified.
- Resume (`POST …/classify`, 202) re-runs pending lines with no classification, and pending lines no person edited (no
  customer or split chosen) that were classified by an older version or whose `ai_status` is `FAILED`, `TIMED_OUT` or
  `SKIPPED_BUDGET` (only while the AI is configured; `NOT_CONFIGURED` is never retried). Such a suggestion is cleared
  first, only while it is still the one Resume read; the AI is asked again within the hourly allowance and cache, and
  auto-apply runs after the run as usual. The Resume response's `ai_retried` counts the lines asked again; progress's
  `ai.retryable` counts exactly the lines Resume would ask again (no person's choice, a retryable AI status), and is 0
  while the AI is not configured.
- `eta_seconds` is extrapolated from the running run's own lines, never from lines an earlier run finished.
- Shutdown waits for in-flight runs (fx `OnStop`).

## 9. Confirm, undo, ignore, duplicate

**Confirm** (one transaction). Customer and split come from the request, else the saved choice, else the suggestion.
Locks are taken in one order: the line, its invoices by id, then the wallet.

1. Validate the split: positive amounts, no repeated invoice, parts add up; each invoice the customer's, finalized, in
   the line's currency and owing at least its amount (re-checked under the invoice lock); not gated by an open checkout
   session.
2. Per invoice: a SUCCEEDED `OFFLINE` payment (`bank_transaction_id`, `succeeded_at` = value date), applied through
   `ReconcilePaymentStatus` with the status a gateway would set; an invoice it settles gets `paid_at` = value date.
3. `credit_amount`: a `WALLET` payment into the customer's prepaid wallet (created when missing) and a wallet credit
   (`PURCHASED_CREDIT_DIRECT`, referencing the payment).
4. `written_off_amount` stays on the line; no payment.
5. The line becomes CONFIRMED with `confirmed_by` and `confirmed_at` (audit action `bank_transaction.confirmed`).

In the same transaction, every other PENDING line whose suggestion (split or candidates) names an invoice this
confirmation pays is suggested again against what the invoices now owe. A line left with no invoice stays with its
customer as `DOUBLE_PAYMENT`, with `match_evidence.displaced_by` (`bank_transaction_id`, `value_date`, `invoice_ids`,
`invoice_numbers`) and the reason "<invoices> already paid by the bank line of <date>; check whether this is a second
payment"; later re-classifications keep it while no invoice is found. A split paying an invoice more than it owes is a
409 ("Put no more on an invoice than it owes; keep the rest as credit or write it off"), checked again under the
invoice lock, in `confirm-batch` too.

After commit: payment journals and alias learning. Confirming a CONFIRMED line with the same or no choice returns it
unchanged; another customer or split is 409 (a split naming an invoice twice is never the same). `confirm-batch`
confirms exact suggestions, one transaction each, optionally only in one `currency`; each line is checked again under
its lock and skipped when it is no longer a PENDING exact suggestion. It needs `ids` or `received_from`/`received_to`
(400 otherwise). Payment idempotency keys are `btxn:` + 40 hex over the line and the confirmation's destination, so
they fit `payments.idempotency_key` (`varchar(50)`); a test checks every generated value against its column size.

**Undo** (`reopen` on a CONFIRMED line, one transaction) is refused with 409 when any payment the line wrote, or any
invoice it paid, is synced to an external provider (has an integration mapping); when any of its payments is no longer
SUCCEEDED or OVERPAID; when an invoice it paid is VOIDED (voiding moved that invoice's payments to the wallet, so undo
would pay the money twice); or when the wallet credit is partly spent. `can_undo` and `undo_blocked_reason` show every
one of these; the spent credit is checked again under the wallet lock. Otherwise it takes each payment's amount off its invoice, debits the wallet credit (`MANUAL_BALANCE_DEBIT`),
voids the payments (metadata `bank_transaction_undone`), and returns the line to PENDING with its choice kept. In the
same transaction the customer's pending lines, this one included, are suggested again, so a line it displaced points
at the reopened invoice once more. The
reason goes in `ignore_reason`; the audit log records `bank_transaction.reversed` with who and when. What the invoices
becoming paid triggered is not reversed.

**Auto-apply** (setting `bank_transaction_auto_apply`, per tenant and environment, `{enabled: false, min_confidence:
"0.90"}` by default; `min_confidence` is 0.90 to 1, anything else is a 400). When it is on, the lines a classification run just suggested are
confirmed without a person, after an import's classification, a resume, a background reclassify and a request-time
`POST /bank-transactions/classify` (never inside another confirmation's or undo's transaction). The setting is
forward-only: switching it on confirms nothing by itself. For the lines already waiting, `confirm-batch` with
`auto_apply: true` (no ids or range needed; optional ids, range and currency narrow it) takes the PENDING lines this
rule qualifies at the setting's `min_confidence`, oldest value date first, each re-checked under its lock and
confirmed as the person who sent it; with `dry_run: true` it confirms nothing and returns `would_confirm`, `by_currency`
(count and amount) and the lines as `would_confirm` items, for a "Confirm N exact matches now" prompt. A line qualifies only when all hold:
- PENDING, with no customer or split a person chose;
- classification `EXACT_MATCH` or `MULTIPLE_INVOICES`, or a `LIKELY_MATCH` whose customer is a learned alias
  (`customer_source` `alias`) with rule `ALIAS`, or with rule `REFERENCE` when every split invoice is written, with its
  letters, in the narration itself; a `LIKELY_MATCH` from digits only, from references only the AI read, or from a
  payer name never qualifies, and nor does
  any other classification (`PARTIAL_PAYMENT`, `OVERPAYMENT`, `AMBIGUOUS_MATCH`, `DOUBLE_PAYMENT`, `DUPLICATE_SUSPECT`,
  `NOT_CUSTOMER_PAYMENT`, `CUSTOMER_UNCLEAR`, `UNKNOWN_CUSTOMER`, `NO_MATCHING_INVOICE`, `CURRENCY_MISMATCH`);
- the rule's confidence is at least `min_confidence` (`REFERENCE` 0.95, `ALIAS` 0.90, so at 0.90 a written reference or
  a learned alias);
- the customer did not come from the AI;
- the suggested split has invoice lines only (no credit, no write-off) adding up to the line's amount, each exactly what
  its invoice, finalized, of that customer and in the line's currency, still owes.

Lines go oldest first, each confirmed alone through the same confirmation (locks, checkout gate, payments,
idempotency keys, after-commit effects, displaced-suggestion refresh); the rule is checked only under the line's
lock, and a line that no longer qualifies there is skipped. So a later line naming an invoice an earlier one paid is
re-suggested before it is judged, and no invoice is paid twice. The run acts as the system actor `bank_auto_apply`
("Bank auto-apply" in the audit log), so `confirmed_by`, and `created_by`/`updated_by` on the line and its payments,
are that actor, never the uploader. The line records `match_evidence.auto_applied`; the transactions list shows
`matched_by` `SYSTEM`. A line auto-apply cannot confirm stays PENDING with `match_evidence.auto_apply_error` set to a
fixed reason (only that field changes, under the line's lock); a failure never fails the run. Undo is the same as for a
person's confirmation.

**Ignore, duplicate, reopen.** A PENDING line can be ignored (reason required) or marked a duplicate of another line;
reopen clears the mark. Audit actions `bank_transaction.ignored`, `.marked_duplicate`, `.reopened`.

**Payments a line wrote** change only through the line: `PUT /payments/{id}` with a new status and
`DELETE /payments/{id}` are 409 ("This payment came from a bank line; undo the bank line instead."). Metadata stays
editable, but the `bank_transaction_undone` marker is kept as it was. Refunds stay allowed and then block undo.
Provider mark-paid, queued after the commit, reads the invoice again and is skipped when an undo reopened it.

**After-commit side effects.** Called inside a caller's transaction, `ReconcilePaymentStatus` runs its effects
(subscription activation, purchased credit, provider mark-paid, payment links, `invoice.update.payment`) after the
commit and drops them on rollback; wallet create, credit and debit webhooks and balance alerts do the same. QuickBooks
payment sync, which reconciles inside its own transaction, behaves the same way. Callers outside a transaction are
unaffected.

## 10. API surface

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/transactions` | bank lines only; `view`, `kind` (`bank_transaction` or left out; `payment` is a 400), `reconciliation_status`, `customer_id`, `currency`, `q` (payer, narration, customer name, invoice number suggested, applied or among the candidates, statement transaction id, line id, or amount written with a symbol, code or grouping commas), `received_from`, `received_to`, `file_sha256` (repeated or comma-separated), `classification`, `include=summary` |
| GET, PUT | `/bank-transactions/{id}` | read; save customer and split |
| POST | `/bank-transactions/{id}/confirm`, `/reopen`, `/ignore`, `/duplicate` | §9 |
| POST | `/bank-transactions/confirm-batch` (`ids`, `received_from`, `received_to`, `currency`, `auto_apply`, `dry_run`), `/classify` | bulk; `classify` without ids is a 400 above 1,000 pending lines |
| POST, GET | `/bank-transactions/imports/preview`, `/commit`, `/{sha}/progress`, `/{sha}/classify` | import |
| GET | `/bank-transactions/imports` | statement files, newest first, grouped from bank lines: `content_sha256`, `file_name` (the name at first import), `first_imported_at`, `lines`, `pending`, `currencies`; paginated |
| GET | `/invoices/{id}/payment-candidates` | pending lines in the invoice's currency that could pay it, at most 50 |
| GET, DELETE | `/customer-aliases`, `/customer-aliases/{id}` | aliases |
| GET | `/payments` | existing list, plus the `bank_transaction_id` field and filter |

Each `/transactions` row carries `kind` (always `bank_transaction`), `status`, `customer`, `matched_by` and
`bank_transaction`. The summary, under every filter but `view`, has tab counts (`all`, `needs_review`, `matched`, `excluded`), per-currency
`needs_review_amount`, `unmatched_cash` (pending lines) and `matched_in_range`, and `available_currencies`; amounts are
never summed across currencies. `auto_match`, per currency, counts the customer payments among the bank lines (lines
not ignored, not duplicates and not `NOT_CUSTOMER_PAYMENT`) by how they were matched: `auto_applied`,
`confirmed_by_person` and `pending`, each `{count, amount}`, and `customer_payments`, their total and the denominator
of an auto-match rate; raw numbers, no percentages. Full fields and errors are in the Transactions API contract.

Code: `internal/ee/service/banktransaction` holds the services (confirm and undo, list, batch, candidates, classify,
classifier, payer AI, reclassifier, import and progress, the statement readers). Like the other `ee/service`
subpackages, its constructors take `service.ServiceParams` plus the package's own parts:
`NewPaymentMatchingService(params, reclassifier, matcher)` and `NewPaymentImportService(params, reclassifier, matcher,
xls)`. The services embed the params, read repositories from them, and build the invoice, wallet and customer services
from them where they are used, as the rest of `ee/service` does. The service layer never imports the package: invoice
finalize and void reach the reclassifier through `service.BankTransactionReclassifier`, wired in `cmd/server/main.go`;
the package calls the service layer's exported `CheckInvoiceCheckoutGate`, `PostPaymentJournal`,
`BankTransactionAutoApply`, `BankStatementAccounts` and `MergeBankStatementAccounts` with its params. Payments mark an undone confirmation with
`types.PaymentMetadataBankTransactionUndone`.

One repository, `banktransaction.Repository` (`internal/repository/ent/bank_transaction.go`), runs every query on
`bank_transactions`: the writes, the reads by id and filter, and the grid's page, summary, import progress and
statement-file list. The grid's filters are Ent predicates shared by the page and the summary, so their counts always
agree; raw SQL is kept only for aggregates (the summary's `FILTER` columns, progress and the statement-file grouping),
each scoped by tenant and environment.

## 11. Config keys

| Key | Default | Meaning |
| --- | --- | --- |
| `openrouter.api_key` | env `FLEXPRICE_OPENROUTER_API_KEY` | provider key; empty turns the AI off |
| `openrouter.base_url`, `timeout_seconds`, `zdr` | `https://openrouter.ai/api/v1`, 300, true | provider client |
| `customer_match.enabled`, `model` | true, `openai/gpt-4.1-mini` | the agent |
| `customer_match.payment_calls_per_hour`, `payment_cost_usd_per_day` | 1000, 5 | AI budget per environment |
| `customer_match.payment_ai_concurrency`, `payment_ai_retries` | 8, 2 | per-import parallelism and retries (0: none) |

## 12. Migrations

- `20261210100000_customer_aliases.sql`: creates `customer_aliases` and its unique index.
- `20261210100010_bank_transactions.sql`: creates `bank_transactions` and its indexes (fingerprint and transaction-key
  unique, file, status and date); adds `payments.bank_transaction_id`.
- `20261210100100_bank_transactions_indexes.sql`: `CREATE INDEX CONCURRENTLY idx_payment_tenant_env_bank_transaction`
  (`transaction:false`, statement_timeout 0).
- `20261210100200_bank_transactions_source.sql`: adds `source varchar(30) NOT NULL DEFAULT 'statement_upload'`, so
  existing lines need no backfill.

## 13. Testing and rollout

Service tests on in-memory stores, `-race` clean:

- import and dedupe, including a concurrent upload; nothing written before confirm;
- confirm: multi-invoice, overpayment to wallet, write-off, validation, stale invoice, checkout gate, `paid_at`,
  re-confirm conflict, lock order, confirm-batch currency;
- undo: invoice reopened, wallet reversed, reconfirm; blocked when synced, refunded or spent;
- the `/payments` guard; payments never classified, sent to the AI or listed as rows, `kind=payment` refused,
  `matched_by`;
- the list and summary (tabs, counts per currency, auto-match, search, sort); classification, AI stage and fallbacks;
  progress and Resume;
- aliases: account, name, latest wins, forgotten on undo;
- after-commit side effects and rollback;
- auto-apply: every condition of the rule (table-driven), the 0.90 boundary and floor, off by default, two
  `EXACT_MATCH` lines for one invoice, after import, reclassify and Resume, the system actor on lines and payments, a
  failure left for a person, undo, and the `auto_match` numbers;
- Postgres (`-tags pgintegration`): the statement-file list, the `file_sha256` and customer filters, the processing
  file left out of needs review in the list and the summary alike, sort, the summary's per-currency amounts and
  auto-match columns, search (customer name, invoice number, transaction key, amounts, narration, line id, LIKE
  wildcards taken literally) and the progress's retryable count.

Rollout: run the migrations and set the OpenRouter key. Without a key, matching runs on rules only. Auto-apply stays
off until an environment turns `bank_transaction_auto_apply` on.

## 14. Open questions and follow-ups

- Run statement imports and the reclassifier on Temporal, so runs survive restarts and work across pods.
- Rate limits on `classify` and `confirm-batch`, and a cap on concurrent import runs per environment.
- Stop an import run from overwriting a newer invoice refresh (review item on stale suggestions).
- SQL debug logging binds bank values (payer names, narrations); redact bound values for every entity.
- A journal entry for `WALLET` payments (money kept as credit).
- An index for the customer `q` search (name, email, external id).
- Rename `ignore_reason` to `reason`, now that it also holds the undo reason.
