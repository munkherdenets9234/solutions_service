# Google reviews integration — design

Date: 2026-12-11. Scope: travel agency solution (service, admin, storefront).

## Intent

The agency wants Google Business Profile reviews to appear on the storefront without manual copying, and wants visitors to be able to leave a review on Google.

Success criteria:

1. Reviews on the agency's Google Business Profile appear in the existing reviews list and on the storefront within one sync interval, without admin action.
2. Visitors can open Google's write-review page from the storefront in one click. The review they write returns through the next sync.
3. Admin can connect or disconnect Google, trigger a sync, see sync status and errors, and hide any review.
4. A Google outage, expired token or API error never removes or corrupts reviews already stored.

Facts and assumptions:

- Stated by the user: pull with the Business Profile API; auto-publish imported reviews; the agency owns the profile and can grant OAuth.
- Fact about Google: no API can post a review. "Add a review" is therefore a link to Google's write-review page, not a form on our site.
- Assumption: Google Business Profile API access has been, or will be, approved for the agency's Google Cloud project. Approval can take weeks. Until then sync stays disabled.

## Approach

Sync worker in the Go service upserts Google reviews into the existing `reviews` collection. Rejected: separate collection (duplicates rating math and UI), live fetch from the storefront (quota, no moderation, credentials in the storefront).

## Model changes (`internal/models/review.go`)

Add to `Review`, all optional so manual reviews are unchanged:

- `source` string: `website` (submitted on our storefront), `tripadvisor`, `google`, or `other`. Empty is read as `tripadvisor` (most existing rows came from TripAdvisor). Admin can change `source` on any non-Google review. Backfilling stored empty values to `tripadvisor` is a bulk data change and needs the owner's approval before it runs; reads work without it.
- `google_review_id` string: Google's review resource name. Unique per tenant (partial unique index where non-empty).
- `google_reviewer_name`, `google_reviewer_photo_url` string.
- `google_update_time` time: Google's `updateTime`, used to skip unchanged rows.
- `hidden` bool: excluded from public reads. Default false.
- `google_removed` bool: set when a review disappears from Google. Treated as hidden.

`related_customer` carries the reviewer's display name so existing UI works. `review` locale map stores the text under the detected language key, falling back to `en`. Google reviews are read-only text in admin (edits would be overwritten by the next sync); only `hidden` can be changed.

New collection `google_connections`, one document per tenant:

- `tenant_id`, `account_id`, `location_id`, `place_id` (for the write-review link), `refresh_token_enc` (AES-GCM, key from config), `connected_by`, `connected_at`.
- Status fields: `last_sync_at`, `last_sync_ok`, `last_error` (short, no token or response body), `last_synced_count`.

## Source badge

Every review shows a small badge from `source`: Website, TripAdvisor, Google (with Google logo). Shown on the storefront reviews list and home section, and as a column and filter in the admin reviews list. Admin review form gets a `source` select (Google fixed, read-only). Public `GET /reviews` returns `source` per item and accepts an optional `?source=` filter. The existing storefront `source` field (tour or partner label) is renamed `context` to avoid confusion.

## Submit flow

Storefront `ReviewForm` posts to our backend as today; the review is saved with `source=website`. Google cannot receive reviews from our server, so the success screen adds a "Post it on Google too" step: button copies the review text to the clipboard and opens the Google write-review page in a new tab. The customer must finish posting there; this cannot be automatic. The Google copy returns through sync as a separate `google` review. To avoid showing the same review twice, the sync mapper skips a Google review whose reviewer name, star and text match a `website` review of the same tenant, and marks that website review `also_on_google`. Matching is best effort.

## Backend components

