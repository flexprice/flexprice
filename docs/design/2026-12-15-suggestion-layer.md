# Suggestion layer: customer, invoice, bank line, contract

Every suggestion goes through one interface, `SuggestionService[Req]` (`internal/ee/agents/services/suggestion`):
`Type()`, `Suggest(ctx, req) ([]*suggestion.Suggestion, error)`, `IsConfigured()`. A `Suggestion` (`internal/domain/suggestion`) has a `type`
and one payload (`customer` or `invoice`). Each candidate carries `evidence`: source (`rules` or `ai`), confidence,
signals and a reason, which is the "Why this matches" text.

## 1. Customer suggestion

`customer.CustomerSuggestionService.Suggest`. It returns one suggestion per item, in item order. Each step fills only
the items that are still empty.

On a bank payment, leading whole-word rail prefixes are dropped from the payer name: NEFT, IMPS, UPI, RTGS, NACH, ACH,
WIRE, ZELLE, SEPA, SWIFT, BACS, CHAPS, FPS, CARD, POS, and the two-word wallets APPLE PAY and GOOGLE PAY ("CARD
OPTIMALITY" is "optimality"; "CARDINAL HEALTH" and "Apple Bees" keep their names; a lone rail is kept). The exact-name rule drops them from customer names too, so a customer named "Card
Factory" still matches the payer "CARD FACTORY".

A bank line's narration is read too, after the payer name and below it (confidence 90, signal `narration`). A name
counts when it is a run of up to 5 whole words of the normalized narration, has at least 4 letters or digits, is not
made only of bank or rail words ("payment", "transfer", "ref", NEFT...), and is not inside the payee's own name, the
tenant's, which the bank service passes as `Payee`. Phrases are looked up as aliases in one query; customers are
searched once per line, on the narration's longest word other than a bank word or one with digits, and a full page of
50 resolves nothing. Exactly one customer named resolves; two, or none, go on to the agent. A second customer whose
name does not hold the searched word is not seen, so it cannot veto the first.

```mermaid
flowchart TD
    A["Suggest(req)"] --> B{"validateRequest"}
    B -- invalid --> X["validation error"]
    B -- ok --> C["nameKeys: AliasKey(name, subject)<br/>normalized; bank_payment also drops rail prefixes"]
    C --> D["resolveByAlias<br/>alias.Find(customer, keys)"]
    D --> D1{"alias found and<br/>customer published?"}
    D1 -- yes --> R1["rules, confidence 100<br/>signal alias"]
    D1 -- no --> E{"subject is<br/>bank_payment?"}
    E -- yes --> F["resolveByExactName<br/>CONTAINS search on the longest word, page of 50"]
    F --> F1{"exactly one normalized name match<br/>and the page is not full?"}
    F1 -- yes --> R2["rules, confidence 100<br/>signal exact_name"]
    F1 -- no --> N["resolveByNarration<br/>one alias.Find for every item;<br/>one CONTAINS search per item on its longest word"]
    N --> N1{"exactly one customer's name or alias<br/>is whole words of the narration?"}
    N1 -- yes --> R4["rules, confidence 90<br/>signal narration"]
    N1 -- no --> G
    E -- no --> G{"AI configured?"}
    G -- no --> R3["empty candidates: no pick"]
    G -- yes --> H["agent run per chunk of 20 items<br/>search / get tools, then submit_match"]
    H --> I["cleanCandidates<br/>only customers the tools returned, confidence clamped to 0-100, known signals"]
    I --> J["rankCandidates<br/>others held below the agent's best, sort, at most 5"]
    J --> R4["ai candidates with model and steps"]
```

| Threshold | Value | Where it applies |
|---|---|---|
| Listed by the agent | 40 or more | the prompt asks it not to list lower; no code-side floor |
| Possible | 40 or more | `possible_threshold`: contract verify keeps candidates from here |
| Auto-pick | 85 or more | `existing_threshold`: contract auto-link; an AI pick on a bank line |

## 2. Invoice suggestion

`invoice.InvoiceSuggestionService.Suggest`. Rules only, batched. It works over the customer's open invoices, sorted
oldest first: earliest due date (finalized or created date when there is none), so the most overdue invoice comes
first and invoices not yet due come after every overdue one; a tie on the date goes to the lower invoice id. When
several invoices or sets fit equally, it still suggests the most overdue one, marked `ambiguous`, so a person
confirms or changes the pick. The classification is set by the bank service (section 3).

```mermaid
flowchart TD
    A["open invoices, oldest first"] --> B{"any open?"}
    B -- no --> N1["no pick: No open invoice"]
    B -- yes --> C{"one narration number names<br/>two invoices?"}
    C -- "yes, one in the currency" --> A1["ambiguous, 40<br/>the most overdue named invoice"]
    C -- "no, or none in the currency" --> D{"a referenced invoice is<br/>in another currency?"}
    D -- yes --> N3["no pick, currency_mismatch"]
    D -- no --> E{"reference fits what it owes?<br/>a digits-only one loses to another exact amount"}
    E -- "by number" --> S1["reference, 95"]
    E -- "by digits" --> S2["digits_reference, 80"]
    E -- no --> F{"open invoices with the exact amount"}
    F -- one --> S3["exact_amount, 70"]
    F -- several --> A2["ambiguous, 40<br/>the most overdue of them"]
    F -- none --> G{"any open invoice in the payment currency?"}
    G -- no --> N5["no pick, currency_mismatch"]
    G -- yes --> H{"20 or fewer: exact sets of 2 to 5"}
    H -- one --> S4["exact_subset, 75"]
    H -- several --> A3["ambiguous, 40<br/>the set found first: the most overdue invoices"]
    H -- "none or over 20" --> I{"referenced invoices?"}
    I -- yes --> S5["oldest_first, 50<br/>named invoices first, then the oldest"]
    I -- no --> S6["oldest_first, 50"]
    S1 & S2 & S3 & S4 & S5 & S6 & A1 & A2 & A3 --> U["apply the amount in order;<br/>the rest is unapplied_amount"]
```

| Path | Signal | Reason, as stored |
|---|---|---|
| Number in narration | `reference` | "INV-1001 is in the narration" |
| Digits of a number | `digits_reference` | "The digits of BILL-12345 are in the narration" |
| Exact amount | `exact_amount` | "INV-2 owes exactly the payment" |
| Exact set | `exact_subset` | "INV-1, INV-2 add up to the payment" |
| Named first, then oldest | `oldest_first` | "INV-01 from the narration first, then the oldest open invoices" |
| Oldest first | `oldest_first` | "Pays the oldest open invoices first: INV-1, INV-3" |
| Money left over (any split) | same | adds "; the payment is more than they owe, 250 stays unapplied" |
| Two invoices, one number | `ambiguous` | "More than one invoice has the number in the narration; BILL-12345 is the most overdue" |
| Two exact amounts | `ambiguous` | "More than one open invoice has the exact amount; INV-2 is the most overdue" |
| Two exact sets | `ambiguous` | "More than one set of invoices adds up to the payment; INV-1, INV-2 are the most overdue" |
| Referenced invoice in another currency | `currency_mismatch` | "The invoice in the narration is in another currency" |
| No invoice in the currency | `currency_mismatch` | "No open invoice in USD" |
| Nothing open | none | "No open invoice" |

## 3. Bank line classify

`BankTransactionSuggestionService.Classify(ctx, lineIDs)`.

```mermaid
flowchart TD
    A["Classify(lineIDs)"] --> B["list pending, unclassified lines"]
    B --> C["one customer Suggest for every line<br/>subject bank_payment"]
    C --> D{"best candidate"}
    D -- "rules, or ai at 85 or more" --> E["picked customer"]
    D -- "ai below 85" --> K2["guessed customer: the top candidate<br/>customer_unclear"]
    D -- "no candidate, or no name and no narration" --> K1["unknown_customer"]
    E & K2 --> F["read the picked and guessed customers' open invoices once"]
    F --> G["one invoice Suggest for those lines"]
    G --> H["classification from the invoice suggestion;<br/>a guessed customer keeps customer_unclear"]
    H & K1 --> L["per line: tx + row lock;<br/>skip if no longer pending or already classified"]
    L --> M["Upsert by type into suggestions;<br/>set classification, classified_at"]
    M --> P["customer_id and split stay empty"]
    P -.-> Q["a person confirms: customer_id, split;<br/>alias written with AliasKey(name, bank_payment)<br/>(later PR)"]
```

A guessed customer's line gets the invoice suggestion too, so the drawer shows both, but its classification stays
`customer_unclear`: who paid is the open question, and no path confirms a line without a person.

| Invoice suggestion | classification |
|---|---|
| `ambiguous` (with its most overdue pick) | `ambiguous_match` |
| no invoices, `currency_mismatch` | `currency_mismatch` |
| no invoices, otherwise | `no_matching_invoice` |
| `unapplied_amount` above 0 | `overpayment` |
| an invoice gets less than it owes | `partial_payment` |
| `digits_reference` | `likely_match` |
| one invoice | `exact_match` |
| several invoices, each paid in full | `multiple_invoices` |

`suggestions` (jsonb, nullable) holds at most one entry per type, from the latest run. It is SQL NULL when empty.

## 4. Contract customer match

`contractIngestService.MatchCustomer`, run by the extraction workflow.

```mermaid
flowchart TD
    A["completed extraction, match pending"] --> B{"name or email?"}
    B -- no --> N["new"]
    B -- yes --> C["customer Suggest, subject contract:<br/>alias, then AI; no exact-name rule"]
    C --> D["verify: re-read each candidate, re-check signals,<br/>minus 15 per claim that fails; keep 40 or more"]
    D --> E{"candidates kept"}
    E -- none --> F{"AI configured?"}
    F -- no --> U["unavailable"]
    F -- yes --> N
    E -- some --> G{"top at 85 or more, ahead by 10,<br/>the best pick, claims hold?"}
    G -- yes --> X["existing: auto-linked"]
    G -- no --> P["possible: a person picks"]
    X & P & N -.-> L["completion: learnCustomer writes the alias<br/>AliasKey(legal name, contract), source contract"]
```

## 5. Aliases

| | Who | Key |
|---|---|---|
| Read | only `customer.Suggest` (`resolveByAlias`) | `AliasKey(name, subject)` |
| Write | only the caller that confirms: contract `learnCustomer` now; bank confirm later | the same `AliasKey`, so a read finds what was written |

Writes are latest-wins: a new alias for the same key replaces the older one. An alias of a customer that is no longer
published resolves nothing.
