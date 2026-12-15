# Tenant branding: logo and icon — Design ERD

Status: In review · Owner: Paras Aghija · Last updated: 2026-12-05
Links: FLE-2316 · Billing entities P1 ERD · Billing entities P2 ERD

## 1. Requirement
<!-- erd:locked -->

**Today.** No tenant, environment or billing entity can store a logo or an icon. The issuer (the tenant, or the billing entity that bills the customer) appears as text at most. The invoice PDF prints a large "Invoice" title and the issuer's name in the From block. The hosted invoice page shows the issuer's name above the invoice. The customer portal header says only "Billing", and the portal names the issuer nowhere; at most it carries a brand colour. The browser tab on the hosted invoice page and the portal always shows the Flexprice favicon.

**Gap.** A customer who receives an invoice or opens the portal sees no logo they recognise, and the portal never says who is billing them. A tenant cannot put its logo on these surfaces, cannot keep a test logo in a sandbox used for a proof of concept apart from production, and cannot show a different logo per billing entity. Stripe and Chargebee both offer a logo plus a square icon.

**Outcome.** A tenant sets a logo and an icon for each environment and can give each billing entity its own. The invoice PDF, the hosted invoice page and the customer portal show the issuer's brand, and their browser tabs show the issuer's icon. With nothing uploaded, the surfaces show the issuer's name, the PDF keeps today's layout, and tabs keep the Flexprice favicon. Invoice emails can reuse the same logo and icon when they ship, with no new upload or storage work.

## 2. Use cases
<!-- erd:locked -->

**UC1 — Tenant admin sets an environment's logo and icon.**
1. Opens the console's settings for the environment (for example, a sandbox used for a proof of concept, or production).
2. Picks a logo or an icon file and sees it previewed where customers will see it. Confirming uploads it.
3. That environment's hosted invoice pages and customer portal show them on the next load (UC3, UC4); its PDFs rendered from then on show them too (UC5). Other environments are unaffected.

Variation: the file is rejected (not PNG or JPEG, too large, too small, or an icon that is not square); the message names the problem and the current asset stays.
Variation: the admin removes the logo or the icon; surfaces fall back as if it was never uploaded.
Variation: an API client uploads, removes or reads the assets through the API instead of the console.

**UC2 — Tenant admin gives a billing entity its own logo and icon.**
1. With billing entities enabled, opens a billing entity in the console.
2. Picks a logo or an icon file and sees it previewed where customers will see it. Confirming uploads it.
3. That entity's invoices, and the portal of customers it bills, use the entity's assets.

Variation: the entity has only one of the two; its surfaces use only that asset (for example, its icon next to its name) and never mix in the environment's.
Variation: the entity has neither; its surfaces use its environment's assets.
Variation: the rejection and removal paths of UC1 apply per entity.
Variation: billing entities are off; the console offers no per-entity upload and every surface uses the environment's assets.

**UC3 — Customer opens a hosted invoice link.**
1. Clicks the invoice link they received.
2. Sees the issuer's logo above the invoice and the issuer's icon in the browser tab.

Variation: the issuer has no logo; the page shows the icon next to the issuer's name, or the name alone if there is no icon.
Variation: the issuer has no icon; the tab shows the Flexprice favicon.

**UC4 — Customer opens the customer portal.**
1. Opens the portal link the tenant shared.
2. Sees the issuer's logo, then "Billing", in the header, and the issuer's icon in the browser tab. The issuer is the customer's billing entity when billing entities are on, else the tenant.

Variation: same fallbacks as UC3.

**UC5 — Customer reads the invoice PDF.**
1. Opens the PDF from the hosted invoice page, the portal, or a link the tenant sent.
2. Sees the issuer's logo at the top of the first page.

Variation: the issuer has no logo; the PDF shows the icon next to the issuer's name, or today's layout if there is no icon.
Variation: the PDF was rendered before the logo or icon changed; it keeps the look it was rendered with, since a rendered PDF is stored and served again until it is regenerated.
Variation: the invoice's PDF comes from a connected billing provider or an external PDF link; it carries that source's look, not this branding.

## 3. Scope
<!-- erd:locked -->

**In**
- Logo and icon on each environment (UC1).
- Logo and icon on each billing entity, when billing entities are enabled (UC2).
- Upload, remove and read of these assets in the console settings and the API (UC1, UC2).
- Asset links that customer-facing pages can load without signing in (UC3, UC4).
- Hosted invoice page: header and browser tab (UC3).
- Customer portal: header and browser tab (UC4).
- Invoice PDF header (UC5).
- The same issuer assets available to invoice emails later, with no new upload or storage work (§1 outcome).
- One asset host for the Flexprice cloud regions (UC3, UC4).

**Out**
- The console's own invoice preview.
- Themes, light and dark modes, and brand colours beyond what exists today.
- Invoice emails themselves (only the pluggability above is in).
- Re-rendering PDFs already stored when branding changes.
- PDFs supplied by a connected billing provider or an external link.
- SVG uploads.
- An asset host for self-hosted deployments; they serve images from their own API address.
- A CDN in front of the images. v1 serves them through the API; section 9.4 describes the move if traffic needs it.
- The legacy dashboard (flexprice-front); frontend work is in the portal repo only.

## 4. Functional requirements
<!-- erd:locked -->

**Managing assets**