- `internal/service/google_client.go`: thin interface over the Google OAuth token endpoint and Business Profile reviews endpoint. Real implementation uses `net/http`; tests use a stub. One purpose: talk to Google.
- `internal/service/google_review_service.go`: connect (exchange auth code, store encrypted refresh token, list accounts and locations), disconnect (delete connection; keep imported reviews and mark none removed), `SyncTenant` (fetch all pages, map, upsert, mark absent ones `google_removed`).
- `internal/service/google_sync_worker.go`: ticker loop like `mail_worker.go`. Interval from config (default 6 h). Iterates tenants with a connection, bounded concurrency, per-tenant timeout, jittered start. Stops on context cancel.
- Dedup: before insert, match against `website` reviews (normalized name, star, text); on match link instead of insert.
- Mapper (pure function): Google review to `models.Review`. Star enum `ONE..FIVE` to 1..5. Reviews with no comment text are imported with empty text and still count toward the average.
- Repositories: `google_connection_repo.go`; `ReviewRepo` gains `UpsertGoogle` (filter by tenant and `google_review_id`, `$set` Google fields, `$setOnInsert` `created_at`) and `MarkGoogleRemoved`.

Error handling:

- Token refresh failure with `invalid_grant`: set `last_ok=false`, `last_error="reconnect required"`, stop syncing that tenant until reconnect. Do not retry in a loop.
- Other API errors or timeouts: record error, keep existing rows, retry next tick.
- A page fetch that fails midway aborts the run before the removal step, so a partial list never marks reviews removed.
- Never log tokens or full Google response bodies.

## API

Admin (token, role admin; mutations behind the subscription gate):

- `GET /admin/integrations/google`: status (connected, location, last sync, last error).
- `GET /admin/integrations/google/auth-url`: returns the Google consent URL (state signed, bound to tenant and user).
- `POST /admin/integrations/google/callback`: body `{code, state}`; stores the connection; returns locations to choose from.
- `PUT /admin/integrations/google/location`: select account and location.
- `POST /admin/integrations/google/sync`: run a sync now (rate limited).
- `DELETE /admin/integrations/google`: disconnect.
- `PATCH /admin/reviews/:id/hidden`: toggle `hidden`.

Public (API key only):

- Existing `GET /reviews`: filter out `hidden` and `google_removed`; response items gain `source`, `reviewer_photo_url`. Average and total computed over the visible set.
- `GET /reviews/google-link`: returns `{write_review_url}` built from `place_id`, or 404 when not connected.

## Admin UI

- Settings card "Google reviews": connect button (redirects to Google), location picker after callback, last sync time, error banner with "Reconnect", "Sync now", "Disconnect".
- Reviews list: Google badge, reviewer name and photo, text read-only on edit page, hide/show toggle.

## Storefront

- `ReviewsSection` and `/reviews` page: show `Google` as the source with the Google-sourced reviewer name and photo; Google attribution as Google's terms require.
- New `WriteGoogleReviewButton`: links to the write-review URL; shown on `/reviews`, the home reviews section and footer; hidden when the endpoint returns 404.
- Translation keys added for en, mn, ko with the existing translation mechanism.

## Configuration

`GOOGLE_OAUTH_CLIENT_ID`, `GOOGLE_OAUTH_CLIENT_SECRET`, `GOOGLE_OAUTH_REDIRECT_URL`, `GOOGLE_TOKEN_ENC_KEY` (32 bytes, base64), `GOOGLE_SYNC_INTERVAL` (default `6h`). If any of the first four is unset the feature is off: one startup WARN, `/readyz` shows `google_reviews` disabled, admin and public Google routes answer 404 or "not configured". Partial config fails Validate by name.

## Testing

- Mapper unit tests (stars, missing comment, language fallback, reviewer fields).
- Service tests with the stub client: first import, repeat sync is idempotent, updated review changes only when `updateTime` moves, removal marked only after a complete fetch, partial fetch marks nothing, `invalid_grant` stops the tenant, API error keeps data.
- Encryption round-trip and tamper test.
- API tests (`test/api`, `TEST_MONGO_URI`): route auth, hidden filtering, average over visible set, link endpoint 404 when unconnected.
- Manual check owed: real OAuth consent and sync against the agency's profile once API access is approved.

## Out of scope

Replying to reviews from admin, importing from other platforms, posting reviews through the API (impossible), per-tour mapping of Google reviews, multiple locations per tenant.

## Open risks

- Business Profile API access approval timing.
- Google's terms on displaying and caching review content; attribution must be kept.
- Production needs the new env vars on Render and the OAuth redirect URL registered in Google Cloud.
