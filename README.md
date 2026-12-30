# ig-parser

Turns a list of Instagram handles into an events API.

A lot of small venues and clubs announce events only on Instagram, in a caption
or on a flyer image. ig-parser reads the public profile pages of the accounts
you list, has Claude pull the dated events out of the captions and flyers, and
serves them as JSON on loopback. It was built to feed the
[Astoria community calendar](https://github.com/astoria-tech/astoria-directory),
which reads it through its `ig-events` source. Nothing in the API is specific to
that calendar.

## What to know before you run it

- **It scrapes Instagram.** There is no official API for reading other people's
  public accounts. ig-parser loads public profile and post pages the way a
  logged-out browser does, slowly. Instagram's terms do not allow automated
  collection, and Instagram can change or close this path at any time. It has
  already done so once (see `CLAUDE.md`). Run it at small scale, for accounts
  that want their events found, and expect to fix it now and then.
- **No Instagram account is involved.** No login, no cookies, no proxy. It needs
  a residential IP. Datacenter IPs are blocked on the first request.
- **Events are extracted by a model.** Dates and venues can be wrong. The
  consumer should treat them as lower-trust than a real feed. Each event carries
  a `confidence` field and a link to the post it came from.
- **Extraction costs money.** It shells out to the `claude` CLI. At about 30
  handles refreshed twice a day on Sonnet this is cents per day, and unchanged
  posts are cached and cost nothing.
- **It binds 127.0.0.1 only**, with no authentication. `/api/raw` returns the
  fetched captions and `POST /refresh` starts a scan. Keep it on loopback or put
  something in front of it.

## Requirements

| Requirement | Why |
|---|---|
| Go 1.26+ | Build. Standard library only, no modules to download |
| [Claude Code CLI](https://claude.com/claude-code), signed in | Event extraction and flyer reading. Found on `PATH` or at `~/.local/bin/claude` |
| A residential internet connection | Instagram blocks datacenter IPs |
| systemd (optional) | Run it as a service |
| Apify token (optional) | Only for one-off post URLs in `posts.txt`, or the paid fallback fetcher |
| Uptime Kuma (optional) | Push heartbeats |

## Quick start

```bash
git clone https://github.com/azlyth/ig-parser && cd ig-parser

# 1. Replace the handle list with your own accounts. The shipped list is Astoria's.
$EDITOR handles.txt
# 2. Empty posts.txt, or set APIFY_TOKEN. One-off posts are fetched through Apify.
$EDITOR posts.txt

make run          # serves on 127.0.0.1:3001 and starts the first scan
curl 127.0.0.1:3001/health
```

The first scan is slow on purpose. It waits 60 seconds between handles and 15
seconds before each post page, so 30 handles with a cold cache take a few hours.
Later scans only fetch new posts and take about 45 minutes. Do not lower the
delays. Bursts get throttled.

To try one account without editing files:

```bash
IG_HANDLES=someaccount POSTS_FILE=/dev/null make run
```

## Run it as a service

`systemd/ig-parser.service` is the unit this project runs under. It has the
original install's user and paths in it. Change `User`, `WorkingDirectory`,
`ExecStart`, `HANDLES_FILE`, `HOME` and `EnvironmentFile` to match your clone,
then:

```bash
cp .env.example .env   # optional, see the file
make install           # build, install the unit, start it (uses sudo)
make logs
```

The unit sets `HOME` and skips `ProtectHome` and `ProtectSystem` because the
`claude` CLI reads its sign-in from, and writes to, `~/.claude`.

## API

All responses are JSON.

| Route | Returns |
|---|---|
| `GET /health` | Status, counts, time of the last scan |
| `GET /api/upcoming` | Events from today onward, sorted by `dateTime` |
| `GET /api/past` | Events from the last 14 days |
| `GET /api/events` | Alias for `/api/upcoming` |
| `GET /api/raw` | The fetched profiles and posts the model read |
| `POST /refresh` | Start a scan now |

An event:

```json
{
  "id": "ig-somehandle-AbC123-open-studio",
  "title": "Open Studio",
  "description": "Pay what you wish.",
  "dateTime": "2026-12-30T18:30:00",
  "endTime": "2026-12-30T21:00:00",
  "location": {"name": "Some Venue", "address": "12 Example Ave", "city": "Astoria", "state": "NY"},
  "eventUrl": "https://www.instagram.com/p/AbC123/",
  "source": "@somehandle",
  "photoUrl": "https://...",
  "confidence": "high"
}
```

Times are local wall-clock time with no zone. `photoUrl` is a short-lived
Instagram CDN link.

## Configuration

Set through environment variables. The common ones:

| Variable | Default | What it does |
|---|---|---|
| `PORT` | `3001` | Listen port on 127.0.0.1 |
| `HANDLES_FILE` | `handles.txt` | Accounts to scan, one per line |
| `IG_HANDLES` | | Comma-separated handles. Overrides the file |
| `POSTS_FILE` | `posts.txt` | Single post URLs to scan |
| `REFRESH_INTERVAL_HOURS` | `6` | Time between scans. The unit sets 12 |
| `CLAUDE_MODEL` | CLI default | Model for extraction. The unit sets `sonnet` |
| `IG_FETCHER` | `free` | `free`, or `apify` for the paid fallback |
| `OCR_IMAGES` | `all` | `all`, `sidecar` (carousels only) or `off` |
| `CACHE_FILE` | `cache.json` | Saved scan and extraction cache |

The pacing and OCR limits are listed in [`CLAUDE.md`](CLAUDE.md#config-env).

## Using it with the Astoria calendar

The calendar and ig-parser are separate repos and separate services on the same
machine. The calendar works without ig-parser. It just has no Instagram events.

1. Run ig-parser on the machine that runs the calendar's refresh job.
2. In the calendar's `data/<env>/sources.json`, keep or add a source with
   `"fetch": {"type": "ig-events", "url": "http://127.0.0.1:3001/api/upcoming"}`.
   The options (`curators`, `exclude`, `exclude_cities`) are described in the
   calendar's
   [`docs/sources.md`](https://github.com/astoria-tech/astoria-directory/blob/master/docs/sources.md).
3. Put the Instagram-only accounts for your area in `handles.txt` here. An
   account that also has a website feed or a ticketing page is better scraped
   from there by the calendar directly.

The calendar attributes each event to its venue, geocodes it and dedupes it
against its other sources. ig-parser does none of that.

## Development

```bash
make build   # static binary ./ig-parser
make vet
go test ./...
```

The tests run offline against saved pages in `cmd/server/testdata/`.

## Docs

- [`CLAUDE.md`](CLAUDE.md): architecture, every setting, and the history of what
  Instagram closed and when. Written for working on the code with Claude Code.
- [`docs/access-options.md`](docs/access-options.md): the ways to read Instagram
  that were considered, with costs.
- [`docs/llm-parsing.md`](docs/llm-parsing.md): how extraction works and why it
  uses the `claude` CLI.
- [`docs/FOLLOWUPS.md`](docs/FOLLOWUPS.md): known gaps.

## License

MIT. See [`LICENSE`](LICENSE).
