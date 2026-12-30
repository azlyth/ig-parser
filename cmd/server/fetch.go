package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"time"
)

// The cookie-free fetcher. Instagram has no public read API for other people's
// accounts, and since 2026-09-03 its logged-out JSON endpoints answer
// require_login to everyone. What still works is the HTML a browser navigation
// gets: a profile page embeds the account's latest ~12 posts and bio, and a post
// page embeds that post's full media node (timestamp, location, carousel
// slides). See page.go for the request shape that makes Instagram include the
// data, and docs/superpowers/specs/2026-07-24-cookie-free-instagram-fetch-design.md
// for the history of this path.
//
// Cost model: one profile page per handle per sweep, plus one post page per post
// we haven't seen before. Posts already in the last good scan reuse their
// timestamp/location/slides from the cache, so a steady-state sweep is ~20
// profile pages and a handful of post pages.

// fetcherMode reports which access implementation to use: "free" (fetch.go) or
// "apify" (apify.go). Unknown values fall back to "apify" — the paid path is the
// conservative default, so a typo degrades to "still works, costs money" rather
// than "silently stops fetching".
func fetcherMode() string {
	switch env("IG_FETCHER", "free") {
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

// igBaseURL is a variable rather than a constant purely so tests can point the
// fetcher at an httptest server.
var igBaseURL = "https://www.instagram.com"

func profilePageURL(handle string) string { return igBaseURL + "/" + handle + "/" }
func postPageURL(code string) string      { return igBaseURL + "/p/" + code + "/" }

// profileURL is the canonical public URL recorded on the Profile (not the fetch
// URL — tests point igBaseURL elsewhere but the served data must still link to
// instagram.com).
func profileURL(handle string) string { return "https://www.instagram.com/" + handle + "/" }

// fetchDelay is the pause between handles. This job runs once or twice a day —
// wall-clock is nearly free and a throttle is expensive, so the default is
// deliberately slow. Tests set IG_FETCH_DELAY_SECONDS=0.
func fetchDelay() time.Duration {
	return time.Duration(atoiDefault(env("IG_FETCH_DELAY_SECONDS", "60"), 60)) * time.Second
}

// postDelay is the pause before each post-page fetch. Shorter than fetchDelay
// because a steady-state sweep only fetches a few new posts, but never zero in
// production: 12 back-to-back page loads is exactly the burst shape that gets
// throttled.
func postDelay() time.Duration {
	return time.Duration(atoiDefault(env("IG_FETCH_POST_DELAY_SECONDS", "15"), 15)) * time.Second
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

// freeFetchProfiles fetches each handle's profile page, sequentially and paced,
// then fills in post details from post pages (or the cache).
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

	log.Printf("fetch: sweep starting — %d handles, ~%s apart (expect roughly %s of near-silence)",
		len(order), delay, delay*time.Duration(len(order)))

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
		if p == nil {
			// Defensive only: fetchOneProfile's loop returns (nil, nil) if its retry
			// range never executes (e.g. IG_FETCH_MAX_THROTTLE_RETRIES set negative),
			// leaving lastErr nil too. Never let a nil profile into the map — refresh()
			// treats a missing key the same as "not fetched" and falls back cleanly.
			log.Printf("fetch: @%s returned no profile and no error — treating as a miss", h)
			continue
		}
		out[strings.ToLower(h)] = p
		log.Printf("fetch: [%d/%d] @%s OK — %d posts", i+1, len(order), h, len(p.Posts))
	}

	applyBios(out)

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
// cool-down (5m, 10m, 20m by default). A profile page with no embedded posts is
// reported as an error — without retrying, since that's not a throttle — so the
// caller's defensive fallback keeps the previous scan rather than blanking the
// handle.
//
// deadline is the sweep's overall bound (see maxSweepDuration). It takes priority
// over the retry ladder: a cool-down that would sleep past the deadline is skipped
// entirely rather than run.
func fetchOneProfile(sess *guestSession, handle string, postsPerHandle int, deadline time.Time) (*Profile, error) {
	var lastErr error
	for attempt := 0; attempt <= maxThrottleRetries(); attempt++ {
		if attempt > 0 {
			back := throttleCooldown() * time.Duration(1<<(attempt-1))
			if time.Now().Add(back).After(deadline) {
				log.Printf("fetch: abandoning @%s — cool-down of %s would exceed the sweep deadline",
					handle, back)
				return nil, lastErr
			}
			log.Printf("fetch: throttled on @%s, cooling down %s (attempt %d/%d)",
				handle, back, attempt+1, maxThrottleRetries()+1)
			pace(back)
		}
		body, err := sess.getPage(profilePageURL(handle))
		if err != nil {
			lastErr = err
			if errors.Is(err, errThrottled) {
				continue
			}
			return nil, err
		}
		pp, err := parseProfilePage(body)
		if err != nil {
			return nil, fmt.Errorf("@%s: %w", handle, err)
		}
		if len(pp.Items) == 0 {
			return nil, fmt.Errorf("@%s returned 0 posts (private or empty)", handle)
		}

		username := pp.User.Username
		if username == "" {
			username = strings.ToLower(handle)
		}
		p := &Profile{
			Username:    username,
			FullName:    pp.User.FullName,
			Biography:   pp.User.Biography,
			ExternalURL: pp.User.ExternalURL,
			Private:     pp.User.IsPrivate,
			URL:         profileURL(username),
		}
		items := pp.Items
		if postsPerHandle > 0 && len(items) > postsPerHandle {
			items = items[:postsPerHandle]
		}
		p.Posts = fillPostDetails(sess, handle, username, items, deadline)
		return p, nil
	}
	return nil, lastErr
}

// fillPostDetails turns profile-page items into Posts, sourcing the fields a
// profile page doesn't carry (taken_at, location, carousel slides) from the
// last good scan when the post is already known, else from the post's own page.
// Any failure degrades to the profile-page data alone (pk-derived timestamp,
// cover image only) — a post is never dropped for lack of details.
func fillPostDetails(sess *guestSession, handle, username string, items []igItem, deadline time.Time) []Post {
	posts := make([]Post, 0, len(items))
	postsThrottled := false
	for _, it := range items {
		post := it.toPost(username)
		if known, ok := knownPost(handle, it.Code); ok {
			// Captions and the cover come fresh from the profile page (CDN URLs
			// expire); everything only a post page knows is carried over.
			post.Timestamp = known.Timestamp
			post.LocationName = known.LocationName
			post.Images = known.Images
			if known.Type != "" {
				post.Type = known.Type
			}
			posts = append(posts, post)
			continue
		}
		if postsThrottled || time.Now().After(deadline) {
			posts = append(posts, post)
			continue
		}
		pace(postDelay())
		body, err := sess.getPage(postPageURL(it.Code))
		if err != nil {
			if errors.Is(err, errThrottled) {
				// Don't turn one throttle into twelve. The rest of this handle's
				// new posts ride on pk timestamps; the next sweep fills them in.
				log.Printf("fetch: @%s post %s throttled — skipping remaining post pages this handle", handle, it.Code)
				postsThrottled = true
			} else {
				log.Printf("fetch: @%s post %s page failed (%v) — keeping profile-page data", handle, it.Code, err)
			}
			posts = append(posts, post)
			continue
		}
		full, err := parsePostPage(body)
		if err != nil {
			log.Printf("fetch: @%s post %s page unparseable (%v) — keeping profile-page data", handle, it.Code, err)
			posts = append(posts, post)
			continue
		}
		detailed := full.toPost(username)
		if detailed.Caption == "" {
			detailed.Caption = post.Caption
		}
		if detailed.DisplayURL == "" {
			detailed.DisplayURL = post.DisplayURL
		}
		if detailed.Timestamp == "" {
			detailed.Timestamp = post.Timestamp
		}
		posts = append(posts, detailed)
	}
	return posts
}

// knownPost looks a shortcode up in the last good scan for handle. The cache is
// keyed by the handle as listed (any case) while the fetcher lowercases, so
// both spellings are tried.
func knownPost(handle, code string) (Post, bool) {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	prev := cache.RawByHandle[handle]
	if prev == nil {
		prev = cache.RawByHandle[strings.ToLower(handle)]
	}
	if prev == nil {
		for k, p := range cache.RawByHandle {
			if strings.EqualFold(k, handle) {
				prev = p
				break
			}
		}
	}
	if prev == nil {
		return Post{}, false
	}
	for _, p := range prev.Posts {
		if p.ShortCode == code && p.Timestamp != "" {
			return p, true
		}
	}
	return Post{}, false
}

// ---- Instagram media shapes ----
//
// igItem is the media node as embedded in page JSON. A profile page's timeline
// carries the light shape (code, pk, caption, media_type as a string,
// display_uri); a post page carries the full one (taken_at, location,
// image_versions2, carousel_media). Only the fields we consume are declared.

type igItem struct {
	Code           string           `json:"code"` // the shortcode
	PK             string           `json:"pk"`   // media id; encodes the mint time (see pkTimestamp)
	TakenAt        int64            `json:"taken_at"`
	MediaType      flexInt          `json:"media_type"`  // 1 image, 2 video, 8 carousel
	DisplayURI     string           `json:"display_uri"` // cover image on profile-page items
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

// toPost converts one media node into our Post. fallbackOwner is used when the
// node carries no owner of its own (profile-page items don't — every item there
// already belongs to the requested profile).
func (it igItem) toPost(fallbackOwner string) Post {
	owner := it.User.Username
	if owner == "" {
		owner = fallbackOwner
	}

	p := Post{
		ShortCode:     it.Code,
		URL:           "https://www.instagram.com/p/" + it.Code + "/",
		Type:          mediaTypeName(int(it.MediaType)),
		DisplayURL:    it.ImageVersions2.best(),
		OwnerUsername: owner,
	}
	if p.DisplayURL == "" {
		p.DisplayURL = it.DisplayURI
	}
	switch {
	case it.TakenAt > 0:
		p.Timestamp = time.Unix(it.TakenAt, 0).UTC().Format(time.RFC3339)
	case it.PK != "":
		if ts := pkTimestamp(it.PK); !ts.IsZero() {
			p.Timestamp = ts.Format(time.RFC3339)
		}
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

// ---- bios ----
//
// Bios ride along on the profile page now, so there is no separate fetch. What
// remains is reconciliation with the persisted bioStore (cache.json): a bio the
// page gave us replaces the stored one; a page with no bio (Business accounts,
// schema drift) never clobbers a bio we already know.

type bioEntry struct {
	Biography   string    `json:"biography"`
	ExternalURL string    `json:"externalUrl"`
	FullName    string    `json:"fullName"`
	FetchedAt   time.Time `json:"fetchedAt"`
}

var bioStore = map[string]bioEntry{}

func applyBios(out map[string]*Profile) {
	for key, p := range out {
		if p == nil {
			continue
		}
		cached, have := bioStore[key]
		if p.Biography != "" {
			bioStore[key] = bioEntry{
				Biography:   p.Biography,
				ExternalURL: p.ExternalURL,
				FullName:    p.FullName,
				FetchedAt:   time.Now(),
			}
			if p.FullName == "" && have {
				p.FullName = cached.FullName
			}
			continue
		}
		if !have {
			continue
		}
		p.Biography = cached.Biography
		if p.ExternalURL == "" {
			p.ExternalURL = cached.ExternalURL
		}
		if p.FullName == "" {
			p.FullName = cached.FullName
		}
	}
}
