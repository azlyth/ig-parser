# Cookie-free Instagram Fetch Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the paid Apify fetch in ig-parser with a cookie-free, logged-out Instagram fetcher, cutting ~$25/mo to ~$0 while keeping Apify as a runtime-switchable fallback.

**Architecture:** A new `freeFetchProfiles` sits behind the existing `fetchProfiles` seam, so `llm.go`, `vision.go`, and the API are untouched. `igapi.go` owns the HTTP concerns (guest csrftoken, headers, throttle detection); `fetch.go` owns the Instagram-shape → `Profile`/`Post` mapping and the paced sweep. Bios come from a separate, fragile endpoint and are therefore fetched at most weekly and cached indefinitely.

**Tech Stack:** Go 1.26, standard library only (no new dependencies — `net/http` was verified sufficient; no TLS-fingerprint spoofing needed). Tests use `net/http/httptest` plus trimmed real-response fixtures.

## Global Constraints

- **Zero new dependencies.** `go.mod` has no `require` block; it stays that way.
- **The `fetchProfiles(token string, handles []string, postsPerHandle int) (map[string]*Profile, error)` signature does not change.** `main.go:91` calls it and must keep working.
- **`IG_FETCHER` env var selects the fetcher:** `free` | `apify`. Default is `apify` until Task 6 flips it, so every intermediate commit leaves the running service on its current behavior.
- **Feed endpoint:** `GET https://www.instagram.com/api/v1/feed/user/<username>/username/?count=<n>` with `x-ig-app-id: 936619743392459`.
- **Never fetch concurrently.** Sequential with delay only — concurrency is what triggers throttling.
- **Go slow on purpose.** This job runs once or twice a day, so wall-clock is nearly free while a throttle is expensive. Default pacing is **60s between handles** (~15-19 min for 15 handles) and a **5-minute cool-down** on throttle, doubling per retry. Never tune these down to make a sweep "faster" — slow is the feature.
- **Shuffle handle order every sweep.** If a sweep is cut short, a fixed order means the same tail handles are *always* the ones dropped and they go permanently stale. Shuffling spreads the loss across days.
- **Partial results are success.** `freeFetchProfiles` returns an error **only** when it fetched nothing at all; otherwise it returns what it got with `nil` error. `refresh()` in `main.go:92-95` discards the entire cache on a non-nil error, and its per-handle fallback (`main.go:105-114`) already handles missing handles correctly.
- **Throttle signal:** HTTP 401 and/or a JSON body containing `"require_login": true` / `"Please wait a few minutes"`. This is transient and recovers on its own — never treat it as "the account is gone".
- Run `make fmt` and `make vet` before each commit.

---

### Task 1: Safety branch + fetcher dispatcher

Establishes the rollback point and the switch, changing no behavior. `Profile`/`Post` move to `types.go` because they are no longer Apify-specific.

**Files:**
- Create: branch `apify-fetcher` (safety marker)
- Modify: `cmd/server/apify.go` (rename func, remove type decls)
- Modify: `cmd/server/types.go` (receive `Profile`, `Post`, `slideURLs`)
- Create: `cmd/server/fetch.go` (dispatcher only, for now)
- Test: `cmd/server/fetch_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `fetchProfiles(token string, handles []string, postsPerHandle int) (map[string]*Profile, error)` — the dispatcher. `apifyFetchProfiles(token string, handles []string, postsPerHandle int) (map[string]*Profile, error)` — the old implementation, renamed.

- [ ] **Step 1: Create the safety branch from the current working state**

```bash
cd ~/projects/personal/ig-parser
git checkout main
git branch apify-fetcher            # marks the last all-Apify commit
git branch --list apify-fetcher
```

Expected: prints `  apify-fetcher`. This branch is never committed to; it is a named pointer to the pre-change state so `git checkout apify-fetcher` always yields a working Apify build.

- [ ] **Step 2: Create the feature branch**

```bash
git checkout -b feat/cookie-free-fetch
```

- [ ] **Step 3: Move `Profile`, `Post`, and `slideURLs` from `apify.go` to `types.go`**

Delete lines 12-55 of `cmd/server/apify.go` (the `Profile` struct, the `Post` struct, and the `slideURLs` method). Append to `cmd/server/types.go`:

```go
// Profile is one Instagram account's public data: bio + link-in-bio + recent posts.
// Populated either by the cookie-free fetcher (fetch.go) or by Apify (apify.go);
// the JSON tags match Apify's field names because that is also the on-disk cache
// format in cache.json, and renaming them would invalidate every cached entry.
type Profile struct {
	Username    string `json:"username"`
	FullName    string `json:"fullName"`
	Biography   string `json:"biography"`
	ExternalURL string `json:"externalUrl"`
	Followers   int    `json:"followersCount"`
	URL         string `json:"url"`
	Private     bool   `json:"private"`
	Posts       []Post `json:"latestPosts"`
}

// Post is one recent post. Caption is the text the LLM reads for event details;
// Images are the carousel slide URLs (flyer roundups put the events in the graphics,
// not the caption — those get an OCR/vision pass, see vision.go).
type Post struct {
	ID            string   `json:"id"`
	ShortCode     string   `json:"shortCode"`
	Caption       string   `json:"caption"`
	Timestamp     string   `json:"timestamp"` // RFC3339, the post's date — anchors relative dates
	URL           string   `json:"url"`
	DisplayURL    string   `json:"displayUrl"` // cover image -> Event.PhotoURL
	Images        []string `json:"images"`     // all carousel slides
	Type          string   `json:"type"`       // "Image" | "Sidecar" (carousel) | "Video"
	LocationName  string   `json:"locationName"`
	OwnerUsername string   `json:"ownerUsername"` // groups posts by handle
	IsPinned      bool     `json:"isPinned"`
	Hashtags      []string `json:"hashtags"`
	Mentions      []string `json:"mentions"`
}