| ID | Requirement | UC | Acceptance criteria |
|---|---|---|---|
| FR-1 | A tenant admin or API client can upload an environment's logo and icon as a file upload (multipart form), one asset per request. Each environment has its own pair. | UC1 | Uploading a valid PNG logo to a sandbox returns success; reading that environment returns a logo URL that serves a PNG of the same pixel size, and the production environment returns none. |
| FR-2 | Only PNG and JPEG are accepted, judged from the file's content, not its name or declared type. | UC1, UC2 | A GIF renamed to `.png` is rejected with a message naming the allowed formats. |
| FR-3 | Files over 512 KB are rejected. | UC1, UC2 | A 513 KB PNG is rejected with a message stating the limit. |
| FR-4 | An icon must be square and at least 128 × 128 px. A logo must be at least 128 px on each side. | UC1, UC2 | A 200 × 100 icon, a 100 × 100 icon and a 600 × 100 logo are each rejected with a message naming the rule broken; a 600 × 128 logo is accepted. |
| FR-5 | A rejected upload leaves the current asset unchanged. | UC1, UC2 | After a rejected upload, reading the environment returns the same URL as before. |
| FR-6 | A tenant admin or API client can remove the logo or the icon. | UC1 | After removal, reading the environment returns no URL for that asset and surfaces show its fallback (FR-12–FR-16). |
| FR-7 | Reading an environment's branding returns absolute logo and icon URLs, or none for an asset not uploaded. | UC1 | Read after upload and after removal returns the expected URLs. |
| FR-8 | FR-1–FR-7 also apply to a billing entity's logo and icon. Entity uploads and removals are rejected unless billing entities are enabled for the environment, as other billing entity reads and writes are. | UC2 | With billing entities enabled, an entity upload succeeds and reads back; in an environment where they are not enabled, it is rejected with the existing "not enabled" message. |
| FR-9 | The console's environment settings and billing entity page let an admin upload, replace and remove each asset and show the current one. A picked file is first previewed in the hosted invoice header, the customer portal header and the top of the invoice PDF (an icon: beside the issuer's name, in a browser tab and on the PDF), and is uploaded only when the admin confirms. | UC1, UC2 | In the console, uploading, replacing and removing each asset is reflected after reload. Cancelling the preview uploads nothing and leaves the current asset. |

**Choosing the issuer's assets**

| ID | Requirement | UC | Acceptance criteria |
|---|---|---|---|
| FR-10 | An invoice's issuer is the same one whose name its PDF and hosted page show: for a finalized invoice, the billing entity recorded when it was finalized; for a draft, the invoice's billing entity; with neither, the tenant. The customer portal's issuer is the customer's billing entity (its own, or the default) when billing entities are enabled, else the tenant. | UC3–UC5 | A customer of entity A sees A's assets on its invoices and portal. A finalized invoice with no recorded entity shows its environment's assets. |
| FR-11 | An issuer entity with at least one asset uses only its own assets; one with none uses its environment's. When the issuer is the tenant, the assets are those of the environment the invoice or customer belongs to. Assets are read at render time, not copied onto the invoice. | UC2 | Entity with only an icon in an environment with a logo: wide slots show the entity's icon and name. Entity with neither: the environment's logo shows. After the entity's logo changes, the hosted page of an earlier finalized invoice shows the new logo. |

**Customer-facing surfaces**

| ID | Requirement | UC | Acceptance criteria |
|---|---|---|---|
| FR-12 | The hosted invoice page header shows the issuer's logo; with no logo, the icon next to the issuer's name; with neither, the name alone. | UC3 | Each of the three cases renders as stated. |
| FR-13 | The hosted invoice page and customer portal browser tabs show the issuer's icon; with no icon, the Flexprice favicon. A logo is never used as the tab icon. | UC3, UC4 | Issuer with only a logo: tab shows the Flexprice favicon. |
| FR-14 | The customer portal header shows the issuer's brand by the FR-12 rule, followed by "Billing". | UC4 | With nothing uploaded, the header shows the issuer's name and "Billing". |
| FR-15 | A newly rendered invoice PDF shows the issuer's logo at the top of the first page; with no logo, the icon next to the issuer's name; with neither, today's layout. | UC5 | Rendering in each of the three cases produces the stated header. |
| FR-16 | A stored PDF is not re-rendered when branding changes; regenerating it through the existing force-regenerate option picks up the current branding. | UC5 | After a logo change, the stored PDF is unchanged; a forced regeneration shows the new logo. |
| FR-17 | The hosted invoice and customer portal responses carry the issuer's name and absolute logo and icon URLs that load without signing in, including as images on a page served from another origin. | UC3, UC4 | The URLs from both responses render as images on a page from another origin, in a browser with no session. |
| FR-18 | The customer portal shows the issuer's name wherever it now says "your account team" or leaves the issuer blank (invoice sheet, contact line, no-payment notice, plans card). Square marks beside the name show the issuer's icon, or nothing when there is no icon; no letter tile is drawn. | UC4 | With an icon: the invoice sheet shows the icon and "From <issuer>". With no icon: name only, no letter tile. The no-payment notice names the issuer. |

## 5. Non-functional requirements
<!-- erd:locked -->

