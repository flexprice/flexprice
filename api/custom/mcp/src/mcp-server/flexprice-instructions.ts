/**
 * Instructions this server sends to every client when it connects. Clients that support them add the
 * text to the model's context; clients that load tools on demand use it to decide when to search
 * this server's tools. scripts/patch-mcp-server.mjs passes it to the McpServer constructor in the
 * generated server.ts.
 *
 * The text names no brand, so white-label builds can ship it unchanged. The most important rules
 * come first, because some clients keep only the start of long instructions.
 */
export const FLEXPRICE_INSTRUCTIONS = `Billing tools for one account: customers, features and meters, plans, prices, price units, entitlements, add-ons, credit grants, wallets, subscriptions, invoices and usage events. Search these tools for any pricing, billing, subscription, invoice, usage or credits task.

Before any write, call get-current-environment (available when signed in through the browser) and tell the user the name and type (development or production) of the environment they are working in: an account can have several of the same type. If that tool is missing (API key connection), ask the user for the name and type of the environment the key belongs to. Show what will change and get confirmation before creating or changing billing data. Finalizing or voiding invoices, cancelling or pausing subscriptions, payments, wallet debits and deletes cannot be undone: confirm each one, naming the environment, the items and the amounts.

Customers are usually referenced by the external ID from the user's app (get-customer-by-external-id). Amounts are decimal strings and currency codes are lowercase (usd, inr). Search and list tools return pages (limit, offset, total): read every page. Before retrying a create that failed or timed out, search for the object first, so nothing is created twice.`;
