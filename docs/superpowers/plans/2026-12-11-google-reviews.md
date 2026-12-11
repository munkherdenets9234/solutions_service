# Google Reviews + Source Badge Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show a source badge (Website / TripAdvisor / Google) on every review, auto-import the agency's Google Business Profile reviews, and let a customer who submits a review on our site continue to Google's write-review page.

**Architecture:** Extend the existing `reviews` collection with `source` and Google fields. A background worker in the Go service syncs Google reviews per tenant through an OAuth refresh token stored encrypted. Admin gets a Google settings card; storefront gets badges and a write-on-Google step. Phase A (Tasks 1-3, badge) ships on its own; Phase B (Tasks 4-10, Google sync backend) and Phase C (Tasks 11-13, UI) follow.

**Tech Stack:** Go 1.x, gin, MongoDB driver v1.17, zap; Next.js (admin :3001, storefront) TypeScript.

**Spec:** `docs/superpowers/specs/2026-12-11-google-reviews-design.md` (in this repo). Read it first.

Repos (all under `D:\bkup\projects\inno nomads\1. Travel agency\`): `travel agency service` (Go), `travel agency admin`, `travel agency storefront`. Go module path `github.com/eandstravel/digitalservice`.

## Global Constraints

- Verify command before every commit in the service: `go build ./... && go vet ./internal/... ./pkg/... && go test ./internal/... ./pkg/... -count=1`. Never `go test ./...` except `test/api`, which needs `TEST_MONGO_URI` and database `tpl_test_run` only.
- Never log tokens, `Authorization`, request or Google response bodies. Client errors are generic. Tests build secret-looking strings at run time (gitleaks pre-commit).
- Every tenant query is scoped by tenant. New admin routes are authenticated; mutations behind the subscription gate, role admin.
- `source` values: `website`, `tripadvisor`, `google`, `other`. Empty reads as `tripadvisor`. Admin cannot set `google`.
- Sync default interval `6h`. Env: `GOOGLE_OAUTH_CLIENT_ID`, `GOOGLE_OAUTH_CLIENT_SECRET`, `GOOGLE_OAUTH_REDIRECT_URL`, `GOOGLE_TOKEN_ENC_KEY` (32 bytes base64), `GOOGLE_SYNC_INTERVAL`. Any of the first four unset = feature off with one startup WARN. Partial set fails Validate by name.
- Do not backfill stored data, run migrations, push, deploy, or change Render/Vercel settings without the owner's explicit approval.
- Do not stage unrelated working-tree changes (`AGENTS.md`, `handover.md`, `go.mod`, `go.sum` already modified): `git add` named files only.
- Google endpoints (confirm against current Google docs when implementing Task 8): auth `https://accounts.google.com/o/oauth2/v2/auth` (scope `https://www.googleapis.com/auth/business.manage`, `access_type=offline`, `prompt=consent`), token `https://oauth2.googleapis.com/token`, accounts `https://mybusinessaccountmanagement.googleapis.com/v1/accounts`, locations `https://mybusinessbusinessinformation.googleapis.com/v1/{account}/locations?readMask=name,title,metadata`, reviews `https://mybusiness.googleapis.com/v4/{account}/{location}/reviews` (`pageSize`, `pageToken`). Write-review link `https://search.google.com/local/writereview?placeid={placeId}`.

## Review Focus

- Google review with empty comment: imported, counted in the average, storefront shows stars and reviewer without a blank quote.
- Sync fetch fails on page 2 of 3: nothing marked removed, nothing deleted (Task 9).
- Same Google review synced twice, or edited on Google: one row, text updated only when `updateTime` moved (Task 7, 9).
- Customer submits on site then posts on Google: shown once, not twice (Task 7).
- `invalid_grant` on refresh: tenant paused with "reconnect required", no retry loop, other tenants still sync (Task 9, 10).
- Reviewer name or text containing HTML or very long text: stored as plain text, rendered escaped, length capped (Task 7).
- Public write-review link when Google is not connected: endpoint 404, storefront hides button (Tasks 11, 13).

---

## PHASE A — Source badge

### Task 1: Review model, DTO, filters (service)

**Files:**
- Modify: `internal/models/review.go`, `internal/dto/review.go`, `internal/service/review_service.go`, `internal/api/tenant/public/storefront.go:167-197`, `internal/repository/indexes.go:52`
- Test: `internal/dto/dto_test.go`, `internal/service/review_service_test.go`, `test/api/tenant_reviews_test.go`

**Interfaces:**
- Produces: consts `models.ReviewSourceWebsite|Tripadvisor|Google|Other` (string); `models.NormalizeSource(s string) string` (empty or unknown stored value -> `tripadvisor`); `models.Review` new fields (bson/json snake_case): `Source string`, `GoogleReviewID string`, `GoogleReviewerPhotoURL string`, `GoogleUpdateTime *time.Time`, `Hidden bool`, `GoogleRemoved bool`, `AlsoOnGoogle bool`. `dto.ReviewResponse` gains `Source string`, `ReviewerPhotoURL string` (omitempty). `service.ListReviewsFilter` gains `Source string` and `PublicOnly bool` (excludes `hidden` and `google_removed`).

- [ ] **Step 1: Write failing tests.** `TestNormalizeSource` (`""`->`tripadvisor`, `"website"`->`website`, `"bogus"`->`tripadvisor`); `TestToReviewResponse_Source` (empty model source gives `"tripadvisor"`, google source keeps photo); service test `TestReviewList_PublicOnlyHidesHiddenAndRemoved`; `TestReviewCreate_RejectsGoogleSource` (admin create/update with `source=google` or an unknown value returns a validation error) and `TestPublicCreateReview_SetsWebsiteSource` in `test/api/tenant_reviews_test.go`.
- [ ] **Step 2: Run** `go test ./internal/dto ./internal/service -run "Source|PublicOnly" -count=1`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** model fields and `NormalizeSource`; map in `ToReviewResponse`; `CreatePublicReviewRequest.ToModel` sets `Source: website`; `ReviewService.Create/Update` validate `source` is one of `website|tripadvisor|other` when present (Google only via sync); `List` applies `Source` filter (normalized: filter `tripadvisor` matches empty too) and `PublicOnly`; public `ListReviews` passes `PublicOnly: true` and reads optional `?source=`. Add partial unique index on `{tenant_id, google_review_id}` where `google_review_id` is a non-empty string, in `indexes.go`.
- [ ] **Step 4: Run** the verify command. Expected: PASS. Run `test/api` reviews tests with `TEST_MONGO_URI` set. Expected: PASS.
- [ ] **Step 5: Commit** named files: `feat(reviews): add source and google fields to review model`.

### Task 2: Admin badge, filter, source select

**Files (repo `travel agency admin`):**
- Modify: `src/lib/types.ts:198`, `src/lib/data/reviews.ts`, `src/app/(dashboard)/reviews/page.tsx`, `src/app/(dashboard)/reviews/actions.ts`, `src/components/admin/ReviewForm.tsx`
- Create: `src/components/admin/SourceBadge.tsx`

**Interfaces:**
- Produces: `type ReviewSource = 'website' | 'tripadvisor' | 'google' | 'other'`; `Review` gains `source?: ReviewSource`, `hidden?: boolean`, `google_removed?: boolean`, `google_reviewer_photo_url?: string`; `<SourceBadge source={ReviewSource | undefined} />` (undefined renders TripAdvisor); `listReviews` filters accept `source`.

- [ ] **Step 1: Implement** `SourceBadge` (label + color per source, Google gets text "Google"), a Source column and `source` filter control on the list page, and a `source` select (website, tripadvisor, other) in `ReviewForm`; for a Google review the select is replaced by a read-only badge and the review text fields are disabled. `actions.ts` passes `source`.
- [ ] **Step 2: Verify:** `npm run lint && npx tsc --noEmit` in the admin repo. Expected: clean. Browser check owed: list shows badges, filter narrows rows, form saves source.
- [ ] **Step 3: Commit:** `feat(admin): source badge, filter and select on reviews`.

### Task 3: Storefront badge and `context` rename

**Files (repo `travel agency storefront`):**
- Modify: `src/lib/data/reviews.ts`, `src/components/sections/ReviewsSection.tsx`, `src/app/[locale]/reviews/page.tsx:53,116`, `src/app/[locale]/page.tsx:67`, `src/types/i18n.ts`, translation files under `src/locales/` (en, mn, ko)
- Create: `src/components/ui/SourceBadge.tsx`

**Interfaces:**
- Produces: `ReviewDisplayItem` gains `context: string` (the tour/partner label formerly `source`) and `source: 'website'|'tripadvisor'|'google'|'other'`, `photoUrl?: string`; `<SourceBadge source t />`; translation keys `reviews.source_website|source_tripadvisor|source_google|source_other`.

- [ ] **Step 1: Implement** the rename (`source` -> `context` in both pages and `ReviewsSection`), map the API `source` (default `tripadvisor`), render the badge next to the customer line, render Google reviewer photo when present, and skip the quote block when text is empty.
- [ ] **Step 2: Verify:** `npm run lint && npx tsc --noEmit`. Browser check owed: badges on `/reviews` and home for all three locales.
- [ ] **Step 3: Commit:** `feat(storefront): source badge on reviews`.

---

## PHASE B — Google sync backend

### Task 4: Config and feature flag

**Files:** Modify `internal/config/config.go`, `internal/bootstrap/wiring.go`; add `internal/config/google_reviews_feature_test.go`; modify `.env.example` (placeholders only).

**Interfaces:** Produces `Config.GoogleOAuthClientID, GoogleOAuthClientSecret, GoogleOAuthRedirectURL, GoogleTokenEncKey string`, `Config.GoogleSyncInterval time.Duration`, `Config.GoogleReviewsEnabled() bool`. Pattern: `RequestEmailEnabled` and its test file.

- [ ] **Step 1: Write failing tests:** all unset -> disabled, Validate ok; all four set and key decodes to 32 bytes -> enabled; some set -> Validate error naming the missing variable; key not 32 bytes -> error naming `GOOGLE_TOKEN_ENC_KEY`; `GOOGLE_SYNC_INTERVAL` below `15m` -> error; default `6h`.
- [ ] **Step 2: Run** `go test ./internal/config -run Google -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** fields, loading in `Load`, `GoogleReviewsEnabled`, Validate rules, startup WARN when off, and `google_reviews` entry on `/readyz` like `request_email`.
- [ ] **Step 4: Run** verify command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(config): google reviews settings and feature flag`.

### Task 5: Token encryption

**Files:** Create `pkg/secretbox/secretbox.go`, `pkg/secretbox/secretbox_test.go`.

**Interfaces:** Produces `secretbox.New(key []byte) (*Box, error)` (error unless len 32); `(*Box).Seal(plaintext string) (string, error)` (base64 of nonce+ciphertext, AES-256-GCM); `(*Box).Open(sealed string) (string, error)`.

- [ ] **Step 1: Write failing tests:** round trip; two Seals of the same text differ; flipped byte makes `Open` error; wrong key makes `Open` error; short key makes `New` error. Test key generated at run time.
- [ ] **Step 2: Run** `go test ./pkg/secretbox -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** with `crypto/aes` + `cipher.NewGCM`, random nonce from `crypto/rand`.
- [ ] **Step 4: Run** same command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(secretbox): AES-GCM sealing for stored tokens`.

### Task 6: Connection model and repositories

**Files:** Create `internal/models/google_connection.go`, `internal/repository/google_connection_repo.go`; modify `internal/repository/review_repo.go`, `internal/repository/indexes.go`; tests `internal/repository/google_connection_repo_test.go` (follow `site_page_repo_test.go` style).

**Interfaces:**
- Produces `models.GoogleConnection{ID, TenantID, AccountID, LocationID, PlaceID, RefreshTokenEnc string, ConnectedBy *ObjectID, ConnectedAt, LastSyncAt *time.Time, LastSyncOK bool, LastError string, LastSyncedCount int, NeedsReconnect bool}`; `GoogleConnectionRepo{ Get(ctx, tenantID) (*models.GoogleConnection, error); Upsert(ctx, c *models.GoogleConnection) error; SetStatus(ctx, tenantID, ok bool, errMsg string, count int, needsReconnect bool) error; Delete(ctx, tenantID) error; ListConnected(ctx) ([]*models.GoogleConnection, error) }`; `ReviewRepo.UpsertGoogle(ctx, tenantID, rev *models.Review) (inserted bool, err error)` (match `tenant_id` + `google_review_id`; `$set` Google fields, text, star, name, `google_update_time`, clears `google_removed`; `$setOnInsert` `created_at`, `source=google`; never touches `hidden`); `ReviewRepo.MarkGoogleRemoved(ctx, tenantID, keepIDs []string) (int64, error)` (sets `google_removed=true` for source google rows not in keepIDs); `ReviewRepo.FindWebsiteMatches(ctx, tenantID, name string, star int) ([]*models.Review, error)`; `ReviewRepo.LinkAlsoOnGoogle(ctx, tenantID, id ObjectID) error`. Unique index on `google_connections.tenant_id`.

- [ ] **Step 1: Write failing tests** against `tpl_test_run`: upsert twice gives one row and `inserted` false the second time; `hidden=true` survives a second upsert; `MarkGoogleRemoved` flags only absent Google rows and leaves manual rows; connection `Upsert`/`Get`/`Delete` scoped by tenant.
- [ ] **Step 2: Run** with `TEST_MONGO_URI` set. Expected: FAIL.
- [ ] **Step 3: Implement** repos and the index entry.
- [ ] **Step 4: Run** same plus verify command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(reviews): google connection and upsert repositories`.

### Task 7: Mapper and dedup (pure)

**Files:** Create `internal/service/google_review_mapper.go`, `internal/service/google_review_mapper_test.go`.

**Interfaces:**
- Consumes: `models.Review` (Task 1).
- Produces: `type GoogleReview struct{ Name, ReviewerName, ReviewerPhotoURL, StarRating, Comment string; CreateTime, UpdateTime time.Time }` (Google v4 field shapes); `MapGoogleReview(g GoogleReview) (*models.Review, error)` (stars `ONE..FIVE` -> 1..5, unknown -> error; `GoogleReviewID` = `g.Name`; reviewer name trimmed and capped 100 runes, empty -> `"Google user"`; comment capped 5000 runes, stored under key from `i18n` detection of script (Cyrillic->`mn`, Hangul->`ko`, else `en`); empty comment -> empty map; strips Google's `(Translated by Google)` prefix block is NOT done, kept verbatim); `MatchWebsiteReview(g *models.Review, candidates []*models.Review) *models.Review` (normalized name + star + text equal, case/space-insensitive).

- [ ] **Step 1: Write failing tests:** each star value; unknown star errors; empty comment gives empty text and still maps; Cyrillic text lands under `mn`; 6000-rune comment capped; name with `<script>` stored unchanged as text (escaping is a render concern, assert not truncated incorrectly); dedup matches ignoring case and extra spaces, does not match different star.
- [ ] **Step 2: Run** `go test ./internal/service -run "GoogleReview|MatchWebsite" -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** same. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(reviews): google review mapper and website dedup`.

### Task 8: Google HTTP client

**Files:** Create `internal/service/google_client.go`, `internal/service/google_client_test.go`.

**Interfaces:**
- Produces:
  ```go
  type GoogleClient interface {
      AuthURL(state string) string
      Exchange(ctx context.Context, code string) (refreshToken string, err error)
      AccessToken(ctx context.Context, refreshToken string) (string, error)   // ErrGoogleInvalidGrant on invalid_grant
      ListLocations(ctx context.Context, accessToken string) ([]GoogleLocation, error)
      ListReviews(ctx context.Context, accessToken, accountID, locationID, pageToken string) (reviews []GoogleReview, next string, err error)
  }
  type GoogleLocation struct{ AccountID, LocationID, Title, PlaceID string }
  var ErrGoogleInvalidGrant = errors.New("google: invalid_grant")
  func NewGoogleHTTPClient(clientID, secret, redirectURL string, hc *http.Client, baseURLs GoogleBaseURLs) GoogleClient
  ```
  `GoogleBaseURLs` overrides the four endpoints so tests point at `httptest`.

- [ ] **Step 1: Write failing tests** with `httptest.Server`: `Exchange` returns refresh token; `AccessToken` maps `invalid_grant` body to `ErrGoogleInvalidGrant` and other 4xx/5xx to a generic error that does not contain the response body; `ListReviews` follows `nextToken` and decodes fields; request carries `Authorization: Bearer` header; 10 s timeout respected (server sleeps -> error).
- [ ] **Step 2: Run** `go test ./internal/service -run GoogleClient -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** with `net/http`, `url.Values`, JSON decode, body size limit 1 MiB, no logging of bodies.
- [ ] **Step 4: Run** same. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(reviews): google oauth and reviews http client`.

### Task 9: Google review service

**Files:** Create `internal/service/google_review_service.go`, `internal/service/google_review_service_test.go`.

**Interfaces:**
- Consumes: `GoogleClient` (Task 8), `GoogleConnectionRepo`, `ReviewRepo` (Task 6), `secretbox.Box` (Task 5), mapper (Task 7).
- Produces:
  ```go
  type GoogleReviewService struct{ /* deps via NewGoogleReviewService(client, conns, reviews, box, log) */ }
  func (s *GoogleReviewService) AuthURL(tenantID, userID primitive.ObjectID) (string, error)             // signed state
  func (s *GoogleReviewService) Callback(ctx, tenantID, userID primitive.ObjectID, code, state string) ([]GoogleLocation, error)
  func (s *GoogleReviewService) SelectLocation(ctx, tenantID primitive.ObjectID, accountID, locationID string) error
  func (s *GoogleReviewService) Status(ctx, tenantID primitive.ObjectID) (*GoogleStatus, error)
  func (s *GoogleReviewService) SyncTenant(ctx, tenantID primitive.ObjectID) (SyncResult, error)
  func (s *GoogleReviewService) Disconnect(ctx, tenantID primitive.ObjectID) error
  func (s *GoogleReviewService) WriteReviewURL(ctx, tenantID primitive.ObjectID) (string, error)          // ErrNotConnected
  type SyncResult struct{ Imported, Updated, Linked, Removed int }
  ```
  State = HMAC-signed `tenantID|userID|expiry` using the enc key; invalid or expired state rejected.

- [ ] **Step 1: Write failing tests** with a stub `GoogleClient` and in-memory/test-DB repos: first sync imports N; second identical sync inserts 0 and updates 0; changed `UpdateTime` updates text; review absent from a complete fetch is marked removed; stub fails on page 2 -> error, zero removed, status `LastSyncOK=false`; `ErrGoogleInvalidGrant` -> `NeedsReconnect=true`; later `SyncTenant` returns without calling Google when `NeedsReconnect`; website match is linked (`also_on_google`) not inserted; tampered or expired state rejected; stored refresh token is not plaintext; `LastError` never contains the token.
- [ ] **Step 2: Run** `go test ./internal/service -run GoogleReviewService -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Sync order: load connection, decrypt, get access token, page through all reviews collecting into memory, only after the full fetch: map + upsert each, then `MarkGoogleRemoved` with the fetched IDs, then `SetStatus`. Per-sync timeout 2 min.
- [ ] **Step 4: Run** same plus verify command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(reviews): google review service with sync`.

### Task 10: Sync worker and wiring

**Files:** Create `internal/service/google_sync_worker.go`, `internal/service/google_sync_worker_test.go`; modify `internal/bootstrap/wiring.go`, `internal/bootstrap/bootstrap.go` (start and stop beside the mail worker), `internal/bootstrap/wiring_test.go`.

**Interfaces:** Produces `NewGoogleSyncWorker(svc googleSyncer, conns connectionLister, interval time.Duration, log *zap.Logger) *GoogleSyncWorker` with `Run(ctx context.Context)`; interface `googleSyncer{ SyncTenant(ctx, primitive.ObjectID) (SyncResult, error) }`. Pattern: `mail_worker.go`, `startMailWorker`/`stopMailWorker`. Nil-pointer-in-interface trap: compare the concrete pointer as bootstrap.go:240 does.

- [ ] **Step 1: Write failing tests:** worker syncs every connected tenant each tick (fake clock or short interval); one tenant erroring does not stop others; tenant needing reconnect is skipped; `Run` returns promptly on context cancel; not started when feature off.
- [ ] **Step 2: Run** `go test ./internal/service ./internal/bootstrap -run "GoogleSync|Wiring" -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** worker (jittered first run, bounded concurrency 3, per-tenant timeout) and wire it only when `cfg.GoogleReviewsEnabled()`.
- [ ] **Step 4: Run** verify command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(reviews): background google sync worker`.

### Task 11: API routes

**Files:** Create `internal/api/tenant/private/google_reviews.go` and test; modify `internal/api/tenant/private/private.go:124`, `internal/api/tenant/public/public.go:153`, `internal/api/tenant/public/storefront.go`, `internal/api/router.go`, `internal/api/docs/docs/openapi.json`; add `test/api/google_reviews_test.go`.

**Interfaces:** Routes per spec: admin `GET /admin/integrations/google`, `GET .../auth-url`, `POST .../callback`, `PUT .../location`, `POST .../sync` (rate limited), `DELETE .../google`, `PATCH /admin/reviews/:id/hidden` body `{"hidden": bool}`; public `GET /reviews/google-link` -> `{ "write_review_url": string }` or 404. When the feature is off, admin integration routes and the public link answer 404.

- [ ] **Step 1: Write failing API tests:** unauthenticated and non-admin calls rejected (extend `auth_matrix_test.go` entries); `PATCH hidden` hides a review and public list then omits it; public link 404 when not connected, 200 with the exact `search.google.com/local/writereview?placeid=` URL when connected (use a seeded connection); callback with bad state returns generic error; cross-tenant review id returns 404.
- [ ] **Step 2: Run** `go test ./test/api -run "Google|Hidden|AuthMatrix" -count=1` with `TEST_MONGO_URI`. Expected: FAIL.
- [ ] **Step 3: Implement** handlers, route registration behind existing auth/role/subscription middleware, openapi entries.
- [ ] **Step 4: Run** the same plus verify command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat(api): google reviews admin and public routes`.

---

## PHASE C — UI

### Task 12: Admin Google settings card and hide toggle

**Files (admin repo):** Create `src/lib/data/google-reviews.ts`, `src/components/admin/GoogleReviewsCard.tsx`, `src/app/(dashboard)/settings/google-actions.ts`, an OAuth return route `src/app/(dashboard)/settings/google/callback/page.tsx`; modify `src/app/(dashboard)/settings/page.tsx`, `src/app/(dashboard)/reviews/page.tsx`, `src/app/(dashboard)/reviews/actions.ts`.

**Interfaces:** Consumes the Task 11 routes. Produces server actions `connectGoogle()`, `completeGoogleCallback(code, state)`, `selectGoogleLocation(accountId, locationId)`, `syncGoogleNow()`, `disconnectGoogle()`, `setReviewHidden(id, hidden)`.

- [ ] **Step 1: Implement** card states: not configured (404 from API -> hidden card), disconnected (Connect button), choose location, connected (location, last sync, error banner with Reconnect when `needs_reconnect`, Sync now, Disconnect with confirm). Hide/show toggle on the reviews list for any review; Google reviews show reviewer photo.
- [ ] **Step 2: Verify:** `npm run lint && npx tsc --noEmit`. Browser check owed against a local service with a stubbed or real Google connection.
- [ ] **Step 3: Commit:** `feat(admin): google reviews settings and hide toggle`.

### Task 13: Storefront write-on-Google flow

**Files (storefront repo):** Create `src/app/api/reviews/google-link/route.ts`, `src/components/ui/WriteGoogleReviewButton.tsx`; modify `src/components/forms/ReviewForm.tsx` (success state, line ~53), `src/app/[locale]/reviews/page.tsx`, `src/app/[locale]/page.tsx`, `src/components/layout/Footer.tsx`, `src/types/i18n.ts`, `src/locales/` (en, mn, ko).

**Interfaces:** Consumes public `GET /reviews/google-link`. Produces `<WriteGoogleReviewButton url label />`; keys `reviews.write_google`, `reviews_form.google_step_heading`, `reviews_form.google_step_hint`, `reviews_form.google_copy_open`.

- [ ] **Step 1: Implement** the proxy route (API key stays server-side, 404 passes through, short cache); button shown only when the link exists; in `ReviewForm` success state, when a link exists, show the "Post it on Google too" step: button copies the review text via `navigator.clipboard.writeText` (ignore failure silently) then opens the URL with `window.open(url, '_blank', 'noopener,noreferrer')`.
- [ ] **Step 2: Verify:** `npm run lint && npx tsc --noEmit`. Browser check owed: submit a review, see the step, copy and open work; with Google off, no button and no step.
- [ ] **Step 3: Commit:** `feat(storefront): write a review on Google`.

### Task 14: Docs

**Files:** Modify `handover.md` (service) with a short "Google reviews" section: env vars, Google Cloud setup (consent screen, Business Profile API enabled and approved, redirect URL), Render env checklist, what is verified and what is not.

- [ ] **Step 1: Write** the section; no secret values.
- [ ] **Step 2: Commit** `docs: google reviews setup and handover`.

---

## Self-review notes

- Spec coverage: badge (T1-3), submit flow + dedup (T7, 9, 13), model (T1, 6), sync/worker (T8-10), API (T11), admin UI (T12), config (T4), tests per task, risks in T14.
- Verification owed after all tasks: live OAuth consent and sync against the agency's real profile once Google API access is approved; browser checks on all three UIs.