| ID | Category | Requirement (measurable) | How we verify |
|---|---|---|---|
| NFR-1 | Security | Uploads are decoded and re-encoded before storage, so the stored image carries no metadata or bytes beyond the pixels. | e2e: upload a JPEG with EXIF location data; the served image has no EXIF. |
| NFR-2 | Security | An image whose header declares more than 4 million pixels (for example 2048 × 2048) is rejected before it is fully decoded. | Unit: a small file declaring 20000 × 20000 px is rejected without allocating the full bitmap. |
| NFR-3 | Security | An upload request body over 1 MiB is cut off while it is read, before the form is parsed. | e2e: a 2 MiB request body returns 400. |
| NFR-4 | Security | Image responses carry the stored type as `Content-Type` and `X-Content-Type-Options: nosniff`. | e2e: response headers checked. |
| NFR-5 | Security | Upload and remove require the same permission as updating the environment or the billing entity. | e2e: a role without that write permission gets 403. |
| NFR-6 | Multi-tenancy | Upload and remove change only an environment of the caller's tenant, or a billing entity in the caller's tenant and environment. | e2e: an upload to another tenant's environment, or to a billing entity in another tenant or environment, returns 404 and changes nothing. |
| NFR-7 | Security | The public image endpoint rejects any key not in the stored-key format without calling storage. | e2e: a malformed key returns 404. Unit: no storage call is made. |
| NFR-8 | Performance | Images are served with `Cache-Control: public, max-age=31536000, immutable` and an `ETag`; a matching `If-None-Match` returns 304. No server-side image cache in v1. | e2e: headers and 304 checked. |
| NFR-9 | Availability | A stored image is never deleted; a URL handed out keeps serving after the asset is replaced or removed. | e2e: replace a logo; the old URL still returns 200 with the old image. |
| NFR-10 | Availability | A PDF whose image no longer exists renders with the FR-15 fallback. Any other read failure fails the render of a stored PDF, which is never re-rendered, so the next request retries; the direct download, which stores nothing, logs the failure and renders with the fallback. | Unit: a missing image gives no image, a failed read returns an error. |
| NFR-11 | Compatibility | Upload, storage and serving work unchanged on S3 (AWS), GCS (GCP) and S3-compatible on-prem storage. | e2e on local Docker with S3-compatible storage; smoke test on staging (GCP). |
| NFR-12 | Accessibility | Logo and icon images on the hosted invoice page and portal carry the issuer's name as alt text. | e2e: DOM check. |

## 6. Constraints
<!-- erd:locked -->

| Constraint | Source | Impact on the design |
|---|---|---|
| The API has no file upload today, neither multipart nor base64. Multipart is an agreed deviation. | Existing API conventions | FR-1 and FR-8 add the first multipart endpoints; NFR-3 needs its own per-route body cap, since there is no global one. |
| A tenant has several environments, and a billing entity belongs to one environment. | Existing data model | Branding is set per environment, so a sandbox's assets never reach production; entity assets apply only in the entity's environment (FR-1, FR-8, NFR-6). |
| Billing entities only move forward from off to on, and no entity exists while they are off. | Billing entities | FR-8's rejection while off matches every other billing-entity call. |
| Presigned storage links expire within 7 days. | S3 and GCS | They cannot back links in pages or future emails; FR-17 and NFR-9 need a stable public address. |
| The PDF renderer takes image files or bytes, not URLs. | Typst | The PDF path reads the image from storage before rendering (FR-15, NFR-10). |
| Hosted invoice and portal pages are served from a different origin than the regional API. | Existing deployment | Image URLs must be absolute (FR-17), built on a public asset address the deployment sets. |
| Platform storage is off by default (S3 and GCS both disabled); PDF links then fail with a system error worded for PDFs. | Existing storage setup | Upload and the image endpoint need their own message for this case. Local e2e needs S3-compatible storage switched on (NFR-11). |
| The API applies no rate limiting; only the event consumers are throttled. At the edge, India's firewall challenges any address that sends more than 100 requests without credentials in 5 minutes; the US and Canada edge policies have no rate rules. | Existing API and infrastructure | NFR-7's format check is the only guard inside the API; with no server cache (NFR-8), each well-formed unknown key that reaches it costs one storage read. Requests forwarded by the asset host all arrive from the host's addresses and count against India's rule, which stays as is (section 11). |
| Flexprice cloud runs three regions, each with its own database and bucket, and a tenant lives in one. An image request runs no page script, unlike the hosted pages, which pick their region's API in the browser. | Existing deployment | An asset URL on one host names its region in the path, as hosted invoice links do, and the host forwards by it. |
| The existing public route group requires a hosted invoice token on every request and marks responses `no-store`. | Existing hosted invoice API | The image endpoint must sit outside that group to serve without a token and with NFR-8's caching. |
| Environments and billing entities are not recorded in the activity log. | Activity log | Asset uploads and removals leave no activity entry in v1. |
| A rendered PDF is stored and re-rendered only on a forced regeneration. | Existing invoice PDFs | FR-16 and NFR-10 follow from this. |
| The console calls most of the API through the SDK, which publishes only on a manual release; environment calls, the hosted invoice page and the portal use plain requests, since the SDK has no routes for them. | Portal repo, release process | Every branding call, the billing entity screen's included, is a plain request, so nothing in FR-9 or FR-12–FR-14 waits for an SDK release; the calls move to the SDK once a release carries the routes. |
| Customer invoice emails are live and carry no logo. | Invoice emails | Only the reuse described in Scope is built now. |

## 7. Current state – what we reuse
<!-- erd:locked -->