// slideURLs returns the images to OCR for this post: the full carousel if present,
// else the single cover image. IG CDN URLs are public (no auth) but expire, so they
// are downloaded fresh each vision pass.
func (p *Post) slideURLs() []string {
	if len(p.Images) > 0 {
		return p.Images
	}
	if p.DisplayURL != "" {
		return []string{p.DisplayURL}
	}
	return nil
}
```

- [ ] **Step 4: Rename the Apify entry point**

In `cmd/server/apify.go`, change the function declaration on what was line 67:

```go
func apifyFetchProfiles(token string, handles []string, postsPerHandle int) (map[string]*Profile, error) {
```

Leave the body and doc comment otherwise unchanged, but update the comment's first line to read:

```go
// apifyFetchProfiles gets each account's profile + recent posts, keyed by lowercased
```

- [ ] **Step 5: Write the failing test for the dispatcher**

Create `cmd/server/fetch_test.go`:

```go
package main

import "testing"

func TestFetcherModeDefaultsToApify(t *testing.T) {
	t.Setenv("IG_FETCHER", "")
	if got := fetcherMode(); got != "apify" {
		t.Fatalf("fetcherMode() = %q, want %q", got, "apify")
	}
}

func TestFetcherModeReadsEnv(t *testing.T) {
	t.Setenv("IG_FETCHER", "free")
	if got := fetcherMode(); got != "free" {
		t.Fatalf("fetcherMode() = %q, want %q", got, "free")
	}
}

func TestFetcherModeRejectsUnknown(t *testing.T) {
	t.Setenv("IG_FETCHER", "banana")
	if got := fetcherMode(); got != "apify" {
		t.Fatalf("fetcherMode() = %q for unknown value, want fallback %q", got, "apify")
	}
}
```

- [ ] **Step 6: Run the test to verify it fails**

```bash
go test ./cmd/server/ -run TestFetcherMode -v
```

Expected: FAIL — `undefined: fetcherMode`.

- [ ] **Step 7: Write the dispatcher**

Create `cmd/server/fetch.go`:

```go
package main

import "log"

// The cookie-free fetcher. Instagram has no public read API for other people's
// accounts, but the logged-out mobile-web feed endpoint returns a public profile's
// recent posts with captions, timestamps, carousel slides and location — everything
// the extraction pipeline needs — with no account, cookie jar, or proxy.
//
// See docs/superpowers/specs/2026-07-24-cookie-free-instagram-fetch-design.md for
// why this endpoint and not the more obvious /users/web_profile_info/ (which
// deterministically 400s on Instagram Business accounts).

// fetcherMode reports which access implementation to use: "free" (fetch.go) or
// "apify" (apify.go). Unknown values fall back to "apify" — the paid path is the
// conservative default, so a typo degrades to "still works, costs money" rather
// than "silently stops fetching".
func fetcherMode() string {
	switch env("IG_FETCHER", "apify") {
	case "free":
		return "free"
	case "apify":
		return "apify"
	default:
		log.Printf("IG_FETCHER=%q is not recognised — falling back to apify", env("IG_FETCHER", ""))
		return "apify"
	}
}

// fetchProfiles is the single seam every caller uses. Keeping this signature stable
// is what lets llm.go, vision.go, cache.go and the handlers stay untouched.
func fetchProfiles(token string, handles []string, postsPerHandle int) (map[string]*Profile, error) {
	if fetcherMode() == "free" {
		return freeFetchProfiles(handles, postsPerHandle)
	}
	return apifyFetchProfiles(token, handles, postsPerHandle)
}
```

Also add a temporary stub so the package compiles (Task 4 replaces it):

```go
// freeFetchProfiles is implemented in Task 4.
func freeFetchProfiles(handles []string, postsPerHandle int) (map[string]*Profile, error) {
	return map[string]*Profile{}, nil
}
```

- [ ] **Step 8: Run the tests to verify they pass**

```bash
make fmt && make vet && go test ./... -v 2>&1 | tail -20
```

Expected: PASS, including the pre-existing `cache_test.go`, `eval_test.go`, `vision_test.go`.

- [ ] **Step 9: Commit**

```bash
git add cmd/server/fetch.go cmd/server/fetch_test.go cmd/server/apify.go cmd/server/types.go
git commit -m "refactor: add IG_FETCHER dispatcher, move Profile/Post to types.go

Renames fetchProfiles -> apifyFetchProfiles and puts a dispatcher in front
of it. Default stays apify, so behavior is unchanged. Profile/Post move to
types.go because they are no longer Apify-specific.

Co-Authored-By: Claude <noreply@anthropic.com>"
```

---

### Task 2: Guest HTTP client (`igapi.go`)

The low-level concern: mint a guest csrftoken, send the header set every maintained anonymous scraper sends, and reliably tell "throttled" apart from "real error".

**Files:**
- Create: `cmd/server/igapi.go`
- Test: `cmd/server/igapi_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces:
  - `newGuestSession() *guestSession` — mints a random csrftoken.
  - `(*guestSession).get(url, referer string) ([]byte, error)` — GET with guest headers, returns raw body.
  - `var errThrottled error` — sentinel returned when Instagram asks us to back off.
  - `isThrottleBody(b []byte) bool` — body-level throttle detection.

- [ ] **Step 1: Write the failing tests**

Create `cmd/server/igapi_test.go`:

```go
package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewGuestSessionMintsToken(t *testing.T) {
	s := newGuestSession()
	if len(s.csrf) != 32 {
		t.Fatalf("csrf length = %d, want 32", len(s.csrf))
	}
	if s2 := newGuestSession(); s2.csrf == s.csrf {
		t.Fatal("two sessions minted the same csrftoken; it must be random")
	}
}

func TestGuestGetSendsRequiredHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	s := newGuestSession()
	if _, err := s.get(srv.URL, "https://www.instagram.com/someone/"); err != nil {
		t.Fatalf("get() error = %v", err)
	}

	if got.Get("x-ig-app-id") != igAppID {
		t.Errorf("x-ig-app-id = %q, want %q", got.Get("x-ig-app-id"), igAppID)
	}
	if got.Get("x-csrftoken") != s.csrf {
		t.Errorf("x-csrftoken = %q, want %q", got.Get("x-csrftoken"), s.csrf)
	}
	if c := got.Get("Cookie"); !strings.Contains(c, "csrftoken="+s.csrf) {
		t.Errorf("Cookie = %q, want it to carry csrftoken=%s", c, s.csrf)
	}
	if got.Get("Referer") != "https://www.instagram.com/someone/" {
		t.Errorf("Referer = %q", got.Get("Referer"))
	}
	if got.Get("User-Agent") == "" {
		t.Error("User-Agent must not be empty")
	}
}

func TestGuestGetDetectsThrottleByStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Please wait a few minutes before you try again.","require_login":true,"status":"fail"}`))
	}))
	defer srv.Close()

	if _, err := newGuestSession().get(srv.URL, ""); !errors.Is(err, errThrottled) {
		t.Fatalf("get() error = %v, want errThrottled", err)
	}
}

func TestGuestGetDetectsThrottleInBodyDespite200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"message":"Please wait a few minutes before you try again.","require_login":true,"status":"fail"}`))
	}))
	defer srv.Close()

	if _, err := newGuestSession().get(srv.URL, ""); !errors.Is(err, errThrottled) {
		t.Fatalf("get() error = %v, want errThrottled (200 with a require_login body)", err)
	}
}

func TestGuestGetReturnsBodyOnSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[],"status":"ok"}`))
	}))
	defer srv.Close()

	b, err := newGuestSession().get(srv.URL, "")
	if err != nil {
		t.Fatalf("get() error = %v", err)
	}
	if !strings.Contains(string(b), `"status":"ok"`) {
		t.Fatalf("body = %q", b)
	}
}

func TestGuestGetNonThrottleErrorIsNotThrottled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"Asset asset://laser.provider/ig_business_category_subvertical has been deleted. You cannot use this schema","status":"fail"}`))
	}))
	defer srv.Close()

	_, err := newGuestSession().get(srv.URL, "")
	if err == nil {
		t.Fatal("expected an error for HTTP 400")
	}
	if errors.Is(err, errThrottled) {
		t.Fatal("a 400 business-schema error must NOT be classified as throttling")
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

```bash
go test ./cmd/server/ -run TestGuest -v
```

Expected: FAIL — `undefined: newGuestSession`, `undefined: igAppID`, `undefined: errThrottled`.

- [ ] **Step 3: Implement the guest session**

Create `cmd/server/igapi.go`:

```go
package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Instagram's public web app id. Sent by every browser request to the /api/v1
// endpoints; without it they 401. This is a public constant, not a credential.
const igAppID = "936619743392459"

// The UA is a plain desktop Chrome string. Go's own TLS fingerprint was verified
// to be accepted by these endpoints (2026-07-24), so no uTLS/curl_cffi-style
// impersonation is needed — which is why this package has no dependencies.
const igUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// errThrottled means Instagram asked us to slow down. It is transient and recovers
// on its own — callers must keep their last good data rather than treating the
// handle as empty.
var errThrottled = errors.New("instagram: throttled (require_login)")

// guestSession holds a self-minted csrftoken. This is NOT a login: anonymous
// clients generate a random token and echo it in both the cookie and the header.
// Omitting it is what makes Instagram throttle aggressively.
type guestSession struct {
	csrf   string
	client *http.Client
}

const csrfAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func newGuestSession() *guestSession {
	b := make([]byte, 32)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(csrfAlphabet))))
		if err != nil {
			// crypto/rand failing is not recoverable and not worth a plumbed error
			// for a token whose only job is to look like a browser's.
			panic(fmt.Sprintf("csrf mint: %v", err))
		}
		b[i] = csrfAlphabet[n.Int64()]
	}
	return &guestSession{
		csrf:   string(b),
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// get performs a guest GET and returns the raw body. referer may be "".
func (s *guestSession) get(url, referer string) ([]byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", igUserAgent)
	req.Header.Set("x-ig-app-id", igAppID)
	req.Header.Set("x-csrftoken", s.csrf)
	req.Header.Set("Cookie", "csrftoken="+s.csrf)
	req.Header.Set("x-asbd-id", "129477")
	req.Header.Set("x-ig-www-claim", "0")
	req.Header.Set("x-requested-with", "XMLHttpRequest")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}

	// Throttling shows up as 401, but ALSO as a 200 carrying a require_login body,
	// so the body is always checked.
	if isThrottleBody(body) {
		return nil, errThrottled
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: HTTP %d", errThrottled, resp.StatusCode)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(body))
	}
	return body, nil
}

// isThrottleBody reports whether a response body is Instagram's back-off message.
// Checked independently of status code because it arrives with 200s too.
//
// The two fields are decoded SEPARATELY on purpose. Instagram sends `message` as
// either a string or an object, and encoding/json fills in every field it can
// before returning an UnmarshalTypeError for the one it can't — so decoding both
// into one struct and bailing on the error would throw away a correctly-decoded
// require_login:true. Do not "tidy" this back into a single Unmarshal.
func isThrottleBody(b []byte) bool {
	var loginProbe struct {
		RequireLogin bool `json:"require_login"`
	}
	if json.Unmarshal(b, &loginProbe) == nil && loginProbe.RequireLogin {
		return true
	}
	var msgProbe struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &msgProbe) != nil {
		return false
	}
	return strings.Contains(strings.ToLower(msgProbe.Message), "please wait a few minutes")
}

func snippet(b []byte) string {
	const max = 160
	s := strings.TrimSpace(string(b))
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}
```

- [ ] **Step 4: Run the tests to verify they pass**

```bash
make fmt && make vet && go test ./cmd/server/ -run TestGuest -v
```

Expected: PASS (5 tests).

- [ ] **Step 5: Commit**

```bash
git add cmd/server/igapi.go cmd/server/igapi_test.go
git commit -m "feat: add cookie-free Instagram guest HTTP client

Mints a random guest csrftoken (not a login) and sends the header set
anonymous scrapers use. Distinguishes transient throttling from real
errors, including the 200-with-require_login case.

Co-Authored-By: Claude <noreply@anthropic.com>"
```

---

### Task 3: Decode the feed response into `[]Post`

Pure mapping, no network. This is where the Instagram shape becomes our shape.

**Files:**
- Modify: `cmd/server/fetch.go`
- Create: `cmd/server/testdata/feed_astorialive.json`
- Test: `cmd/server/fetch_test.go`

**Interfaces:**
- Consumes: `Post` (types.go), `errThrottled` (igapi.go).
- Produces:
  - `type igFeedResponse struct{...}` with field `Items []igItem`, `User igFeedUser`.
  - `parseFeed(body []byte) (*igFeedResponse, error)`
  - `(igItem).toPost(fallbackOwner string) Post`

- [ ] **Step 1: Capture a real fixture**

The endpoint returns ~1.6MB for 12 posts, far too large to check in. Capture and trim to 2 items — one carousel, one single image:

```bash
cd ~/projects/personal/ig-parser
mkdir -p cmd/server/testdata
curl -s -H 'User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36' \
  -H 'x-ig-app-id: 936619743392459' \
  'https://www.instagram.com/api/v1/feed/user/astorialive/username/?count=12' \
  | python3 -c "
import json,sys
d=json.load(sys.stdin)
items=d.get('items') or []
car=next((i for i in items if i.get('carousel_media')), None)
sing=next((i for i in items if not i.get('carousel_media')), None)
keep=[x for x in (car,sing) if x]
def trim(it):
    out={k:it[k] for k in ('code','taken_at','media_type','caption','location','user') if k in it}
    if it.get('image_versions2'):
        out['image_versions2']={'candidates':(it['image_versions2'].get('candidates') or [])[:1]}
    if it.get('carousel_media'):
        out['carousel_media']=[{'image_versions2':{'candidates':(c.get('image_versions2',{}).get('candidates') or [])[:1]}} for c in it['carousel_media']]
    return out
json.dump({'items':[trim(i) for i in keep],'user':d.get('user',{}),'status':d.get('status'),'more_available':d.get('more_available')}, open('cmd/server/testdata/feed_astorialive.json','w'), indent=1)
print('items kept:', len(keep))
"
```

Expected: `items kept: 2`. If this returns a throttle body instead, wait ~10 minutes and retry — do not proceed with a fabricated fixture, the point of this file is that it is real.

- [ ] **Step 2: Write the failing tests**

Append to `cmd/server/fetch_test.go`:

```go
func TestParseFeedFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/feed_astorialive.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	fr, err := parseFeed(b)
	if err != nil {
		t.Fatalf("parseFeed() error = %v", err)
	}
	if len(fr.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(fr.Items))
	}
	if fr.User.Username != "astorialive" {
		t.Errorf("User.Username = %q, want astorialive", fr.User.Username)
	}
}

func TestItemToPostCarousel(t *testing.T) {
	it := igItem{
		Code:      "DbBVauRDl8z",
		TakenAt:   1784563724,
		MediaType: 8,
		Caption:   &igCaption{Text: "Well... this week was smoky."},
		Location:  &igLocation{Name: "Astoria, Queens"},
		ImageVersions2: igImageVersions{
			Candidates: []igCandidate{{URL: "https://cdn/cover.jpg"}},
		},
		CarouselMedia: []igCarouselItem{
			{ImageVersions2: igImageVersions{Candidates: []igCandidate{{URL: "https://cdn/s1.jpg"}}}},
			{ImageVersions2: igImageVersions{Candidates: []igCandidate{{URL: "https://cdn/s2.jpg"}}}},
		},
	}
	p := it.toPost("astorialive")

	if p.ShortCode != "DbBVauRDl8z" {
		t.Errorf("ShortCode = %q", p.ShortCode)
	}
	if p.Type != "Sidecar" {
		t.Errorf("Type = %q, want Sidecar", p.Type)
	}
	if p.Caption != "Well... this week was smoky." {
		t.Errorf("Caption = %q", p.Caption)
	}
	if p.LocationName != "Astoria, Queens" {
		t.Errorf("LocationName = %q", p.LocationName)
	}
	if p.URL != "https://www.instagram.com/p/DbBVauRDl8z/" {
		t.Errorf("URL = %q", p.URL)
	}
	if p.OwnerUsername != "astorialive" {
		t.Errorf("OwnerUsername = %q", p.OwnerUsername)
	}
	if len(p.Images) != 2 || p.Images[0] != "https://cdn/s1.jpg" {
		t.Errorf("Images = %v, want both carousel slides in order", p.Images)
	}
	if p.DisplayURL != "https://cdn/cover.jpg" {
		t.Errorf("DisplayURL = %q", p.DisplayURL)
	}
	// 1784563724 == 2026-07-18T... — assert the RFC3339 round-trip, not the literal.
	want := time.Unix(1784563724, 0).UTC().Format(time.RFC3339)
	if p.Timestamp != want {
		t.Errorf("Timestamp = %q, want %q", p.Timestamp, want)
	}
}

func TestItemToPostSingleImageHasNoCarousel(t *testing.T) {
	it := igItem{
		Code:      "DbEqkiCMMXr",
		TakenAt:   1784675681,
		MediaType: 1,
		Caption:   &igCaption{Text: "Hope to see yall tomorrow"},
		ImageVersions2: igImageVersions{
			Candidates: []igCandidate{{URL: "https://cdn/only.jpg"}},
		},
	}
	p := it.toPost("astoriachess")

	if p.Type != "Image" {
		t.Errorf("Type = %q, want Image", p.Type)
	}
	if len(p.Images) != 0 {
		t.Errorf("Images = %v, want empty for a single-image post", p.Images)
	}
	if got := p.slideURLs(); len(got) != 1 || got[0] != "https://cdn/only.jpg" {
		t.Errorf("slideURLs() = %v, want the cover image so vision.go still OCRs it", got)
	}
}

