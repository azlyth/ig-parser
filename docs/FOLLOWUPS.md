# Follow-ups from the cookie-free fetch migration (2026-07-24)

Findings from the whole-branch review that were triaged as non-blocking and
deliberately not fixed before merge. Ordered by what will bite first.

## 1. `parseFeed` turns one field's type-drift into a total outage

`cmd/server/fetch.go` — `parseFeed` returns `nil, err` on any `json.Unmarshal`
error. But `encoding/json` **continues past an `UnmarshalTypeError` and still
populates every other field**: `{"items":[...],"user":{"pk":12345}}` yields a
fully-decoded `items` array *and* a non-nil error. We throw the good items away.

This is the same partial-decode trap that `isThrottleBody` has a 15-line comment
warning about — it survived one file over.

**Why it matters:** `igFeedUser.PK` is declared `string` and is **never read
anywhere**. `pk` is exactly the field Instagram serves as a string on some
surfaces and a bare number on others. If it flips, every handle fails with
`decode feed: json: cannot unmarshal number...`, `out` is empty,
`freeFetchProfiles` returns an error, `refresh()` aborts, and the calendar
freezes wholesale — on a response whose `items` array was perfectly intact.

**Fix:** delete the unread fields (`PK`, and `Status`/`MoreAvailable`/`NextMaxID`
are also unread), and/or tolerate a decode error when `len(fr.Items) > 0`.
Checking `fr.Status != "ok"` would also give a truthful error instead of the
current misleading "0 posts (private or empty)" when Instagram returns
`{"status":"fail"}`.

## 2. An owner clearing their bio is masked forever

`cmd/server/fetch.go` — `applyBios` keeps the cached text whenever a fetch
returns an empty biography. For a **non**-Business account, `web_profile_info`
either 400s or returns the real profile, so a clean 200 with an empty biography
almost always means *the owner actually cleared it*. The rule masks the one case
it is most likely to encounter.

**Why it matters:** `@astoriachess` is the project's proven bio-extraction win
("Chess every Wednesday 6pm-10pm"). If that night ends and the bio is cleared, we
keep feeding the line to the LLM forever, and the prompt explicitly promotes a
bio-stated recurrence into an event at its *next* occurrence. A weekly event that
no longer exists would publish indefinitely, with no post to contradict it.

**Fix:** discriminate on whether the response was actually about this user rather
than on bio emptiness — have `fetchBio` return an error (or a `found bool`) when
`wpi.Data.User.Username == ""`. Then a genuine cleared bio is honoured while a
drifted or empty envelope still cannot clobber.

## 3. Non-throttle errors get zero retries

`cmd/server/fetch.go` — only `errors.Is(err, errThrottled)` continues the retry
loop. A DNS blip or a body read exceeding the 30s client timeout on the Pi's
residential wifi drops that handle for a whole 24h cycle. The defensive cache
covers it (the handle keeps its last good scan), so this is degradation, not
breakage — but one cheap retry after a short pause would likely pay for itself.

## 4. Bio phase makes the sweep longer than documented

`cmd/server/fetch.go` — the bio phase paces a full `fetchDelay()` (60s) before
*each* due bio. On a cold start all 15 come due at once, and then again in
lockstep every 7 days, making the worst-case healthy sweep ~30 min rather than
the ~15-19 min the code comment claims. It is within the 90-minute bound, so it
self-limits; the comment just understates it.

## 5. Bio clock is only persisted at end-of-refresh

`cmd/server/cache.go` — `saveCache` runs after a refresh completes. A restart
mid-sweep discards all `FetchedAt` bumps, so the next sweep re-hits the fragile
bio endpoint for every handle. No corruption (writes are tmp+rename); just
avoidable load on the endpoint we are trying not to annoy.

## 6. Cross-source duplicate events

Not a fetcher bug, but the higher event volume makes it visible: the same event
announced by two handles produces two entries with different titles
("Astoria Trash Club Singles Night" vs "...Singles Event"). Exact-match dedupe
misses it. Belongs with the astoria-directory consumer or the Phase-1 gate.

## 7. Eliminating Apify entirely

`posts.txt` one-offs still use Apify (~$0.09/mo) because the feed endpoint is
profile-keyed and an `instagram.com/p/<shortcode>/` URL carries no owner. Task 7
of the plan has the probe: Instagram shortcodes base64-decode to the numeric
media id, so `/api/v1/media/<id>/info/` *may* serve the post logged-out. Gated —
if the probe fails, leave it on Apify rather than building a fragile workaround.

## 8. The refresh interval is coupled to an uptime-kuma threshold (bit us 2026-07-25)

`REFRESH_INTERVAL_HOURS` in `/etc/systemd/system/ig-parser.service` is silently
coupled to the uptime-kuma push monitor `[job] ig-parser refresh`, whose
threshold is **45000s (12.5h)**. Changing the interval to 24h tripped a false
alarm ~12.5h later; the interval has since been reverted to 12h.

**The margin is now too thin, because the free fetcher changed sweep duration.**
Apify's fetch took a couple of minutes, so a 12.5h threshold against a 12h
interval was comfortable. The cookie-free sweep takes **~45 min normally**
(32 min fetch+bio, 13 min extraction) and up to **~110 min** worst case (the
90-min sweep bound plus extraction). So:

| | push gap | vs 12.5h threshold |
|---|---|---|
| normal sweep | 12.0h | 30 min margin |
| throttled sweep | ~13.1h | **exceeds — false alarm** |

**Recommended:** widen the monitor to **14h (50400s)**, which still catches a
genuinely stuck job within one cycle but tolerates a sweep that hits the
throttle ceiling. Monitors live in uptime-kuma's SQLite DB and are updated by
direct SQL — see `~/projects/personal/uptime-kuma/CLAUDE.md`.

Also worth doing: make the monitor name not encode the cadence (it was named
"(12h)"), or add a comment in the systemd unit pointing at the monitor.