| Piece | What it gives us | Reuse as-is / extend / replace |
|---|---|---|
| Platform storage | Upload, download and existence checks on Flexprice-owned buckets, chosen per deployment; callers pick a bucket by purpose (invoice, export, import). Existence checks report not-found the same way on S3 and GCS; download reports every failure, not-found included, as a server error. No delete operation exists | Extend: a public asset purpose with its own bucket in each region, apart from invoice PDFs, so a CDN can later read it directly (section 9.4); image content types added to uploads; download reports not-found distinctly; the storage-off check extended to it |
| Security headers | `nosniff` on every API response | Reuse as-is |
| Request body limit | Cuts a request body off while it is read | Reuse as-is, set to 1 MiB on the upload routes |
| Environment API and its write permission | Environment read, update and clone; writes guarded by environment write permission; responses have their own shape, separate from the stored record | Extend: branding read, upload and remove endpoints under the same permissions; the environment response itself is unchanged |
| Environment settings | One stored value per environment and key, e.g. `invoice_config` (whose invoice number prefix a billing entity overrides with its own column) and `customer_portal_config` (portal theme colours). A key with its own flow (`billing_entity_config`) is refused by the generic settings API and written under a lock after an uncached read | Extend: a `branding_config` key for the environment's logo and icon, handled like `billing_entity_config` |
| Billing entity API and its gating | Entity read and update, rejected while billing entities are off | Extend: same as the environment |
| Invoice issuer resolution | The billing entity that issued an invoice (frozen on finalized invoices, stored on drafts), else the tenant | Reuse as-is for FR-10 |
| Customer's billing entity | The entity that bills a customer, else the default entity, when billing entities are on | Reuse as-is for FR-10 |
| Hosted invoice API | Token-scoped invoice view whose tenant block already carries the issuer's name and billing details | Extend: logo and icon URLs in the tenant block |
| Customer portal session and responses | Session-scoped customer reads; the config response is the environment's stored portal setting as is (version, theme colours, sections, analytics) | Extend: issuer name, logo and icon URLs on a customer-scoped portal response, since the issuer is per customer and the config is a stored setting |
| Invoice PDF pipeline | Renders on first request, stores the PDF, re-renders on a forced regeneration | Extend: read the issuer's image and pass it to the renderer |
| Invoice PDF template | An unused image slot at the top left, beside the "Invoice" title | Extend: fill it with the logo; add the icon-and-name variant |
| Console settings | Environment settings panels and billing entity pages | Extend: upload, replace and remove controls (FR-9) |
| Hosted invoice page and portal surfaces | Page header and title. The portal shell accepts an issuer name, today passed empty; given one, it shows a letter tile and the name in the header, and the name replaces "your account team" in the invoice sheet (letter tile, From, contact line), the no-payment-method notice and the plans card | Extend: issuer name passed in (FR-18); the letter tile becomes the issuer's icon, or is dropped when there is no icon (FR-14, FR-18); logo in the header; favicon set from the icon |
| Static Flexprice favicon | The tab icon on every page | Reuse as-is as the fallback (FR-13) |
| Image decoding and hashing | No image library in the backend's dependencies; the language's standard library decodes and encodes PNG and JPEG and computes SHA-256 | Reuse the standard library; no new dependency |
| Public cached binary endpoint | None exists: the only binary response is the authenticated PDF download, and the only cache header is the hosted invoice `no-store` | New |
| Public asset address | No setting says where images are served from; a deployment API address exists only inside the SAML settings | New setting (section 9.1) |
| Portal hosting | One project serves the hosted invoice page and portal for every region, and can forward a request to another origin by host and path | Extend: an asset host on the same project, with one forwarding rule per region |
| Region in public links | Hosted invoice and portal links carry their region as the first path segment (`us`, `ca`, `in`) | Reuse the same segment in asset URLs |
| India edge firewall | The rate rule in section 6 | Reuse as-is: forwarded image requests count against it (section 11) |

## 8. Solution overview
<!-- erd:locked -->

```mermaid
flowchart LR
  admin([Tenant admin / API client])
  customer([Customer browser])
  subgraph portal[Portal repo]
    console[Console settings]:::new
    pages[Hosted invoice page<br/>and customer portal]:::new
  end
  subgraph api[Flexprice API]
    entityapi[Environment and billing entity API<br/>plus upload and remove]:::new
    lookup[Branding lookup<br/>issuer to name, logo, icon]:::new
    image[Public asset endpoint]:::new
    hosted[Hosted invoice API]
    cportal[Customer portal API]
    pdf[Invoice PDF pipeline]:::new
  end
  db[(Postgres<br/>environment settings and billing entities)]
  store[(Platform storage<br/>invoice bucket)]
  assets[(Platform storage<br/>images bucket)]:::new
  email[Invoice emails<br/>later]
  edge[Asset host]:::new

  admin --> console --> entityapi
  admin --> entityapi
  entityapi -->|re-encoded image| assets
  entityapi -->|image key| db
  customer --> pages
  pages --> hosted
  pages --> cportal
  customer -->|logo, icon, favicon| edge
  edge -->|forwards| image
  hosted --> lookup
  cportal --> lookup
  hosted -->|PDF link| pdf
  cportal -->|PDF link| pdf
  pdf --> lookup
  lookup --> db
  pdf -->|reads image| assets
  pdf -->|stores PDF| store
  image --> assets
  email -.-> lookup
  classDef new fill:#fde68a,stroke:#b45309,color:#000
```

Highlighted pieces are new or extended; the dashed line is future reuse. A self-hosted deployment has no asset host; the browser calls the public asset endpoint directly.