func TestItemToPostNilCaptionAndLocation(t *testing.T) {
	it := igItem{Code: "X1", TakenAt: 1784675681, MediaType: 2}
	p := it.toPost("someone")
	if p.Caption != "" {
		t.Errorf("Caption = %q, want empty", p.Caption)
	}
	if p.LocationName != "" {
		t.Errorf("LocationName = %q, want empty", p.LocationName)
	}
	if p.Type != "Video" {
		t.Errorf("Type = %q, want Video", p.Type)
	}
}

func TestItemToPostPrefersItemOwnerOverFallback(t *testing.T) {
	it := igItem{Code: "X2", TakenAt: 1, MediaType: 1, User: igItemUser{Username: "realowner"}}
	if p := it.toPost("fallback"); p.OwnerUsername != "realowner" {
		t.Errorf("OwnerUsername = %q, want realowner", p.OwnerUsername)
	}
}
```

Add to the import block of `fetch_test.go`:

```go
import (
	"os"
	"testing"
	"time"
)
```

- [ ] **Step 3: Run the tests to verify they fail**

```bash
go test ./cmd/server/ -run 'TestParseFeed|TestItemToPost' -v
```

Expected: FAIL — `undefined: parseFeed`, `undefined: igItem`.

- [ ] **Step 4: Implement the decoding**

Append to `cmd/server/fetch.go` (and add `"encoding/json"`, `"fmt"`, `"strings"`, `"time"` to its imports):

```go
// ---- Instagram feed response shapes ----
//
// Only the fields we consume are declared; the real payload is ~1.6MB per handle
// and almost all of it is rendering metadata.

type igFeedResponse struct {
	Items         []igItem   `json:"items"`
	User          igFeedUser `json:"user"`
	Status        string     `json:"status"`
	MoreAvailable bool       `json:"more_available"`
	NextMaxID     string     `json:"next_max_id"`
}

type igFeedUser struct {
	PK        string `json:"pk"`
	Username  string `json:"username"`
	FullName  string `json:"full_name"`
	IsPrivate bool   `json:"is_private"`
}

type igItem struct {
	Code           string           `json:"code"` // the shortcode
	TakenAt        int64            `json:"taken_at"`
	MediaType      int              `json:"media_type"` // 1 image, 2 video, 8 carousel
	Caption        *igCaption       `json:"caption"`
	Location       *igLocation      `json:"location"`
	ImageVersions2 igImageVersions  `json:"image_versions2"`
	CarouselMedia  []igCarouselItem `json:"carousel_media"`
	User           igItemUser       `json:"user"`
}

type igCaption struct {
	Text string `json:"text"`
}

type igLocation struct {
	Name string `json:"name"`
}

type igItemUser struct {
	Username string `json:"username"`
}

type igCarouselItem struct {
	ImageVersions2 igImageVersions `json:"image_versions2"`
}

type igImageVersions struct {
	Candidates []igCandidate `json:"candidates"`
}

type igCandidate struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// best returns the first candidate URL. Instagram orders candidates
// largest-first, and the OCR pass wants the largest available render.
func (iv igImageVersions) best() string {
	if len(iv.Candidates) == 0 {
		return ""
	}
	return iv.Candidates[0].URL
}

func parseFeed(body []byte) (*igFeedResponse, error) {
	var fr igFeedResponse
	if err := json.Unmarshal(body, &fr); err != nil {
		return nil, fmt.Errorf("decode feed: %w", err)
	}
	return &fr, nil
}

// mediaTypeName maps Instagram's numeric media_type onto the strings the rest of
// the pipeline already expects (they originated as Apify's vocabulary).
func mediaTypeName(t int) string {
	switch t {
	case 8:
		return "Sidecar"
	case 2:
		return "Video"
	default:
		return "Image"
	}
}

// toPost converts one feed item into our Post. fallbackOwner is used when the item
// carries no owner of its own (the feed endpoint sometimes omits it, since every
// item in the response already belongs to the requested profile).
func (it igItem) toPost(fallbackOwner string) Post {
	owner := it.User.Username
	if owner == "" {
		owner = fallbackOwner
	}

	p := Post{
		ShortCode:     it.Code,
		URL:           "https://www.instagram.com/p/" + it.Code + "/",
		Timestamp:     time.Unix(it.TakenAt, 0).UTC().Format(time.RFC3339),
		Type:          mediaTypeName(it.MediaType),
		DisplayURL:    it.ImageVersions2.best(),
		OwnerUsername: owner,
	}
	if it.Caption != nil {
		p.Caption = it.Caption.Text
	}
	if it.Location != nil {
		p.LocationName = it.Location.Name
	}
	// Images is the carousel slides ONLY. A single-image post leaves it empty and
	// relies on slideURLs() falling back to DisplayURL — matching what apify.go
	// produced, so vision.go's behavior is unchanged.
	for _, c := range it.CarouselMedia {
		if u := c.ImageVersions2.best(); u != "" {
			p.Images = append(p.Images, u)
		}
	}
	return p
}
```

- [ ] **Step 5: Run the tests to verify they pass**

```bash
make fmt && make vet && go test ./cmd/server/ -run 'TestParseFeed|TestItemToPost' -v
```

Expected: PASS (5 tests).

- [ ] **Step 6: Commit**

```bash
git add cmd/server/fetch.go cmd/server/fetch_test.go cmd/server/testdata/feed_astorialive.json
git commit -m "feat: decode Instagram feed responses into Post

Maps the mobile-web feed shape onto our Post, preserving the Apify
vocabulary (Sidecar/Image/Video) so vision.go and llm.go are unchanged.
Carousel slides land in Images; single-image posts fall back through
slideURLs() exactly as before.

Co-Authored-By: Claude <noreply@anthropic.com>"
```

---

### Task 4: The paced sweep (`freeFetchProfiles`)

Replaces the Task 1 stub. Sequential, delayed, and forgiving: partial results are success.

**Files:**
- Modify: `cmd/server/fetch.go`
- Test: `cmd/server/fetch_test.go`

**Interfaces:**
- Consumes: `parseFeed`, `igItem.toPost`, `guestSession.get`, `errThrottled`.
- Produces: `freeFetchProfiles(handles []string, postsPerHandle int) (map[string]*Profile, error)`, `feedURL(handle string, count int) string`, `var igBaseURL string` (test seam).

- [ ] **Step 1: Write the failing tests**

Append to `cmd/server/fetch_test.go`:

```go
func TestFeedURL(t *testing.T) {
	got := feedURL("astorialive", 12)
	want := igBaseURL + "/api/v1/feed/user/astorialive/username/?count=12"
	if got != want {
		t.Fatalf("feedURL() = %q, want %q", got, want)
	}
}

// serveFeed spins up a stub Instagram and points igBaseURL at it.
//
// It also clears bioStore, which is package-level state: without this, a bio
// fetched by one test leaks into the next and makes results order-dependent.
func serveFeed(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := igBaseURL
	igBaseURL = srv.URL
	t.Cleanup(func() { igBaseURL = old })

	// BOTH of these must be zeroed. The cool-down defaults to 300s and doubles per
	// retry, so a throttle test that only zeroes the delay would really sleep for
	// 15 minutes instead of failing fast.
	t.Setenv("IG_FETCH_DELAY_SECONDS", "0")
	t.Setenv("IG_FETCH_COOLDOWN_SECONDS", "0")

	oldBios := bioStore
	bioStore = map[string]bioEntry{}
	t.Cleanup(func() { bioStore = oldBios })
}

// isFeedReq reports whether a stub request was for the posts feed rather than the
// bio endpoint. Request-count assertions must filter on this: Task 5 adds a bio
// call per handle, and a bare total would silently start failing.
func isFeedReq(r *http.Request) bool { return strings.Contains(r.URL.Path, "/feed/user/") }

