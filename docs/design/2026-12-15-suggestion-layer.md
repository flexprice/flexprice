# Suggestion layer: customer, invoice, bank line, contract

Every suggestion goes through one interface, `SuggestionService[Req]` (`internal/ee/agents/services/suggestion`):
`Type()`, `Suggest(ctx, req) ([]*suggestion.Suggestion, error)`, `IsConfigured()`. A `Suggestion` (`internal/domain/suggestion`) has a `type`
and one payload (`customer` or `invoice`). Each candidate carries `evidence`: source (`rules` or `ai`), confidence,
signals and a reason, which is the "Why this matches" text.

## 1. Customer suggestion

`customer.CustomerSuggestionService.Suggest`. It returns one suggestion per item, in item order. Each step fills only
the items that are still empty.

On a bank payment, a payer name is tried in each of its forms, the full normalized name first, then the name less one
leading whole-word rail prefix at a time: NEFT, IMPS, UPI, RTGS, NACH, ACH, WIRE, ZELLE, SEPA, SWIFT, BACS, CHAPS, FPS,
CARD, POS, and the two-word wallets APPLE PAY and GOOGLE PAY ("NEFT CARD OPTIMALITY" is tried as "neft card
optimality", "card optimality", "optimality"; "CARDINAL HEALTH" and "Apple Bees" have one form; a lone rail is kept).
At each form an alias is tried, then the exact name, which compares the form with customers' normalized names; a
confirmed alias so beats another customer's exact name of the same form. A form several customers have, or whose
search fills its page, stops the name there: "CARD FACTORY" with Card Factory Ltd, Card Factory LLC and Factory gets
no pick from the name rather than Factory. The full name so wins: with customers "Factory" and "Card Factory Ltd" and an alias "factory" for Factory, the payer "CARD
FACTORY LTD" is Card Factory Ltd. Confirming a bank line stores one alias, the key confirmations have always written: the normalized payer
name less leading NEFT, IMPS, UPI and RTGS only. Every name's forms pass through it, so lookup finds it: "CARD FACTORY
LTD" confirmed for Factory Ltd is stored as "card factory", the full form, so the correction beats Card Factory Ltd's
exact name and a plain "FACTORY" is untouched; "NEFT OPTI LABS" is stored as "opti labs", so "IMPS OPTI LABS" and
"CARD OPTI LABS" find it through their shorter form. Aliases develop wrote keep their keys, and contract matching
sees the same keys as before.
One alias query serves every form of every item.

A bank line's narration is read too, after the payer name and below it (confidence 90, signal `narration`). A name
counts when it is a run of up to 5 whole words of the normalized narration, has at least 4 letters or digits (counted
as characters, so "ÖBB" is short), is not made only of bank or rail words ("payment", "transfer", "ref", NEFT...), and
is neither the payee's own name, cut out as whole words wherever and however often it appears, nor a run of its words.
The payee is the tenant, which the bank service passes as `Payee` (with payee "Optimality Labs", "TRANSFER TO
OPTIMALITY" names no one). A phrase also needs a word that is neither a bank word nor holds digits, so a reference
("INV 12", "5521") is never a name. Phrases are looked up as aliases in one query, and an alias counts only when its
customer is still published, read in one bounded query, so an archived customer's alias cannot make a line
ambiguous. Each line then runs one bounded customer search of its own (lines sharing a word each search it), a page of
50 whose name, less its periods and ignoring case,
contains any of the search words: each phrase's longest word that is neither a bank word nor a number, payee words and short words
included. A word of a normalized name is always inside the name less its periods, so the search provably sees every
customer any phrase names ("OPTIMALITY AI AND QUILL" finds Optimality AI as well as Quill, "ACME" finds "A.C.M.E.",
"IBM USA" is searched on "ibm"); a rule pick is made only then. More than 6 search words, or a full page, resolves
nothing by rule. Exactly one customer named resolves; two ("NORTHWIND TRADERS QUILL" with customers Northwind Traders
and Quill), or none, go on to the agent. The search uses the (tenant_id, environment_id) index and filters names
there, as the exact-name search does.

```mermaid
flowchart TD
    A["Suggest(req)"] --> B{"validateRequest"}
    B -- invalid --> X["validation error"]
    B -- ok --> C["resolveByName: forms of each name, full first<br/>bank_payment: then less each rail prefix<br/>one alias.Find for every form"]
    C --> D{"at the next form: alias found<br/>and customer published?"}
    D -- yes --> R1["rules, confidence 100<br/>signal alias"]
    D -- no --> E{"subject is<br/>bank_payment?"}
    E -- yes --> F["exact name of the form<br/>CONTAINS search on the longest word, page of 50"]
    F --> F1{"exactly one normalized name match<br/>and the page is not full?"}
    F1 -- yes --> R2["rules, confidence 100<br/>signal exact_name"]
    F1 -- "no customer, another form left" --> D
    F1 -- "several, or a full page" --> N
    F1 -- "no customer, last form" --> N["resolveByNarration<br/>one alias.Find for every item;<br/>one search per line over its words, at most 6"]
    N --> N1{"exactly one customer's name or alias<br/>is whole words of the narration?"}
    N1 -- yes --> R4["rules, confidence 90<br/>signal narration"]
    N1 -- no --> G
    E -- "no, last form" --> G{"AI configured?"}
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
    C -- "yes, one in the currency" --> A1["ambiguous, 40<br/>the one named invoice that owes exactly the payment,<br/>else the most overdue named invoice"]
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
| Two invoices, one number, one owes the payment | `ambiguous` | "More than one invoice has the number in the narration; BILL-12345 owes exactly the payment" |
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