**Main flow (UC1 then UC3–UC5)**
1. An admin uploads a logo or icon from the console or the API.
2. The API checks the request size, the file type from its content, and the image dimensions, then re-encodes the image.
3. The re-encoded image is stored under its tenant, named by its content hash; the environment's settings or the billing entity record that key. Nothing already stored is removed.
4. A customer opens the hosted invoice page or the portal, which calls its existing API.
5. That API works out the issuer (FR-10) and runs the branding lookup (FR-11), which returns the issuer's name and logo and icon URLs built on the deployment's public asset address.
6. The page draws the header and sets the tab icon; the browser loads the images from the asset host, which forwards each request to the region's public image endpoint. The endpoint reads the image from storage and returns it with long-lived cache headers.
7. On the first request for a PDF (from these pages, the API or an invoice webhook), the PDF pipeline runs the same lookup, reads the image from storage, renders the PDF and stores it.

## 9. Detailed design
<!-- erd:locked -->

### 9.1 Data model

```mermaid
erDiagram
  TENANT ||--o{ ENVIRONMENT : has
  ENVIRONMENT ||--o{ SETTINGS : has
  ENVIRONMENT ||--o{ BILLING_ENTITY : has
  SETTINGS {
    string environment_id
    string key "branding_config, new"
    jsonb value "logo_key, icon_key"
  }
  BILLING_ENTITY {
    string id
    string environment_id
    string name
    jsonb settings "new, nullable: branding_config"
  }
```

The environment's pair is an environment setting. The entity's pair is an override of that setting stored on the entity, in the same `settings` column shape customers and subscriptions use to override environment settings (`SettingsOverride`), so both levels hold the same `BrandingConfig` type.

**Environment: setting `branding_config`** (no schema change)

| Field | Type | Meaning |
|---|---|---|
| logo_key | string, omitted when unset | Image key of the environment's logo. |
| icon_key | string, omitted when unset | Image key of the environment's icon. |

No row, or a field left out, means not uploaded. The generic settings API refuses writes and deletes of this key, as it does for `billing_entity_config`; only the upload and remove endpoints change it.

**Billing entity: new column**

| Table | Column | Type | Null | Default | Why |
|---|---|---|---|---|---|
| billing_entities | settings | jsonb | yes | null | The environment settings this entity overrides, as `SettingsOverride`; only `branding_config` (`logo_key`, `icon_key`) is used. Null, or no `branding_config`, means the entity has no assets. |

`branding_config` is accepted only on billing entities: customer and subscription create and update requests that carry it in their `settings` are rejected with a validation error. The entity's `settings` are not returned on the billing entity response and are written only by the branding upload and remove endpoints.

- **Image key:** `<tenant id>/<sha256 of the stored bytes, hex>.<png|jpg>`, for both environment and billing entity assets. The extension sets the served `Content-Type`. Scoping by tenant keeps each tenant's images apart, so a later clean-up of a tenant touches no one else. Each environment's setting and each billing entity record their own key, so environments still have their own logo and icon; identical bytes in two environments are one object. The stored image can be larger than the upload after re-encoding; the 512 KB limit applies to the upload.
- **Storage object:** the image key itself, `<tenant id>/<file>`, at the root of the region's images bucket, through a new public asset storage purpose (section 7). The bucket is set per storage provider, as the invoice bucket is: `s3.public_asset.bucket` or `gcs.public_asset.bucket`, using the same region, credentials and on/off switch as invoice storage. With no images bucket set, upload and the image endpoint fail with a message naming the setting. Because the object name equals the key, a CDN can map a URL path straight to the object (section 9.4).
- **Public asset layer:** storing, serving and reading images by key is a generic layer (`PublicAssetService`) that any flow can use for images it serves publicly; each flow keeps its own upload rules (here: logo and icon dimensions and the 512 KB limit) and records the keys it uses. The key carries no flow name, so identical bytes in one tenant are one object; objects are never deleted. Private files must not use this layer.
- **Migration:** an optional JSON field on the billing entity ent schema, and its nullable `settings` column added in one versioned SQL migration; no backfill. Null is "no override", which is a real state, not a default. The environment setting needs no migration.
- **Writes:** the environment's setting is changed in a transaction that takes a lock on the environment's `branding_config`, reads the stored value bypassing the settings cache, sets one field and saves, so uploading the logo and the icon at the same time keeps both. A billing entity's key is written the same way: a transaction that takes a lock on the entity's settings, reads the entity, sets one field of `branding_config` and writes only the `settings` column, so it never overwrites the other key or the entity's other fields.
- **Reads:** the branding lookup and environment responses read `branding_config` from the database, not the per-pod settings cache, so an upload shows on every pod at once.
- **Environment clone:** does not copy the logo or icon; a cloned environment starts with none, as clone today copies only features and plans.
- **Config:** `assets.base_url`, the public address asset URLs are built on, named like the existing `hosted_invoice.base_url`, `checkout.base_url` and `auth.saml.base_url`. Asset URLs are `<base_url>/<asset key>`. On Flexprice cloud it is the asset host with the region, `https://assets.flexprice.io/<region>`, as `hosted_invoice.base_url` is `https://invoice.flexprice.io/<region>`; a self-hosted deployment sets its own API address with the endpoint path, `https://<api host>/v1/assets`. Clients only use URLs the API returns and never build them. When it is empty, URL fields are omitted and surfaces show their fallbacks, as an empty `hosted_invoice.base_url` already yields no hosted links.

### 9.2 API contracts

**Upload an asset**
- `PUT /v1/environments/{id}/branding/{asset}` and `PUT /v1/billing-entities/{id}/branding/{asset}`, where `{asset}` is `logo` or `icon`.
- Auth: API key or session with environment write (environment route) or billing entity write (entity route) permission.
- Request: `multipart/form-data` with one part `file`.
- Response `200`: the branding object below with the new URLs.
- Any error leaves the current key unchanged (FR-5). Errors:

