# ig-parser

A generic Go service that turns **a list of Instagram handles** into an **events
API**, in the same JSON shape as `meetup-api` (the Astoria Tech Meetup events
API). You point it at the accounts that only publish events on Instagram; it
fetches their posts, LLM-extracts structured events, and serves them so the
[astoria-directory](https://github.com/astoria-tech/astoria-directory) calendar
can pull them like any other feed.

`README.md` is the setup guide for someone running their own copy. This file is
the working notes: architecture, every setting, and what Instagram closed and
when. "The Pi" below is the home server the original install runs on, and the
handle list and examples are Astoria's.

## Status — LIVE, feeding the calendar (review gate still unbuilt)

Full pipeline runs: **fetch (cookie-free, default) → LLM extract → serve.** Both
halves are solved:

1. **Access** — `cmd/server/fetch.go` + `page.go`: cookie-free by default
   (`IG_FETCHER=free`), reading the JSON Instagram embeds in its **HTML pages**
   (profile page → latest 12 posts + bio; post page → timestamp/location/carousel
   slides) when the request looks like a browser navigation. The logged-out JSON
   endpoints it used before died 2026-09-03. `cmd/server/apify.go` is the paid
   fallback (`IG_FETCHER=apify`) and still handles `posts.txt` one-offs regardless
   of `IG_FETCHER`. →
   `docs/superpowers/specs/2026-07-24-cookie-free-instagram-fetch-design.md`,
   `docs/access-options.md`.
2. **Extraction** — `cmd/server/llm.go`: `extractEvents` shells to the local
   `claude` CLI headless (`claude -p`, prompt on stdin) — one call per handle over
   bio + posts → JSON events → mapped onto our `Event`. → `docs/llm-parsing.md`.

`/api/events` now returns real extracted events (first eval @astoriachess: abstained
on 11/12 posts, pulled the recurring Wed chess meetup from the bio at the right next
date). It has fed astoria-directory's `ig-events` source since 2026-07-20, about
30 handles. The Phase-1 confidence/review gate was never built; the calendar's
dedupe and curate passes are what catch a bad extraction today.

> **The `claude` CLI is metered.** Headless programmatic use draws from the
> subscription's separate monthly programmatic-credit pool (API rates), NOT
> interactive Claude Code — trivial at this volume, shared with astoria-directory's
> discover.py. Point `runClaude` at an `ANTHROPIC_API_KEY` client to leave the
> subscription entirely.
>
> **⚠ NEITHER CLAUDE CALL CARRIES THE CLAUDE CODE HARNESS (2026-09-21).** A bare
> `claude -p` run from this WorkingDirectory used to inherit the whole thing — this
> CLAUDE.md, the fleet and machine CLAUDE.md above it, the memory files, the skill
> listing, hooks, MCP servers and every tool schema — to turn a dozen captions into
> a JSON array. `leanClaudeArgs` (llm.go) strips it; **`--setting-sources ""` is the
> load-bearing flag** (settings files are what pull in the CLAUDE.md/memory stack,
> not the system prompt). Measured on CLI 2.1.274:
>
> | call | before | after |
> |---|---|---|
> | text pass (@astoriachess) | 39,797 tok / $0.329 | **2,677 tok / $0.020** |
> | vision pass (@astorialive, 4 slides) | 83,196 tok / $0.380 | **10,703 tok / $0.047** |
>
> **⚠ The vision pass may NOT take `--tools ""`** — Read is how the CLI opens the
> slides. It takes `--tools Read` (the same one tool, the other schemas dropped),
> which is where most of its saving comes from (46K → 15K). **⚠ `--bare` looks like
> the flag for this and is not**: it forces `ANTHROPIC_API_KEY`/apiKeyHelper auth
> and this Pi's CLI is on OAuth, so the job would stop authenticating at all.
>
> **`CLAUDE_MODEL=sonnet` is set by the systemd unit** (not `.env` — it isn't a
> secret). Unset, the CLI falls back to the subscription default (Opus), which this
> job ran on for months without anyone choosing it. Extraction output was compared
> at both models on 7 real handles and the 4-slide vision roundup: the same events,
> same dates, same venues. The one difference Sonnet showed was declining to emit
> events dated BEFORE the newest post — which is what this prompt asks for, and
> what `eventFromLLM`'s past-window floor mostly drops anyway.

## Architecture (mirrors meetup-api)

- **Go**, standard-library `net/http`, no deps yet (a scraper/LLM client will add
  some). Single static binary, native systemd service on the Pi — **not** Docker/k8s.
- `cmd/server/`:
  - `main.go` — config, in-memory `Cache` (RWMutex), interval refresh loop, routes.
  - `types.go` — `Event` (meetup-api-shaped + `Source` handle + `Confidence`), `Location`.
  - `fetch.go` — `fetchProfiles`'s dispatcher, and the **default** cookie-free access
    path (`IG_FETCHER=free`): one profile-page fetch per handle (sequential, paced,
    jittered, throttle backoff — `IG_FETCH_*` env below) yields the latest ~12 posts
    (code, caption, cover, media type) AND the bio; each post NOT already in the last
    good scan then costs one post-page fetch for its `taken_at`, location and carousel
    slides (`fillPostDetails`), known posts reuse those from `cache.json`. If a post
    page fails, the post still ships with a pk-derived timestamp (minutes off) and
    its cover only. →
    `docs/superpowers/specs/2026-07-24-cookie-free-instagram-fetch-design.md`.
  - `page.go` — the HTML side of that: `getPage` (browser-NAVIGATION headers —
    `Accept: text/html` + `Sec-Fetch-*`; with a bare UA Instagram serves a 200 shell
    with the data stripped, bisected 2026-09-09), `parseProfilePage` /
    `parsePostPage` (walk the `<script type="application/json">` blobs for
    `polaris_ordered_timeline_connection`, `xig_user_by_username`,
    `xig_polaris_media`), `pkTimestamp` (media id → mint time). Fixtures in
    `testdata/*.html` are live captures, with the commenters' names, ids and
    words replaced. Scrub the same way before committing a new capture.
  - `apify.go` — the **fallback** access path (`IG_FETCHER=apify`): one Apify
    Instagram Scraper run for all handles → profile (bio/link) + recent posts.
    **Two passes** (both batch all handles in one run each): `details` → profile
    bio/link; `posts` → posts WITH carousel slide images + `locationName` (the
    `details` pass omits images). Posts come from the `posts` pass;
    `details.latestPosts` is a fallback. Still used for `posts.txt` one-offs
    regardless of `IG_FETCHER` (see `posts.go` below).
  - `llm.go` — **`extractEvents(*Profile) -> []Event`**: orchestrates two extraction
    passes and merges them (`mergePasses`). `textExtractEvents` = one `claude` call per
    handle over bio+captions. `eventFromLLM` is the shared model-item→Event builder
    (past-window floor, URL/photo/venue recovery), reused by both passes; it also stamps
    each Event with an unexported `srcPost` (the post shortcode) for the merge.
    **`mergePasses`: the vision/flyer pass supersedes the text/caption pass per post** —
    for any post the OCR produced events from, the caption events for that same post are
    dropped (the flyer is authoritative and the model saw the caption as context too),
    so a single-image flyer no longer yields both a date-only caption copy and the
    richer timed flyer copy. `dedupeEvents` then clears residual within-pass dups.
  - `vision.go` — **the OCR pass**: flyer-first accounts put the day/time/venue in the
    post's IMAGE, not the caption — both multi-image roundups (Astoria Live) AND
    **single-image flyers** (a book club / concert graphic). It downloads the slide(s)
    and has the `claude` CLI read them (its Read tool is vision-capable), same output
    schema. **Default `OCR_IMAGES=all`** OCRs any recent post with an image, single
    flyers included (was `sidecar` = carousels-only, which silently dropped every
    single-image flyer's on-image time/location — the bug that surfaced 2026-07-27).
    Cached per post (only new posts pay). Bounded by `OCR_*` env (mode/posts/slides/age;
    `OCR_MAX_AGE_DAYS` default 60 so advance announcements — posted weeks ahead — are
    still OCR'd, since the past-window floor drops anything genuinely stale anyway).
  - `posts.go` — **single-post support**: `loadPosts` (reads `posts.txt`),
    `fetchPosts` (one Apify run over post URLs via `directUrls`, resultsType
    "posts" so carousel images come through, then keeps only the requested
    shortcodes). `refreshPosts` (in `main.go`) wraps each fetched post in a
    synthetic one-post `Profile{Username: ownerUsername}` and runs the SAME
    `extractEvents`, storing results in the served cache under a `post:<shortcode>`
    key. See "Single posts" below.
  - `cache.go` — **persistent cache** (`cache.json`, gitignored): (1) LLM-extraction
    cache keyed by a hash of the prompt (bio+captions+timestamps) so a handle with no
    new posts is a HIT → **zero `claude` calls**; (2) served-state persistence so a
    restart serves the last scan immediately and **skips the immediate refresh** when
    the cache is still fresh (< interval) and the handle set is unchanged. Adding a
    handle changes the set → forces a refresh so the new account gets scanned now.
    Events are re-mapped from cache each refresh so the short-lived IG photo URLs
    stay fresh even on a hit. `pruneExtract` drops entries no current post uses.
- **Defensive cache** (like meetup-api): a handle that errors on refresh keeps its
  previously-cached events rather than dropping to empty on a transient failure.

> **Why cache:** the fetch is one sweep/refresh regardless (you must re-fetch to
> see new posts), but the LLM extraction is the metered cost — captions don't change
> between refreshes, so caching by prompt-hash means we only pay `claude` for
> genuinely-new/changed content, and restarts/redeploys cost nothing.

## API

Mirrors meetup-api's split (upcoming vs recent-past), so a consumer treats both alike.

- `GET /` — plaintext usage.
- `GET /health` — `{status, profiles, upcoming, past, handles, lastUpdated}`.
- `GET /api/upcoming` — events **today-onward, including same-day** (compared by date,
  not time — a 9am event still shows at 5pm), sorted by `dateTime`.
- `GET /api/past` — recent past events, the trailing **`pastWindowDays` (14)** before
  today. `mapEvents` keeps events from that floor onward, so this window always has data.
- `GET /api/events` — back-compat alias for `/api/upcoming`.
- `GET /api/raw` — raw fetched profiles + posts (what the LLM read).
- `POST /refresh` — start a scan now (async; no auth, the service is loopback-only).
- All JSON, `Cache-Control: public, max-age=600`.

**Robustness:** a fetch that returns a profile *shell with 0 posts* (a transient
scrape hiccup, either fetcher) is treated as a miss — refresh falls back to the
last good scan rather than overwriting good events with nothing.

`Event` JSON (matches meetup-api so a consumer treats both the same):
```
{ id, title, description?, dateTime, endTime?, location?{name,address,city,state},
  eventUrl?, source, photoUrl?, confidence? }
```

## Single posts (`posts.txt`)

For a one-off event posted by an account we **don't** track as a full handle — a
venue that rarely posts, or a "suggest a source" submission that was a single post
rather than a profile — list the post URL in `posts.txt` (one per line). Each
refresh fetches those posts by URL (same Apify actor, `resultsType: "posts"`),
runs them through the **same** `extractEvents` (caption + vision OCR), and serves
the events from the cache under a `post:<shortcode>` key — so `/api/upcoming`
includes them with no consumer change, attributed to the event's **host venue**
(and `Source: @ownerUsername`, `eventUrl` = the post) exactly like handle events.

- **Dedup vs handles:** a post whose owner we already scan as a handle (same
  shortcode present in that handle's scan) is **skipped** — no double-listing.
- **Promote to a handle:** the fetch reveals the post's `ownerUsername` (logged +
  in the event `Source`). If an account keeps posting events, add it to
  `handles.txt` and drop the one-off from `posts.txt`.
- **Defensive:** a requested post the run doesn't return keeps its last good scan;
  a posts-fetch error falls back to cached post events (never wipes handle events).
- **Forcing a scan:** adding a handle **or** a post changes the persisted set, so a
  restart triggers an immediate refresh (not just on the 12h tick).
- **Self-pruning:** a post's events age out of `/api/upcoming` naturally once past;
  the `posts.txt` line is cheap to leave (the extraction is cached), or remove it.

## Config (env)

- `PORT` (default `3001`).
- `IG_HANDLES` — comma-separated handles, **or** `HANDLES_FILE` (default
  `handles.txt`, one per line, `@`/`#` ok). Seeded with the known Astoria IG-only
  accounts; long term this should be generated from astoria-directory's
  `sources.json` (`platform: instagram` communities) instead of hand-maintained.
- `POSTS_FILE` (default `posts.txt`) — individual IG **post** URLs to turn into
  one-off events (see "Single posts" below). One URL per line, `#` comments ok.
- `REFRESH_INTERVAL_HOURS` (default `6`).
- `CACHE_FILE` (default `cache.json`) — persistent scan + extraction cache.
- `CLAUDE_MODEL` — model for the extraction CLI (both the text and vision passes).
  **Set to `sonnet` by the systemd unit**; unset it falls back to the subscription
  default (Opus), which costs ~3x for measurably identical extraction.
- `POSTS_PER_HANDLE` (default `12`) — posts fetched per handle, either fetcher
  (Apify's `resultsLimit` when `IG_FETCHER=apify`; the free fetcher's cost lever
  is `IG_FETCH_DELAY_SECONDS` instead, since the fetch itself is free).
- `IG_FETCHER` (default `free`) — `free` (cookie-free, fetch.go) | `apify` (paid fallback).
- `IG_FETCH_DELAY_SECONDS` (default `60`) — pause between handles. Deliberately 3×
  the observed throttle floor: the sweep runs 1-2×/day, so slow is free. Don't tune down.
- `IG_FETCH_POST_DELAY_SECONDS` (default `15`) — pause before each post-page fetch
  (only posts not already in the last good scan pay one; a cold cache pays 12/handle).
- `IG_FETCH_COOLDOWN_SECONDS` (default `300`) — first pause after a throttle; doubles per retry.
- `IG_FETCH_MAX_THROTTLE_RETRIES` (default `3`) — cool-down attempts before giving up on a handle.
- `IG_FETCH_MAX_SWEEP_MINUTES` (default `90`) — hard bound on one sweep.
- **Vision/OCR:** `OCR_IMAGES` = `all` (**default**; any recent post with an image,
  single-image flyers included) | `sidecar` (carousels only — legacy narrow mode) |
  `off`; `OCR_MAX_POSTS` (default `5`, recent-first — the real per-handle cost cap),
  `OCR_MAX_SLIDES` (default `12`), `OCR_MAX_AGE_DAYS` (default `60` — a lead-time
  ceiling for advance-announced events, not a roundup horizon).
- Secrets (scraping-API key, kuma push URLs) → a gitignored `.env`, loaded by the
  systemd unit via `EnvironmentFile=-.env`. Non-secret service config (including
  `CLAUDE_MODEL`) goes in the unit's own `Environment=` lines. ⚠ The
  `EnvironmentFile` is read AFTER them, so a key in `.env` wins.

## Plan / phases

**Scope: posts + profile (bio, link, captions) AND post-image OCR (vision.go).**
Flyer-first curators (Astoria Live) put events in the carousel graphics, so the OCR
pass is essential for them — proven pulling a full weekend roundup off a "TOP PICKS"
flyer. **Stories remain out of scope** (ephemeral, not in the cheap post-scrapers).

**Access: cookie-free, $0 — via page-embedded JSON since 2026-09-09.** The
original path (2026-07-24) hit the logged-out feed endpoint
`/api/v1/feed/user/<handle>/username/`; on 2026-09-03 Instagram closed that and
`web_profile_info` to logged-out clients — they answer
`401 {"require_login":true,"message":"Please wait a few minutes…"}` to EVERYONE,
even a real Chromium session with all its cookies (verified over DevTools; not
IP-, TLS- or UA-keyed, so don't waste time on impersonation). What still works:
a browser-style page load. `page.go` fetches the profile HTML with navigation
headers and reads the blobs the page embeds — latest 12 posts + bio — then
one post page per NEW post for timestamp/location/slides. No account, cookie
jar, proxy, or headless browser; Go's stdlib client is fine. Sequential with
60s pacing between handles and 15s before each post page; bursts get throttled.
Bios come free with the profile page (Business accounts included — the old
serializer bug was endpoint-specific) and persist in `cache.json`.
`IG_FETCHER=apify` switches back to the paid path (Peter does NOT want that
flipped on for cost); the last all-Apify commit is on branch `apify-fetcher` in the private pre-release archive, not in this repo. **`posts.txt` one-offs still use Apify**
(~$0.09/mo) because the feed endpoint is profile-keyed — see docs/superpowers/plans/
2026-07-24-cookie-free-instagram-fetch.md Task 7 for the remaining path to $0.

- **Phase 0 — posts + profile + extraction. DONE (build/eval).** Access = cookie-free
  `fetch.go` (default) with `apify.go` as a fallback, extraction = local `claude` CLI
  (llm.go): fetch profile (bio/links) + recent posts → LLM caption→Event → drop
  dateless/past → attach `source` + `confidence`. Proven on @astoriachess; widen the
  eval before Phase 1.
- **Phase 1 — trust.** Confidence gating + a review queue so a wrong LLM date/venue
  never auto-publishes to the public calendar.
- *(Later / maybe)* stories — revisit only if posts + profile prove insufficient.

## Deploy

Native systemd binary on the Pi at **`127.0.0.1:3001`** (native service, not Docker).
**Loopback-only by decision (2026-07-19)** — the calendar job that consumes it runs
on the *same Pi*, so it hits ig-parser over loopback; nothing is exposed to the
internet. **Not** fronted by http-routing. (A public `ig-parser.astoria.app` host —
Caddy site block + cloudflared ingress + DNS route, meetup-api pattern — is trivial
to add later if anything off-Pi ever needs it, but there's no reason to yet.)

The unit sets `HOME=/home/peter` and deliberately omits `ProtectHome`/`ProtectSystem`
— those make `~/.claude` read-only and break the `claude` CLI the extractor shells
to (same reason astoria-directory's discover unit skips fs hardening).

```bash
make run        # local (uses handles.txt)
make build      # static binary
make install    # + systemd unit (sudo)
make restart    # rebuild + restart after a code change
```

## How astoria-directory consumes it

Its `ig-events` fetcher (`src/scrapers/igevents.py` there) GETs
`http://127.0.0.1:3001/api/upcoming` on each refresh and maps every item into the
calendar's event shape, attributed to the host venue rather than the handle. The
calendar then geocodes and dedupes; `curators`, `exclude` and `exclude_cities` on
that source are documented in its `docs/sources.md`. If this service is down, that
one source reports an error and the rest of the calendar's refresh carries on.

The contract is the `Event` JSON above. Renaming or dropping `title`, `dateTime`,
`endTime`, `location{name,address,city}`, `eventUrl`, `source` or `confidence`
breaks the calendar; check `igevents.py` and its tests before changing them.

The handle list is the bridge in the other direction: an Instagram-only community
in the calendar's `sources.json` gets a `manual` fetch with a reason naming its
handle, and the handle goes in `handles.txt` here. The two lists are kept in step
by hand.

These events are LLM-extracted and reach the public calendar with no review gate
(Phase 1 above). That is a known gap, not a decision that it is not needed.
