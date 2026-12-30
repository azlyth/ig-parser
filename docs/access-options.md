# Access options — how to read Instagram

> **This is the original research note (2026-07-19), kept as a record.** It
> recommended a paid scraping API, and the project ran on Apify for its first
> week. It has not used one since: ig-parser now reads Instagram's public pages
> directly, and the Apify code was removed on 2026-12-30. What it does today is
> in `README.md` and `CLAUDE.md`. Prices below are from mid-2026.

**The go/no-go decision.** Instagram has no clean public read API for *other
people's* accounts, and fights scraping. This doc compares the ways to get a
handle's recent posts (and later, stories), and is where we record findings +
real pricing as we research (task 2). Fill the tables in as we go.

## The four approaches

### 1. Official Instagram Graph API — ❌ doesn't fit
- Reads only accounts **you manage**, plus posts that **@mention/tag** you.
- Stories: your own account only.
- ⇒ Cannot read the neighborhood's public accounts. Rule out (unless we ask each
  org to add us as a collaborator — not scalable).

### 2. Logged-in session scraping (self-hosted)
- A burner IG account + a library (`instaloader`, `instagrapi`, …) hitting the
  mobile/private endpoints to pull public profiles' recent posts + stories.
- **Pros:** ~free (no per-request cost), full access incl. stories.
- **Cons:** ToS-violating; heavy rate limits; endpoints change; burner accounts get
  **shadowbanned/disabled** periodically; needs proxy rotation to be durable.
- Open Qs: how long does a burner survive at our volume? proxy cost? maintenance
  burden when IG changes things?

### 3. Paid third-party scraping API — likely the pragmatic path
- Services expose "give me @handle's recent posts/stories". They absorb the
  blocking/rotation. **Reliable, ongoing per-request cost.**
- Candidates, priced (researched 2026-07-19):

  | Provider | Posts | Stories | Pricing (posts) | Notes |
  |---|---|---|---|---|
  | **Apify** — official IG Scraper | ✅ public only | ❌ (this actor) | **$1.50 / 1k results**; $5/mo free ≈ 3.3k | managed cloud, raw data; the sane default |
  | Apify — "API Scraper" actor | ✅ | ? | $0.005/query + $0.0005/post | event-based; cheaper at very low volume |
  | Apify — `sones` lowcost actor | ✅ | ❌ | **$0.30 / 1k** | HTTP-only (no browser), cheapest Apify path |
  | **SocialCrawl** | ✅ public | ? | **~£0.17–0.50 / 1k** (80–90 credits/1k) | unified schema across 44 platforms + computed fields |
  | Bright Data | ✅ logged-out | ? | not published (per-record/GB) | enterprise; legal precedent *Meta v. Bright Data* (Jan 2024) favored scrapers |
  | Instaloader (self-host, = option 2) | ✅ | ✅ (w/ login) | free + proxy cost | high maintenance — see reliability note |
  | Official Graph API (= option 1) | ❌ others | ❌ others | n/a | owner-only, 200/hr, app review — doesn't fit |

- **Self-hosting is harder than it looks (2024–25 defenses, per SocialCrawl):**
  datacenter IPs blocked on first request; `requests`/`httpx` blocked by TLS
  fingerprinting (need `curl_cffi`); the internal GraphQL `doc_id` **rotates every
  2–4 weeks**; behavioral ML flags unnatural timing. So option 2 needs residential
  proxies + constant upkeep — real cost even though the library is "free."

- **Stories** aren't covered by any of the post-scrapers above (ephemeral, need
  ~hourly polling). That's a **separate, harder** research question → phase 1.

### 4. Human-in-the-loop — fallback / bootstrap
- The suggest-a-source form (or a DM/Slack) lets people forward a post/screenshot;
  the LLM extracts the event. No scraping, no ToS issue, but manual.
- Good to seed the extraction quality work (task 3) with real captions **now**,
  independent of the access decision.

## Volume / cost worksheet (filled 2026-07-19)

- Handles: **7** seed (`handles.txt`) → plan for ~15–30.
- Posts: poll **~2×/day**, ~10 recent posts/handle → ~140 posts/day → **~4k/month**
  (at 30 handles, ~18k/month).
- Cost at 7 handles / ~4k posts/mo:
  - Apify official ($1.50/1k) → **≈ $6/mo** (1×/day ≈ 2k ⇒ within the $5 free credit).
  - Apify `sones` lowcost ($0.30/1k) → **≈ $1.2/mo**.
  - SocialCrawl (~£0.17–0.50/1k) → **≈ $1–3/mo**.
- ⇒ **Posts scraping is effectively free-to-cheap (<$10/mo even at 30 handles).**
  Cost is NOT the blocker; reliability + not babysitting infra is what matters.
- Stories (phase 1): ~hourly × handles → 100s–1000s/day → needs its own estimate
  once we know which provider/method even does stories.

## Recommendation (task-2 conclusion)

> **Superseded.** Real spend on Apify came in at about $25/mo, not the ~$6
> estimated here (15 handles at 2×/day, not 7 at 1×). A logged-out path that needs
> no account was then found, which is what the project uses. A home internet
> connection is the asset that makes it work: it is what self-hosters pay proxy
> services for.

**Go, posts-only, on a paid API — don't self-host.** Use **Apify's official IG
Scraper** ($1.50/1k, managed, no burner accounts or proxies) polled **1–2×/day** —
under $10/mo (often within the free $5 credit) at our scale. If cost ever matters,
drop to Apify's `sones` lowcost actor ($0.30/1k) or SocialCrawl. Avoid self-hosted
Instaloader (option 2): the 2024–25 defenses (datacenter-IP blocks, TLS
fingerprinting, rotating `doc_id`, behavioral ML) make it high-upkeep for savings
we don't need.

Keep **option 4 (human-forwarded captions)** as the fallback AND as the way to
gather real captions to eval the LLM (task 3) *now*, before wiring any scraper.

**Stories = deferred to phase 1** — none of the cheap post-scrapers do them; it's a
separate access problem (self-hosted session or a specialized provider). Posts
alone already unlock most events that are announced ahead of time.