| Status | When |
|---|---|
| 400 | No `file` part; body over 1 MiB (NFR-3); not PNG or JPEG by content (FR-2); over 512 KB (FR-3); under 128 px on a side, or an icon that is not square (FR-4); over 4 million pixels (NFR-2). The message names the rule. |
| 400 | Entity route while billing entities are not enabled, with the same error other billing-entity calls return (FR-8). |
| 403 | Missing write permission (NFR-5). |
| 404 | Environment not in the caller's tenant, or billing entity not in the caller's tenant and environment (NFR-6). |
| 500 | Platform storage switched off or without an images bucket, with a message naming the setting to configure (the existing storage errors are worded for PDFs). |

**Remove an asset**
- `DELETE /v1/environments/{id}/branding/{asset}` and `DELETE /v1/billing-entities/{id}/branding/{asset}`.
- Clears the key only; the stored image stays (NFR-9). Removing an asset that is not set succeeds.
- Response `200`: the branding object below. Errors as for upload, minus the file errors.

**Read**
- `GET /v1/environments/{id}/branding` (environment read permission) and `GET /v1/billing-entities/{id}/branding` (billing entity read permission; rejected while billing entities are off, as other entity reads are). The environment and billing entity responses themselves are unchanged, as environment settings such as the invoice number prefix are not part of the environment response either.
- The branding object, shared by read, upload and remove; a URL is omitted when that asset is not set, and the stored keys are not returned. An entity's object shows only its own assets, not the environment's it falls back to.

```json
{
  "logo_url": "https://assets.flexprice.io/us/tenant_01…/9f2c…e1.png",
  "icon_url": "https://assets.flexprice.io/us/tenant_01…/41ab…7d.png"
}
```

**Serve an image**
- `GET /v1/assets/{tenant_id}/{file}`, the public asset endpoint, in the existing unauthenticated `/v1` route group, outside the hosted invoice token group (section 6). The global CORS and security headers it inherits do not block cross-origin `<img>` loads.
- `200`: image bytes, `Content-Type` from the key's extension, `Cache-Control: public, max-age=31536000, immutable`, `ETag` set to the quoted hash (NFR-4, NFR-8).
- `304`: `If-None-Match` matches.
- `404`: the path does not match `<tenant id>/<64 hex>.<png|jpg>`, or storage reports no such object (download extended to say so, section 7). The format check runs before storage (NFR-7).
- `500`: any other storage failure, sent without the caching headers. The tenant id is 1–50 letters, digits, `_` or `-`: ids are usually prefixed ULIDs (`tenant_…`), but the self-hosted default tenant is a bare all-zero UUID, so a strict prefix check would break it.

**Asset host (Flexprice cloud)**
- `https://assets.flexprice.io/<region>/<tenant_id>/<file>` forwards to that region's `GET /v1/assets/{tenant_id}/{file}`; `<region>` is `us`, `ca` or `in`.
- It is a domain on the portal's hosting project, as `invoice.flexprice.io` is, with one forwarding rule per region limited to that host. Other paths are not forwarded; the host also serves the project's own pages, as every domain on the project does.
- The host keeps no copies: storing copies of forwarded responses is switched off for these paths, so every request reaches the region.
- The endpoint stays reachable on the regional API address.
- Staging uses `https://assets-dev.flexprice.io/in`, forwarded the same way to the staging API.

**Issuer branding on customer-facing responses**
- The hosted invoice response's `tenant` block gains `logo_url` and `icon_url` for the invoice's issuer (FR-17). Its `name` stays the frozen issuer name.
- New `GET /v1/customer/portal/branding` (portal session), a small computed read like the portal's `/integrations`, returns the customer's issuer; URL fields are omitted when not set:

```json
{
  "name": "Acme India",
  "logo_url": "https://assets.flexprice.io/us/tenant_01…/9f2c…e1.png"
}
```

### 9.3 Flows

**Upload**

```mermaid
sequenceDiagram
  actor Admin
  participant API as Flexprice API
  participant Store as Platform storage
  participant DB as Postgres
  Admin->>API: PUT …/branding/logo (multipart)
  API->>API: body cap, type from content, size, dimensions and pixel cap from header
  API->>API: decode, re-encode in the same format (JPEG at high quality), hash the result
  API->>Store: is <key> already in the images bucket?
  alt not stored yet
    API->>Store: store <key>
  end
  API->>DB: set logo key in branding_config (environment setting or entity settings)
  API-->>Admin: 200 branding object (logo_url, icon_url)
```

**Branding lookup** (one function used by the hosted invoice API, the portal API, the PDF pipeline and, later, emails)
1. Find the issuer (FR-10). For an invoice, the billing entity ID from its frozen snapshot, or a draft's own entity; the name comes from the invoice as today. For the portal, the customer's billing entity, else the tenant.
2. If the issuer is a billing entity with a logo or an icon, use the entity's two keys; otherwise use the two keys in the `branding_config` setting of the invoice's or customer's environment (FR-11).
3. Return the name, and an absolute URL for each key that is set.

**PDF render**