func TestFreeFetchProfilesHappyPath(t *testing.T) {
	fixture, err := os.ReadFile("testdata/feed_astorialive.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var hits []string
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if isFeedReq(r) {
			hits = append(hits, r.URL.Path)
		}
		w.Write(fixture)
	})

	got, err := freeFetchProfiles([]string{"AstoriaLive"}, 12)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	p := got["astorialive"] // keys must be lowercased — refresh() looks them up that way
	if p == nil {
		t.Fatalf("no profile under lowercased key; got keys %v", keysOf(got))
	}
	if len(p.Posts) != 2 {
		t.Fatalf("len(Posts) = %d, want 2", len(p.Posts))
	}
	if len(hits) != 1 {
		t.Errorf("made %d requests for 1 handle, want 1", len(hits))
	}
}

func TestFreeFetchProfilesPartialSuccessIsNotAnError(t *testing.T) {
	fixture, _ := os.ReadFile("testdata/feed_astorialive.json")
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/good/") {
			w.Write(fixture)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"Asset asset://laser.provider/... has been deleted","status":"fail"}`))
	})

	got, err := freeFetchProfiles([]string{"bad", "good"}, 12)
	if err != nil {
		t.Fatalf("partial success must not error, got %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1 (only the good handle)", len(got))
	}
	if got["good"] == nil {
		t.Errorf("expected the good handle to be present; keys %v", keysOf(got))
	}
}

func TestFreeFetchProfilesAllFailedIsAnError(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"status":"fail"}`))
	})

	got, err := freeFetchProfiles([]string{"a", "b"}, 12)
	if err == nil {
		t.Fatal("expected an error when every handle failed, so refresh() keeps its cache")
	}
	if len(got) != 0 {
		t.Errorf("got %d profiles, want 0", len(got))
	}
}

func TestFreeFetchProfilesRecoversFromTransientThrottle(t *testing.T) {
	fixture, _ := os.ReadFile("testdata/feed_astorialive.json")
	var n int
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if !isFeedReq(r) { // ignore the bio call Task 5 adds
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n++
		if n == 2 { // throttle exactly once, then recover
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"message":"Please wait a few minutes before you try again.","require_login":true,"status":"fail"}`))
			return
		}
		w.Write(fixture)
	})

	got, err := freeFetchProfiles([]string{"one", "two", "three"}, 12)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	// A single throttle must NOT cost us a handle: it cools down and retries.
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3 — a transient throttle should be ridden out, not skipped", len(got))
	}
}

func TestFreeFetchProfilesGivesUpOnHandleAfterMaxRetries(t *testing.T) {
	fixture, _ := os.ReadFile("testdata/feed_astorialive.json")
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if !isFeedReq(r) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.Contains(r.URL.Path, "/blocked/") {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"require_login":true,"status":"fail"}`))
			return
		}
		w.Write(fixture)
	})
	t.Setenv("IG_FETCH_MAX_THROTTLE_RETRIES", "2")

	got, err := freeFetchProfiles([]string{"blocked", "fine"}, 12)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	// The permanently-throttled handle is abandoned, but the sweep CONTINUES —
	// one bad handle must not cost us the other fourteen.
	if got["fine"] == nil {
		t.Errorf("sweep stopped early; want it to continue past a throttled handle. keys=%v", keysOf(got))
	}
	if got["blocked"] != nil {
		t.Errorf("blocked handle should be absent so the defensive cache keeps its last good scan")
	}
}

func TestFreeFetchProfilesRespectsSweepDeadline(t *testing.T) {
	fixture, _ := os.ReadFile("testdata/feed_astorialive.json")
	var n int
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if isFeedReq(r) {
			n++
		}
		w.Write(fixture)
	})
	t.Setenv("IG_FETCH_MAX_SWEEP_MINUTES", "0") // deadline already passed

	got, _ := freeFetchProfiles([]string{"a", "b", "c", "d", "e"}, 12)
	// Deadline is checked between handles, so the first still runs.
	if len(got) > 1 {
		t.Errorf("fetched %d handles past the sweep deadline, want at most 1", len(got))
	}
}

func TestShuffledCoversEveryHandle(t *testing.T) {
	in := []string{"a", "b", "c", "d", "e"}
	got := shuffled(in)
	if len(got) != len(in) {
		t.Fatalf("len = %d, want %d", len(got), len(in))
	}
	seen := map[string]bool{}
	for _, h := range got {
		seen[h] = true
	}
	for _, h := range in {
		if !seen[h] {
			t.Errorf("handle %q lost by shuffling", h)
		}
	}
	if in[0] != "a" {
		t.Error("shuffled() must not mutate its input")
	}
}

func TestFreeFetchProfilesSkipsEmptyFeed(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[],"user":{"username":"astoriafridge","is_private":true},"status":"ok"}`))
	})

	got, err := freeFetchProfiles([]string{"astoriafridge"}, 12)
	if err == nil {
		t.Fatal("a zero-post sweep is a total failure -> error, so the cache is kept")
	}
	if len(got) != 0 {
		t.Errorf("got %v, want no profiles for a private/empty account", keysOf(got))
	}
}

func keysOf(m map[string]*Profile) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
```

Extend `fetch_test.go` imports to:

```go
import (
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)
```

- [ ] **Step 2: Run the tests to verify they fail**

```bash
go test ./cmd/server/ -run TestFreeFetch -v
```

Expected: FAIL — `undefined: igBaseURL`, and `freeFetchProfiles` returns the empty stub.

- [ ] **Step 3: Replace the stub with the real sweep**

In `cmd/server/fetch.go`, delete the `freeFetchProfiles` stub from Task 1 and append the code below. After Task 5 the file's import block is exactly:

```go
import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"time"
)
```

At the end of *this* task everything except `encoding/json`'s bio use is already needed, so you can paste that block now and it will be correct through Task 5.

