# Follow-ups

Known gaps, none blocking. Ordered by what will bite first.

## 1. An owner clearing their bio is masked forever

`cmd/server/fetch.go` — `applyBios` keeps the stored bio whenever a profile page
comes back with an empty one. That protects against a page that simply did not
carry the bio, but it also means a bio the owner really cleared is never dropped.

**Why it matters:** a bio-stated recurrence ("Chess every Wednesday 6pm-10pm") is
promoted by the prompt into an event at its next occurrence. If that night ends
and the bio is cleared, the stale line keeps producing a weekly event with no
post to contradict it.

**Fix:** tell "the page had the user object and its biography was empty" apart
from "the page had no user object", and honour the first.

## 2. Non-throttle errors get zero retries

`cmd/server/fetch.go` — only `errors.Is(err, errThrottled)` continues the retry
loop. A DNS blip or a body read exceeding the 30s client timeout on the Pi's
residential wifi drops that handle for a whole 24h cycle. The defensive cache
covers it (the handle keeps its last good scan), so this is degradation, not
breakage — but one cheap retry after a short pause would likely pay for itself.

## 3. Cross-source duplicate events

Not a fetcher bug, but the higher event volume makes it visible: the same event
announced by two handles produces two entries with different titles
("Astoria Trash Club Singles Night" vs "...Singles Event"). Exact-match dedupe
misses it. Belongs with the astoria-directory consumer or the Phase-1 gate.

## 4. The refresh interval is coupled to an uptime-kuma threshold (bit us 2026-07-25)

`REFRESH_INTERVAL_HOURS` in `/etc/systemd/system/ig-parser.service` is silently
coupled to the uptime-kuma push monitor `[job] ig-parser refresh`, whose
threshold is **45000s (12.5h)**. Changing the interval to 24h tripped a false
alarm ~12.5h later; the interval has since been reverted to 12h.

**The margin is thin.** The sweep takes **~45 min normally**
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