```mermaid
sequenceDiagram
  participant Caller as Page, API or webhook
  participant PDF as PDF pipeline
  participant Store as Platform storage
  participant R as Renderer
  Caller->>PDF: PDF for invoice
  alt PDF already stored and not forced
    PDF-->>Caller: stored PDF
  else render
    PDF->>PDF: branding lookup
    PDF->>Store: download logo, else icon
    alt image missing
      PDF->>PDF: render with the no-asset fallback
    else read fails
      PDF-->>Caller: error, nothing stored; retried on the next request (NFR-10)
    end
    PDF->>R: invoice data + image file
    R-->>PDF: PDF
    PDF->>Store: store PDF
    PDF-->>Caller: PDF link
  end
```

The template fills its existing top-left image slot with the logo. With only an icon, it shows the icon next to the issuer's name in the same slot. With neither, today's layout is unchanged (FR-15).

### 9.4 Serving path and CDN migration

v1 serves images through the API: the asset host forwards each request to the region's public image endpoint, which reads the images bucket. Traffic is expected to be low. Keys are content hashes and responses may be cached for a year (NFR-8), so a browser fetches each image about once, and a new upload gets a new URL. A CDN is added only if image traffic starts to show in API load or memory, or India's rate rule starts challenging image requests (section 11).

```mermaid
flowchart LR
  browser([Browser or email client]) -->|assets.flexprice.io/in/tenant/hash.png| host[Asset host<br/>forwarding rule per region]
  host -->|/us| apius[US API<br/>/v1/assets/...]
  host -->|/ca| apica[Canada API<br/>/v1/assets/...]
  host -->|/in| apiin[India API<br/>/v1/assets/...]
  apius --> bus[(US images bucket<br/>GCS, private)]
  apica --> bca[(Canada images bucket<br/>GCS, private)]
  apiin --> bin[(India images bucket<br/>S3, private)]
```

What v1 already fixes so the move needs no code or data change:
- **URLs:** `https://assets.flexprice.io/<region>/<tenant id>/<file>` stays the public address. URLs already sent in emails keep working after the move.
- **Path equals object:** after the region, the URL path is the object name in the images bucket.
- **Separate bucket:** images never share a bucket with invoice PDFs, so a CDN can be given read access to images alone.
- **Keys, not URLs, are stored:** URLs are built from `assets.base_url` at read time (section 9.1).
- **Cache headers:** responses are already `immutable` with an ETag, so a CDN can keep each object indefinitely with no invalidation.

**After the move:** one GCP global load balancer with Cloud CDN answers for `assets.flexprice.io`. Its URL map sends each region's path to that region's bucket and strips the region from the path. The buckets stay private: the US and Canada buckets grant read access only to the Cloud CDN service account, and the India S3 bucket allows reads only from a dedicated read-only AWS key that Cloud CDN signs its requests with (private origin authentication).

```mermaid
flowchart LR
  browser([Browser or email client]) -->|same URL| lb[Global load balancer<br/>+ Cloud CDN]
  lb --> map{URL map<br/>strips the region}
  map -->|/us/* to tenant/hash.png| bus[(US images bucket<br/>GCS, private)]
  map -->|/ca/*| bca[(Canada images bucket<br/>GCS, private)]
  map -->|/in/* via internet origin,<br/>signed requests| bin[(India images bucket<br/>S3, private)]
  apis[Regional APIs] -.write on upload,<br/>read for PDFs.-> bus & bca & bin
```

**Migration steps**

```mermaid
flowchart TD
  a[Create the load balancer, URL map, backend buckets,<br/>India internet origin with its signing key, certificate] --> b[Test on the load balancer's address:<br/>a known image per region returns the same bytes]
  b --> c[Point the assets.flexprice.io DNS record<br/>from the asset host to the load balancer]
  c --> d[Watch errors and cache hits]
  d --> e[Remove the asset host's forwarding rules]
```

The API's image endpoint stays for self-hosted deployments, whose `assets.base_url` points at their own API. A rollback is the DNS record pointed back at the asset host. Costs to accept at that point: a fixed monthly charge for the load balancer, AWS egress on India cache misses, and a long-lived AWS key held in GCP that needs rotating.

### 9.5 Frontend (portal repo)