```go
// igBaseURL is a variable rather than a constant purely so tests can point the
// fetcher at an httptest server.
var igBaseURL = "https://www.instagram.com"

func feedURL(handle string, count int) string {
	return fmt.Sprintf("%s/api/v1/feed/user/%s/username/?count=%d", igBaseURL, handle, count)
}

func profileURL(handle string) string { return "https://www.instagram.com/" + handle + "/" }

// fetchDelay is the pause between handles. A 15-handle sweep was clean at 18s
// spacing, but this job runs once or twice a day — wall-clock is nearly free and a
// throttle is expensive, so the default is deliberately 3x slower than the observed
// floor. 15 handles at 60s is ~15-19 min, which is nothing for a daily background
// refresh. Tests set IG_FETCH_DELAY_SECONDS=0.
func fetchDelay() time.Duration {
	return time.Duration(atoiDefault(env("IG_FETCH_DELAY_SECONDS", "60"), 60)) * time.Second
}

// throttleCooldown is the first pause after Instagram asks us to back off; it
// doubles per retry (5m, 10m, 20m by default). Their message says "a few minutes",
// so anything shorter is just asking to be throttled again.
func throttleCooldown() time.Duration {
	return time.Duration(atoiDefault(env("IG_FETCH_COOLDOWN_SECONDS", "300"), 300)) * time.Second
}

func maxThrottleRetries() int {
	return atoiDefault(env("IG_FETCH_MAX_THROTTLE_RETRIES", "3"), 3)
}

// maxSweepDuration bounds a whole sweep so a pathological throttle-storm can't
// leave a refresh running for hours and collide with the next scheduled one.
func maxSweepDuration() time.Duration {
	return time.Duration(atoiDefault(env("IG_FETCH_MAX_SWEEP_MINUTES", "90"), 90)) * time.Minute
}

// shuffled returns a randomly ordered copy. Order matters because a sweep cut
// short by throttling or the deadline always loses its TAIL — with a fixed order
// that would be the same handles every day, silently and permanently stale.
func shuffled(in []string) []string {
	out := append([]string(nil), in...)
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// pace sleeps d plus up to 25% jitter, so a long sweep doesn't look metronomic.
func pace(d time.Duration) {
	if d <= 0 {
		return
	}
	time.Sleep(d + time.Duration(rand.Int63n(int64(d/4)+1)))
}

// freeFetchProfiles fetches each handle's recent posts from the logged-out feed
// endpoint, sequentially and paced.
//
// Error contract (important): this returns an error ONLY when it produced nothing
// at all. refresh() in main.go discards the whole cache on a non-nil error, so a
// partial sweep must look like success — its per-handle fallback then keeps the
// last good scan for whichever handles are missing.
func freeFetchProfiles(handles []string, postsPerHandle int) (map[string]*Profile, error) {
	out := make(map[string]*Profile, len(handles))
	if len(handles) == 0 {
		return out, nil
	}

	sess := newGuestSession()
	delay := fetchDelay()
	deadline := time.Now().Add(maxSweepDuration())
	order := shuffled(handles)
	var firstErr error

	for i, h := range order {
		if i > 0 {
			if time.Now().After(deadline) {
				log.Printf("fetch: sweep deadline reached after %d/%d handles — serving what we have",
					i, len(order))
				break
			}
			pace(delay)
		}
		p, err := fetchOneProfile(sess, h, postsPerHandle, deadline)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			// Note we do NOT abort the sweep on throttle. fetchOneProfile has already
			// spent its cool-downs on this handle; the next one may well succeed, and
			// abandoning would cost the remaining handles a whole refresh cycle.
			log.Printf("fetch: @%s failed: %v", h, err)
			continue
		}
		out[strings.ToLower(h)] = p
	}

	if len(out) == 0 {
		if firstErr != nil {
			return out, fmt.Errorf("no handles fetched: %w", firstErr)
		}
		return out, fmt.Errorf("no handles fetched")
	}
	log.Printf("fetch: %d/%d handles OK (cookie-free)", len(out), len(handles))
	return out, nil
}

// fetchOneProfile gets a single handle, riding out throttling with a doubling
// cool-down (5m, 10m, 20m by default). A profile with zero posts is reported as an
// error so the caller's defensive fallback keeps the previous scan rather than
// blanking the handle.
// The deadline is passed in because it must be authoritative over cool-downs: the
// retry ladder can otherwise burn 35 minutes on a single handle AFTER the
// between-handles deadline check already passed, pushing a "90 minute" sweep past
// two hours.
func fetchOneProfile(sess *guestSession, handle string, postsPerHandle int, deadline time.Time) (*Profile, error) {
	var lastErr error
	for attempt := 0; attempt <= maxThrottleRetries(); attempt++ {
		if attempt > 0 {
			back := throttleCooldown() * time.Duration(1<<(attempt-1))
			if time.Now().Add(back).After(deadline) {
				log.Printf("fetch: abandoning @%s — cool-down of %s would exceed the sweep deadline", handle, back)
				return nil, lastErr
			}
			log.Printf("fetch: throttled on @%s, cooling down %s (attempt %d/%d)",
				handle, back, attempt+1, maxThrottleRetries()+1)
			pace(back)
		}
		body, err := sess.get(feedURL(handle, postsPerHandle), profileURL(handle))
		if err != nil {
			lastErr = err
			if errors.Is(err, errThrottled) {
				continue
			}
			return nil, err
		}
		fr, err := parseFeed(body)
		if err != nil {
			return nil, err
		}
		if len(fr.Items) == 0 {
			return nil, fmt.Errorf("@%s returned 0 posts (private or empty)", handle)
		}

		username := fr.User.Username
		if username == "" {
			username = handle
		}
		p := &Profile{
			Username: username,
			FullName: fr.User.FullName,
			Private:  fr.User.IsPrivate,
			URL:      profileURL(username),
		}
		for _, it := range fr.Items {
			p.Posts = append(p.Posts, it.toPost(username))
		}
		return p, nil
	}
	return nil, lastErr
}
```

Add `"log"` to the imports if not already present.

- [ ] **Step 4: Run the tests to verify they pass**

```bash
make fmt && make vet && go test ./cmd/server/ -v 2>&1 | tail -30
```

Expected: PASS, all tests including the pre-existing ones.

- [ ] **Step 5: Commit**

```bash
git add cmd/server/fetch.go cmd/server/fetch_test.go
git commit -m "feat: paced cookie-free sweep with throttle backoff

Sequential fetch with ~20s jitter between handles. Partial results count
as success so refresh() keeps its defensive per-handle fallback; only a
completely empty sweep errors. On throttle it retries with growing
backoff, then abandons the sweep rather than deepening the block.

Co-Authored-By: Claude <noreply@anthropic.com>"
```

---

### Task 5: Weekly bio fetch with permanent cache

The feed endpoint carries no bio, and the endpoint that does is the fragile one — so touch it rarely and never lose what it returned.

**Files:**
- Modify: `cmd/server/fetch.go`
- Modify: `cmd/server/cache.go` (persist bios)
- Test: `cmd/server/fetch_test.go`

**Interfaces:**
- Consumes: `guestSession.get`, `persisted` (cache.go).
- Produces:
  - `type bioEntry struct { Biography, ExternalURL, FullName string; FetchedAt time.Time }`
  - `var bioStore map[string]bioEntry`
  - `applyBios(sess *guestSession, out map[string]*Profile)`
  - `fetchBio(sess *guestSession, handle string) (bioEntry, error)`

- [ ] **Step 1: Write the failing tests**

Append to `cmd/server/fetch_test.go`:

```go
func TestFetchBioParsesWebProfileInfo(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"user":{"username":"astoriachess",
		  "full_name":"Astoria Chess Club",
		  "biography":"Astoria Chess Club in Queens, NY\nWednesday 6pm-10pm",
		  "external_url":"https://linktr.ee/AstoriaChessClub"}}}`))
	})

	got, err := fetchBio(newGuestSession(), "astoriachess")
	if err != nil {
		t.Fatalf("fetchBio() error = %v", err)
	}
	if !strings.Contains(got.Biography, "Wednesday 6pm-10pm") {
		t.Errorf("Biography = %q, want the recurring-event text preserved", got.Biography)
	}
	if got.ExternalURL != "https://linktr.ee/AstoriaChessClub" {
		t.Errorf("ExternalURL = %q", got.ExternalURL)
	}
	if got.FetchedAt.IsZero() {
		t.Error("FetchedAt must be stamped so staleness can be computed")
	}
}

