# LLM extraction — caption/flyer → structured Event

Turn a free-text IG caption (and, for image-only flyers, OCR'd text) into a
structured `Event {title, dateTime, location, ...}`. This is the tractable half of
the project — the models are commodities. This doc records model options, prompt
approach, and pricing as we research (task 3). Fill in the numbers.

## What the model has to do

Input: a caption like
> "🌈 This SATURDAY! Free queer sports clinic 2–3pm at the Astoria Park turf, then
> pickup til 5. All levels, no gear needed 🏳️‍🌈"

Output (or "no event"):
```
{ "title": "Queer sports clinic + pickup", "dateTime": "2026-08-XXT14:00",
  "endTime": "...17:00", "location": {"name":"Astoria Park turf"},
  "confidence": "medium" }
```
Hard parts the prompt must handle: **relative dates** ("this Saturday" needs the
post's timestamp as an anchor), missing year, am/pm inference, multi-event posts,
and **"not an event"** (most posts aren't). Must **abstain** rather than guess —
a wrong date/venue on the public calendar is worse than nothing → drives the
`confidence` field + a review gate (phase 2).

## Model options to price (fill in)

| Model | Input $/1M tok | Output $/1M tok | Vision (flyer OCR)? | Notes |
|---|---|---|---|---|
| Claude Haiku (local `claude` CLI, already used by discover.py) | ? | ? | yes | reuses existing auth/pattern; $0 marginal if within plan |
| Claude Sonnet | ? | ? | yes | if Haiku accuracy on dates is shaky |
| GPT-4o-mini / GPT-4.1-mini | ? | ? | yes | cheap, strong |
| Gemini Flash | ? | ? | yes | cheapest vision option often |
| Local (Ollama on the Pi) | $0 | $0 | limited | Pi is small; likely too weak for reliable date parsing |

**Cost is tiny either way:** a caption is a few hundred tokens; even at premium
prices, ~15–30 handles × a few posts each × a few times a day is pennies/month.
The **discriminator is accuracy on dates/times**, not price — so evaluate on
quality first, then take the cheapest that clears the bar.

## Prompt approach (draft)

- Single structured-output call per post: system prompt defines the schema + the
  "abstain if not a dated event / if unsure" rule; pass the **post timestamp** so
  relative dates resolve; force JSON (tool/schema) output.
- Vision only when the caption is thin and there's a flyer image (OCR path).
- Reuse the geocoding + Astoria-bbox guard from astoria-directory downstream, so
  the LLM only needs a location *string*, not coordinates.

## Eval plan (task 3)

1. Collect ~30–50 real captions across the seed handles (via option 4 / manual, no
   scraper needed yet) — mix of real events, non-events, and tricky relative dates.
2. Hand-label the expected output.
3. Run each candidate model; score **date/time correctness**, venue correctness,
   and false-positive rate (invented events).
4. Pick the cheapest model that hits the accuracy bar; record here.

## Decision (2026-07-19): local `claude` CLI, headless

**Built and working** — `cmd/server/llm.go`. `extractEvents` shells to the local
`claude` CLI headless (`claude -p --output-format text`, prompt on stdin), the same
mechanism discover.py uses, already authenticated for `peter`. One call per handle:
bio + all recent posts (each anchored to its own timestamp), model returns a JSON
array of events, we map `postIndex` back to the source post for URL/photo and stamp
`source`/`confidence`. Best-effort — any failure yields no events, never sinks the
refresh; raw posts stay at `/api/raw`.

**Is that allowed / free? (the thing to know.)** Headless `claude -p` is an official,
supported mode — no ToS gray area. But since ~**2026-07-10**, programmatic
subscription use (`claude -p`, Agent SDK, non-interactive) draws from a **separate
monthly credit pool at API rates** (Pro $20 / Max-5× $100 / Max-20× $200), distinct
from interactive Claude Code. At ig-parser's volume (~7 calls/refresh × 4/day ≈
850/month, a few k tokens each) that's cents — trivially within the pool, and shared
with discover.py's weekly run. Escape hatch if volume ever grows: set `CLAUDE_MODEL`
or point `runClaude` at an `ANTHROPIC_API_KEY` HTTP client (nothing else changes).

**Config:** `CLAUDE_MODEL` (optional) picks a model, e.g. `sonnet` — faster and
cheaper against the pool than the default (Opus). Leaving it unset uses the
subscription default.

### First eval (2026-07-19, @astoriachess, default model)

Real saved profile (`/tmp/ig.json`, 12 posts). Result: **11/12 posts correctly
abstained** (photos/recaps), **1 event extracted** — the recurring Wednesday chess
meetup pulled from the *bio*, resolved to the next occurrence (Wed 2026-07-22
18:00–22:00), `confidence: medium`, with a "venue varies week to week" note; source
post URL + image + a stable id recovered from the referenced post. Dates/times
correct. ~80s for the one call on the default (Opus) model — set `CLAUDE_MODEL=sonnet`
to cut that (and pool cost) if the 7-handle sequential refresh feels slow.

Next: widen the eval to the other seed handles (esp. ones with dated one-off posts,
not just a bio schedule) and watch the false-positive rate before wiring into
astoria-directory.

## Original leaning (kept for context)

Try the **local `claude` CLI first** (discover.py already shells to it — zero new
auth, likely $0 marginal), and only move to a metered API if its date accuracy on
the eval set isn't good enough.