| Surface | Change | States |
|---|---|---|
| Console, environment settings | A Branding tab under Organization, beside the organisation's profile, for the current environment, with Logo and Icon rows: current image, Upload or Replace (PNG/JPEG picker), Remove. A picked file opens the preview (FR-9) with Use this logo or Use this icon, Choose another file and Cancel; only the first uploads. It calls the environment routes with a plain request, like the console's existing environment calls, not a settings key. | Empty, previewing, uploading, set, error (the backend's message, shown as is inside the preview). |
| Console, billing entity page | The same block and preview on the entity's Branding tab, beside its details. Already hidden while billing entities are off. | As above. |
| Hosted invoice page | Header: logo; else icon next to the name; else the name (FR-12). Tab: set the page icon to `icon_url` once it has loaded; otherwise keep the static Flexprice favicon (FR-13). | Loading state unchanged. An image that fails to load is treated as not uploaded: the header and tab switch to the no-asset layout. |
| Customer portal | Load `/customer/portal/branding`. Header: logo; else icon next to the name; else the name; then a muted "Billing" (FR-14). Pass the name to the portal shell so the invoice sheet, contact line, no-payment notice and plans card name the issuer; the square mark shows the icon or nothing (FR-18). Tab as on the hosted page. | If the branding call fails, today's header and wording stay. An image that fails to load is treated as not uploaded, as on the hosted page. |

Alt text on every logo and icon is the issuer's name (NFR-12). The console adds no checks of its own on how an image looks: the admin judges it from the preview, and the API's rules (FR-2–FR-4, NFR-2) are the only rejections.

## 10. Cross-cutting concerns
<!-- erd:locked -->

| Concern | How the design handles it | NFR |
|---|---|---|
| Upload safety | Body cap while reading, type from content, size, dimensions and pixel cap from the header before decoding, then a full re-encode; only PNG and JPEG are ever stored. | NFR-1, NFR-2, NFR-3 |
| Serving safety | Exact `Content-Type` from the stored extension plus `nosniff`; the path is validated before storage is touched. | NFR-4, NFR-7 |
| Access control | Upload and remove reuse environment and billing entity write permission; lookups are scoped to the caller's tenant and environment. | NFR-5, NFR-6 |
| Privacy | Logos are public by nature. Metadata such as EXIF location is stripped on upload. Public URLs contain the tenant ID, which is not a credential. | NFR-1 |
| Observability | Rejected uploads return a message naming the rule and are not logged as errors. Storage failures on upload, on the image endpoint and during PDF rendering are logged with the tenant, environment and entity IDs. | NFR-10 |
| Failure: storage off or unreachable | Upload returns 500 with a branding-specific message and keeps the current key. The image endpoint returns 500 without caching headers, so nothing bad is cached; the hosted page and portal treat the failed image as not uploaded and show the no-asset layout, with the Flexprice favicon in the tab. PDF rendering fails and is retried, since a stored PDF is never re-rendered; only an image that no longer exists renders the no-asset header. | NFR-10, NFR-12 |
| Failure: public address not configured | URL fields are omitted, so the hosted page and portal show their no-asset fallback. PDFs stay branded, since they read storage by key. | — |
| Failure: asset host down or misrouted | Images fail to load and the pages show the no-asset layout, as for a failed image above. PDFs are unaffected, since they read storage directly. Pointing `assets.base_url` back at the regional API address restores images on pages loaded afterwards. | — |
| Failure: portal branding call fails | The portal keeps today's header and wording. | — |
| Idempotency and concurrency | The same image always produces the same key, so a repeated upload stores nothing new. Two concurrent uploads to one asset end with the last write's key; both images stay stored. Concurrent uploads of the logo and the icon both stick (section 9.1, Writes). | NFR-9 |
| Performance and caching | Browsers may cache each image for a year, and a new upload gets a new URL, so nothing needs invalidating. No server cache in v1. A PDF render adds one storage read. | NFR-8 |
| Backward compatibility | New columns are nullable with no backfill, and new response fields are omitted when unset, so existing clients see no change. Stored PDFs are untouched. | — |
| Portability | Storage goes through the existing provider abstraction, unchanged on S3, GCS and S3-compatible storage. | NFR-11 |

## 11. Risks & open questions
<!-- erd:locked -->

**Risks**

| Risk | Likelihood / Impact | Mitigation |
|---|---|---|
| Requests for random well-formed image paths each cost one storage read, and the API has no rate limiting. | Low / Medium | Path check before storage; a storage "not found" is cheap. Add per-IP limits if abuse appears. |
| The image endpoint holds the whole image in memory for each request it serves, and a stored image can exceed the upload limit (section 9.1), so a flood of requests for one valid image can exhaust a pod's memory. | Low / High | Not bounded in v1 (open questions). Moving to a CDN (section 9.4) takes this traffic off the API. |
| India's edge firewall counts forwarded image requests against the asset host's addresses, so a burst (for example an invoice email sent to many customers at once) can get image requests challenged and images broken for a few minutes. | Medium / Medium | Accepted for v1: the rule stays as is. Moving to a CDN (section 9.4) takes image requests off the API. |
| One asset host fronts every region, so a fault or a wrong rule there breaks images in all of them. | Low / Medium | The pages that show the images are served by the same provider; PDFs read storage directly; `assets.base_url` can be pointed back at the regional API address. |
| A lifecycle rule on an images bucket could expire images and break links. | Low / High | The images buckets are created with no expiry rule. |
| Public image URLs reveal the tenant ID to anyone who sees a page or, later, an email. | Medium / Low | The ID grants nothing without an API key or session token; URLs carry no other data. |
| A rebranded billing entity shows its new logo next to its old frozen name on earlier finalized invoices. | Medium / Low | Accepted: the logo is read live by decision. A stored PDF keeps the logo of its first render; only `force_generate`, the uncached binary download or a first render after the rebrand pick up the new one. |
| A PDF rendered during a storage read failure is stored without branding and stays that way. | Low / Medium | The failure is logged; a forced regeneration restores the branding. |
| A phone-photo JPEG with an orientation tag shows rotated once metadata is stripped. | Low / Low | Logos are rarely photos. The preview draws the picked file upright, so the difference shows only after saving, when the field shows the stored image and the tenant can replace it. |
| Stored images are never deleted, so storage only grows. | Low / Low | Each upload is capped at 512 KB, though the stored image can be larger (section 9.1); tenant-scoped paths would allow a later clean-up of removed tenants. |

**Open questions**

| Question | Owner | Blocks |
|---|---|---|
| Bound the image endpoint's memory inside the API, for example one shared in-process copy per image? | Paras | Nothing in v1 |
| Per-IP rate limiting for public endpoints? | Backend team | Nothing in v1 |
| Who adds the asset domains (`assets.flexprice.io`, `assets-dev.flexprice.io`) to the hosting project and their DNS records. | Portal, Infra | Release |
| When to move images to a CDN (section 9.4). | Paras | Nothing in v1 |
| Which asset the invoice email header uses (logo, or icon + name). | Invoice email work | Email integration |