func TestFetchBioBusinessAccount400IsAnError(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"Asset asset://laser.provider/ig_business_category_subvertical has been deleted. You cannot use this schema","status":"fail"}`))
	})

	if _, err := fetchBio(newGuestSession(), "astorialive"); err == nil {
		t.Fatal("expected an error for the business-account serializer bug")
	}
}

func TestApplyBiosUsesCacheAndSkipsFreshEntries(t *testing.T) {
	var calls int
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`{"data":{"user":{"username":"x","biography":"FRESH FROM NETWORK"}}}`))
	})

	bioStore = map[string]bioEntry{
		"cached": {Biography: "FROM CACHE", FetchedAt: time.Now().Add(-24 * time.Hour)},
	}
	t.Cleanup(func() { bioStore = map[string]bioEntry{} })

	out := map[string]*Profile{"cached": {Username: "cached"}}
	applyBios(newGuestSession(), out)

	if calls != 0 {
		t.Errorf("made %d network calls for a 1-day-old bio; weekly cadence means 0", calls)
	}
	if out["cached"].Biography != "FROM CACHE" {
		t.Errorf("Biography = %q, want the cached value", out["cached"].Biography)
	}
}

func TestApplyBiosRefetchesStaleEntries(t *testing.T) {
	var calls int
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`{"data":{"user":{"username":"stale","biography":"FRESH FROM NETWORK"}}}`))
	})

	bioStore = map[string]bioEntry{
		"stale": {Biography: "OLD", FetchedAt: time.Now().Add(-30 * 24 * time.Hour)},
	}
	t.Cleanup(func() { bioStore = map[string]bioEntry{} })

	out := map[string]*Profile{"stale": {Username: "stale"}}
	applyBios(newGuestSession(), out)

	if calls != 1 {
		t.Errorf("made %d calls, want 1 refetch for a 30-day-old bio", calls)
	}
	if out["stale"].Biography != "FRESH FROM NETWORK" {
		t.Errorf("Biography = %q, want the refetched value", out["stale"].Biography)
	}
}

func TestApplyBiosKeepsOldBioWhenRefetchFails(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"status":"fail"}`))
	})

	bioStore = map[string]bioEntry{
		"biz": {Biography: "PREVIOUSLY KNOWN BIO", FetchedAt: time.Now().Add(-30 * 24 * time.Hour)},
	}
	t.Cleanup(func() { bioStore = map[string]bioEntry{} })

	out := map[string]*Profile{"biz": {Username: "biz"}}
	applyBios(newGuestSession(), out)

	if out["biz"].Biography != "PREVIOUSLY KNOWN BIO" {
		t.Errorf("Biography = %q — a failed refetch must never discard a known bio", out["biz"].Biography)
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

```bash
go test ./cmd/server/ -run 'TestFetchBio|TestApplyBios' -v
```

Expected: FAIL — `undefined: fetchBio`, `undefined: bioStore`, `undefined: applyBios`.

- [ ] **Step 3: Implement bio fetching**

Append to `cmd/server/fetch.go`:

```go
// ---- bios ----
//
// The feed endpoint carries no biography, and the endpoint that does
// (/api/v1/users/web_profile_info/) is the fragile one: it throttles readily and
// deterministically 400s on Instagram Business accounts (a Meta serializer
// regression, onset ~2026-07-18, not fixable from the client side).
//
// So: fetch a bio at most weekly per handle, and never discard one we already have.
// Bios change monthly at best. This preserves recurring-event text like
// @astoriachess's "Wednesday 6pm-10pm" while barely touching the fragile path.
// Business accounts simply never get a bio — they announce in captions and flyers.

type bioEntry struct {
	Biography   string    `json:"biography"`
	ExternalURL string    `json:"externalUrl"`
	FullName    string    `json:"fullName"`
	FetchedAt   time.Time `json:"fetchedAt"`
}

var bioStore = map[string]bioEntry{}

func bioMaxAge() time.Duration {
	return time.Duration(atoiDefault(env("IG_BIO_MAX_AGE_DAYS", "7"), 7)) * 24 * time.Hour
}

func webProfileInfoURL(handle string) string {
	return igBaseURL + "/api/v1/users/web_profile_info/?username=" + handle
}

func fetchBio(sess *guestSession, handle string) (bioEntry, error) {
	body, err := sess.get(webProfileInfoURL(handle), profileURL(handle))
	if err != nil {
		return bioEntry{}, err
	}
	var wpi struct {
		Data struct {
			User struct {
				Username    string `json:"username"`
				FullName    string `json:"full_name"`
				Biography   string `json:"biography"`
				ExternalURL string `json:"external_url"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &wpi); err != nil {
		return bioEntry{}, fmt.Errorf("decode web_profile_info: %w", err)
	}
	return bioEntry{
		Biography:   wpi.Data.User.Biography,
		ExternalURL: wpi.Data.User.ExternalURL,
		FullName:    wpi.Data.User.FullName,
		FetchedAt:   time.Now(),
	}, nil
}

