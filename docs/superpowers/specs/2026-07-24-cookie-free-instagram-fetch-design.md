# Cookie-free Instagram fetch — replacing Apify

**Date:** 2026-07-24
**Status:** IMPLEMENTED 2026-07-24 (`IG_FETCHER=free` is the default). `posts.txt`
one-offs still use Apify — see Task 7 of the plan.

## Why

Real Apify spend, pulled from their API on 2026-07-24:

| | per refresh |
|---|---|
| `posts` pass (15 handles × 12 posts) | **$0.38** |
| `details` pass (bio) | $0.04 |
| `posts.txt` single posts | $0.003 |

At `REFRESH_INTERVAL_HOURS=12` that is ~$0.84/day ≈ **$25/mo**. The prior cycle
burned $4.62 and hit the $5 free credit; the account is now on a $29/mo plan.

`docs/access-options.md` estimated ~$6/mo, but assumed 7 handles polled 1×/day.
We run 15 handles 2×/day. The estimate was not wrong so much as outgrown.

## The finding

A **logged-out, cookie-free** request from the Pi returns everything the pipeline
needs:

```
GET https://www.instagram.com/api/v1/feed/user/<username>/username/?count=12
    x-ig-app-id: 936619743392459
```

Validated 2026-07-24 against **all 15 handles in `handles.txt`: 15/15 HTTP 200**,
at 18s spacing, no account, no cookie, no proxy.

Per-item fields: `code` (shortcode), `taken_at`, `media_type`, `caption.text`,
`location.name`, `carousel_media[]`, `image_versions2.candidates[].url`, plus
`user.pk` and `next_max_id`/`more_available` for pagination.

Compared to what we pay Apify for:

| Field | Apify (2 passes) | `web_profile_info` | **feed endpoint** |
|---|---|---|---|
| Caption + timestamp + shortcode | yes | yes | yes |
| Carousel slides (for `vision.go`) | yes | yes | yes |
| `location.name` | yes | **no** | yes |
| Profile bio / `external_url` | yes | yes | **no** |
| Business accounts | yes | **no (400)** | yes |
| Cost | ~$25/mo | $0 | $0 |

`astorialive` — the high-yield curator — returned 10/12 posts with carousels and
location on all 12.

### Why not `web_profile_info`

The obvious endpoint (`/api/v1/users/web_profile_info/?username=X`) returns bio +
posts + carousels, but **deterministically 400s on Instagram Business accounts**:

```json
{"message":"Asset asset://laser.provider/ig_business_category_subvertical has been
deleted. You cannot use this schema","status":"fail"}
```

6 of our 15 handles hit this, including `astorialive`, `thebonniebar`,
`astoriahorrorclub`. It is a **Meta server-side response-serializer regression**,
onset ~2026-07-18, still open. Ruled out empirically and corroborated by upstream
reports: alternate `x-ig-app-id` values, omitting the header, `i.instagram.com`,
and a **valid logged-in session** all fail identically. It is upstream of header
parsing — the only fix is a different endpoint.

Corroborating sources: [OpenCLI #2147](https://github.com/jackwener/OpenCLI/issues/2147)
(same-session loop showing per-account determinism), [instantgram fixture](https://github.com/saschaheim/instantgram/blob/master/tests/fixtures/web-profile-info-error.json)
(byte-identical body), [SurfSense scraper](https://github.com/MODSetter/SurfSense/blob/main/surfsense_backend/scripts/e2e_instagram_scraper.py)
(“web_profile_info intermittently 400s for business/creator accounts”).

### Why not RSS-Bridge

Evaluated and rejected:

- Its cookie-free path is **dead** — the hardcoded legacy GraphQL
  `query_hash=58b6785b…` now returns `{"message":"invalid request","summary":"Incorrect Query"}`.
  Only its session-cookie path remains, i.e. a burner account.
- It **cannot return the profile bio at all** — and our single proven extraction
  win (`@astoriachess`'s recurring Wednesday chess night) came from the bio.
- Hardcoded `query_hash` constants are exactly the value that rotates every 2–4
  weeks; a break means waiting on an upstream PHP PR.
- RSS output is lossy (no `location`), and it is a PHP daemon to operate for one
  consumer.

Its only real appeal was being free — but the free comes from self-hosting, not
from RSS-Bridge, and ~200 lines of Go does it better.

## Design

**1. `fetch.go` replaces `apify.go` behind the existing seam.**
`fetchProfiles([]handle) → []*Profile` is unchanged, so `llm.go`, `vision.go`,
`cache.go`, and the API are untouched. Keep `apify.go` in-tree behind
`IG_FETCHER=free|apify` (default `apify`) as a one-line rollback.

**2. Posts — the workhorse.** Feed endpoint per handle, **sequential**, ~20s
jitter. Go stdlib `net/http` is sufficient (verified: clean 200) — no uTLS or
`curl_cffi` fingerprint spoofing, no new dependency.

Send the guest header set: a self-minted random 32-char `csrftoken` as **both**
the `csrftoken` cookie and the `x-csrftoken` header, plus `x-asbd-id: 129477`,
`x-ig-www-claim: 0`, `x-requested-with: XMLHttpRequest`, `accept-language`,
`sec-fetch-*`, and `Referer: https://www.instagram.com/<username>/`. This is a
*guest* token — no account involved. Every maintained anonymous scraper mints
one; omitting it is what makes throttling aggressive.

**3. Bio — rare and cached hard.** Fetch via `web_profile_info` **at most once per
handle per week**, tolerate failure completely, and retain the last known bio in
`cache.json` indefinitely. Bios change monthly at best, so a weekly best-effort
poll preserves the `astoriachess` win while minimising exposure to the fragile
endpoint. Business accounts never get a bio; accepted, because venues and
curators announce in captions and flyers rather than bios.

`/api/v1/users/<pk>/info/` was tested as a bio fallback — logged-out it returns a
stripped object (pk, username, profile pic only), **even with a guest csrftoken**.
Not viable.

**4. `posts.txt` single posts stay on Apify.** The feed endpoint is profile-keyed
and an `instagram.com/p/<shortcode>/` URL carries no owner, so there is no free
path without a shortcode lookup. At **$0.003/refresh ≈ $0.09/mo** it sits well
inside the free credit, keeps the feature, and keeps the fallback warm.

**5. Throttling is the operational constraint, not blocking.** Bursts return
`{"require_login":true,"message":"Please wait a few minutes…"}` and recover on
their own. Observed: `web_profile_info` throttles readily; the **feed endpoint
kept serving 15/15 during an active throttle**. The existing defensive cache
already treats a 0-post profile as a miss and keeps the last good scan, which is
the correct response — stale events, never an empty calendar.

## Risk

This endpoint is **undocumented and unsanctioned**. The regression that forced
this design appeared six days before it was written, which fairly illustrates how
fast the surface moves. The `IG_FETCHER` flag plus the defensive cache are what
keep a breakage boring.

## Decision (2026-07-24)

**Built.** `IG_FETCHER=free` (fetch.go, the logged-out mobile-web feed endpoint)
is now the default fetcher; `IG_FETCHER=apify` remains available as a fallback,
and `posts.txt` one-offs still use Apify (see Task 7 of the plan).

If cost pressure arrives before then, the zero-code levers on Apify are, in order
of effect: `REFRESH_INTERVAL_HOURS` 12 → 24 (halves spend), `POSTS_PER_HANDLE`
12 → 4-6, and running the `details` (bio) pass weekly rather than every refresh.
Together they bring ~$25/mo back under the $5 free credit at some cost in
coverage headroom.