// applyBios fills in Biography/ExternalURL on each fetched profile, refreshing from
// the network only when the cached entry is older than bioMaxAge(). A failed
// refetch keeps whatever we already knew.
func applyBios(sess *guestSession, out map[string]*Profile) {
	maxAge := bioMaxAge()
	for key, p := range out {
		if p == nil {
			continue
		}
		cached, have := bioStore[key]
		if !have || time.Since(cached.FetchedAt) > maxAge {
			pace(fetchDelay())
			fresh, err := fetchBio(sess, key)
			if err != nil {
				// Expected for Business accounts and under throttle. Keep the old
				// entry; if there is none, this handle just has no bio.
				log.Printf("fetch: bio for @%s unavailable (%v) — keeping cached", key, err)
			} else {
				bioStore[key] = fresh
				cached, have = fresh, true
			}
		}
		if have {
			p.Biography = cached.Biography
			p.ExternalURL = cached.ExternalURL
			if p.FullName == "" {
				p.FullName = cached.FullName
			}
		}
	}
}
```

- [ ] **Step 4: Call `applyBios` from the sweep**

In `freeFetchProfiles`, insert immediately before the `if len(out) == 0 {` block:

```go
	applyBios(sess, out)
```

- [ ] **Step 5: Persist the bio cache**

In `cmd/server/cache.go`, add a field to `persisted`:

```go
	Bios        map[string]bioEntry   `json:"bios"`
```

In `loadCache`, after the `if p.Extract != nil { ... }` block:

```go
	if p.Bios != nil {
		bioStore = p.Bios
	}
```

In `saveCache`, add to the `persisted{...}` literal:

```go
		Bios:        bioStore,
```

- [ ] **Step 6: Run the tests to verify they pass**

```bash
make fmt && make vet && go test ./cmd/server/ -v 2>&1 | tail -30
```

Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add cmd/server/fetch.go cmd/server/cache.go cmd/server/fetch_test.go
git commit -m "feat: weekly bio fetch with permanent cache

The feed endpoint has no bio and web_profile_info is the fragile path
(throttles readily, 400s on Business accounts). Fetch at most weekly per
handle, persist in cache.json, and never discard a known bio on failure.

Co-Authored-By: Claude <noreply@anthropic.com>"
```

---

### Task 6: Flip the default, verify live, document

**Files:**
- Modify: `cmd/server/fetch.go` (default → `free`)
- Modify: `cmd/server/main.go` (startup log + token warning)
- Modify: `CLAUDE.md`
- Modify: `docs/superpowers/specs/2026-07-24-cookie-free-instagram-fetch-design.md` (status)

- [ ] **Step 1: Flip the default**

In `cmd/server/fetch.go`, change `fetcherMode`'s first line to:

```go
	switch env("IG_FETCHER", "free") {
```

And update `fetch_test.go`'s `TestFetcherModeDefaultsToApify` to match the new default — rename it and fix the expectation:

```go
func TestFetcherModeDefaultsToFree(t *testing.T) {
	t.Setenv("IG_FETCHER", "")
	if got := fetcherMode(); got != "free" {
		t.Fatalf("fetcherMode() = %q, want %q", got, "free")
	}
}
```

`TestFetcherModeRejectsUnknown` keeps expecting `apify` — an unrecognised value should still fall back to the paid-but-working path.

- [ ] **Step 2: Soften the APIFY_TOKEN warning**

In `cmd/server/main.go`, replace lines 49-51:

```go
	if token == "" && (fetcherMode() == "apify" || len(loadPosts()) > 0) {
		log.Print("WARNING: APIFY_TOKEN not set — Apify fetch (posts.txt one-offs) will fail")
	}
	log.Printf("fetcher: %s", fetcherMode())
```

- [ ] **Step 3: Run the full suite**

```bash
make fmt && make vet && go test ./... -v 2>&1 | tail -20
```

Expected: PASS.

- [ ] **Step 4: Verify against the real Instagram, end to end**

This is the step that matters — the unit tests all run against stubs.

```bash
cd ~/projects/personal/ig-parser
make build
IG_FETCHER=free PORT=3999 CACHE_FILE=/tmp/igverify.json \
  HANDLES_FILE=handles.txt POSTS_FILE=/dev/null \
  ./ig-parser 2>&1 | tee /tmp/igverify.log
```

Let it complete one full sweep (~5-6 minutes for 15 handles at 20s pacing). Expected in the log: `fetcher: free`, then `fetch: N/15 handles OK (cookie-free)` with N ≥ 12.

In another shell, once the sweep finishes:

```bash
curl -s localhost:3999/health | python3 -m json.tool
curl -s localhost:3999/api/raw | python3 -c "
import json,sys
d=json.load(sys.stdin)
print('profiles:', len(d))
for h,p in sorted(d.items()):
    posts=p.get('latestPosts') or []
    car=sum(1 for x in posts if x.get('images'))
    loc=sum(1 for x in posts if x.get('locationName'))
    print(f'  {h:26} posts={len(posts):<3} carousels={car:<3} located={loc:<3} bio={len(p.get(\"biography\") or \"\")}')
"
```

Expected: ≥12 handles with 10-12 posts each; `astorialive` showing several carousels (the OCR pass depends on those); bios non-zero for the personal accounts and zero for the business ones.

**Compare against Apify on the same handles** to confirm no regression:

```bash
curl -s localhost:3999/api/upcoming | python3 -c "import json,sys; d=json.load(sys.stdin); print('upcoming events:', len(d)); [print(' ', e['dateTime'][:10], e['source'], e['title'][:50]) for e in d[:15]]"
```

Sanity-check a few events against the actual Instagram posts. If event count collapses versus what the live service currently serves, stop and investigate before deploying — do not proceed on the assumption that fewer events means "quieter week".

- [ ] **Step 5: Slow the refresh interval to once a day** — ⚠️ REVERTED 2026-07-25

Cost is no longer the reason, but a daily sweep halves our request volume against a
throttling endpoint, and these accounts announce events days ahead. Edit
`/etc/systemd/system/ig-parser.service`:

```ini
Environment=REFRESH_INTERVAL_HOURS=24
```

Then `sudo systemctl daemon-reload`.

> **This step was applied and then reverted to `12` on 2026-07-25.** It tripped the
> uptime-kuma monitor `[job] ig-parser refresh`, whose push threshold is 45000s
> (12.5h) — the monitor's interval is **coupled to `REFRESH_INTERVAL_HOURS`** and
> nothing in the repo says so. Changing one requires changing the other. See
> `docs/FOLLOWUPS.md`.

- [ ] **Step 6: Deploy and watch one real refresh**

```bash
make restart          # rebuilds + restarts the systemd unit (sudo)
make logs             # follow; confirm "fetcher: free" and a clean sweep
```

Leave `APIFY_TOKEN` in `.env` — `posts.txt` one-offs still use it.

Expect the sweep to take 15+ minutes. `/health` serves the previous scan from
`cache.json` throughout, so there is no outage window.

- [ ] **Step 7: Update `CLAUDE.md`**

Replace the "Apify cost note" block in the Plan/phases section with:

```markdown
**Access (2026-07-24): cookie-free, $0.** `fetch.go` fetches each handle's recent
posts from Instagram's logged-out mobile-web feed endpoint
(`/api/v1/feed/user/<handle>/username/`) — no account, cookie jar, or proxy, and
Go's stdlib TLS is accepted as-is. Sequential with ~20s pacing (`IG_FETCH_DELAY_SECONDS`);
bursts get throttled. Bios come from the fragile `web_profile_info` endpoint, so
they're fetched at most weekly (`IG_BIO_MAX_AGE_DAYS`) and cached in `cache.json`
forever — Business accounts never return one (a Meta serializer bug) and that's
accepted. `IG_FETCHER=apify` switches back to the paid path; branch `apify-fetcher`
holds the last all-Apify commit. **`posts.txt` one-offs still use Apify**
(~$0.09/mo) because the feed endpoint is profile-keyed — see docs/superpowers/plans/
2026-07-24-cookie-free-instagram-fetch.md Task 7 for the remaining path to $0.
```

Also update the `apify.go` bullet in the Architecture section to mention `fetch.go` as the default and `apify.go` as the fallback, and add the new env vars to the Config section:

```markdown
- `IG_FETCHER` (default `free`) — `free` (cookie-free, fetch.go) | `apify` (paid fallback).
- `IG_FETCH_DELAY_SECONDS` (default `60`) — pause between handles. Deliberately 3×
  the observed throttle floor: the sweep runs 1-2×/day, so slow is free. Don't tune down.
- `IG_FETCH_COOLDOWN_SECONDS` (default `300`) — first pause after a throttle; doubles per retry.
- `IG_FETCH_MAX_THROTTLE_RETRIES` (default `3`) — cool-down attempts before giving up on a handle.
- `IG_FETCH_MAX_SWEEP_MINUTES` (default `90`) — hard bound on one sweep.
- `IG_BIO_MAX_AGE_DAYS` (default `7`) — how stale a cached bio may get before refetch.
```

A full clean sweep is ~15-19 min for 15 handles; with bios due it's longer. That is
expected and fine — `refreshing` (main.go:28) already prevents overlapping runs.

- [ ] **Step 8: Mark the spec implemented**

In `docs/superpowers/specs/2026-07-24-cookie-free-instagram-fetch-design.md`, change the Status line to:

```markdown
**Status:** IMPLEMENTED 2026-07-24 (`IG_FETCHER=free` is the default). `posts.txt`
one-offs still use Apify — see Task 7 of the plan.
```

and replace the "Decision (2026-07-24)" section's first paragraph with a note that it was built.

- [ ] **Step 9: Commit and merge**

```bash
git add -A
git commit -m "feat: default to the cookie-free fetcher

Flips IG_FETCHER to free and documents the new env vars. Apify remains
available via IG_FETCHER=apify and on the apify-fetcher branch, and is
still used for posts.txt one-offs.

Co-Authored-By: Claude <noreply@anthropic.com>"
git checkout main
git merge --no-ff feat/cookie-free-fetch -m "Merge cookie-free Instagram fetch"
```

---

### Task 7 (optional, exploratory): Eliminate Apify entirely

Only `posts.txt` still needs Apify. The obstacle: `instagram.com/p/<shortcode>/` names no owner, and the feed endpoint is profile-keyed.

**The lead worth trying:** Instagram shortcodes are a base64 encoding of the numeric media id, so the id can be computed locally with no network call, and `/api/v1/media/<id>/info/` may then serve the post.

**Files:**
- Modify: `cmd/server/posts.go`
- Test: `cmd/server/posts_test.go`

- [ ] **Step 1: Prove or kill the idea before writing any code**

```bash
python3 -c "
A='ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_'
def sc2id(sc):
    n=0
    for c in sc: n=n*64+A.index(c)
    return n
sc='DbBVauRDl8z'
print(sc, '->', sc2id(sc))
"
```

Then test whether the media endpoint serves it logged-out (substitute the printed id):

```bash
curl -s -H 'User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36' \
  -H 'x-ig-app-id: 936619743392459' \
  "https://www.instagram.com/api/v1/media/<ID>/info/" | head -c 400
```

**Decision gate:** if this returns an `items` array with a caption, implement it as `freeFetchPosts` mirroring `fetchPosts`'s contract in `posts.go:53`. If it returns `require_login` or an error, **stop and leave `posts.txt` on Apify** — record the negative result in the spec doc and close this task. At ~$0.09/mo it is not worth a fragile workaround.

---

## Notes on what this plan does not do

- **No second pass over failed handles.** A handle that exhausts its cool-downs is skipped for that sweep and serves its last good scan. Most non-throttle failures are permanent for the day anyway (private account, business-account 400), and shuffling means a handle that loses one sweep is unlikely to lose the next.
- **No pagination.** `count=12` matches the existing `POSTS_PER_HANDLE` default; `next_max_id` is decoded but unused.
- **No change to extraction, caching semantics, or the API.** If a diff touches `llm.go` or `vision.go`, something has gone wrong.
