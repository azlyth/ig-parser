package main

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

// A posts.txt one-off is read from its own page: caption, timestamp, slides and
// the owner all come from there, with no profile fetch and no outside service.
func TestFetchPostsReadsPostPages(t *testing.T) {
	carousel := readFixture(t, "post_carousel_Dc4K16zEUA8.html")
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/p/Dc4K16zEUA8/" {
			w.Write(carousel)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	posts := fetchPosts([]string{"gone404", "Dc4K16zEUA8"})
	if len(posts) != 1 {
		t.Fatalf("len(posts) = %d, want 1 (the missing post is skipped, not fatal)", len(posts))
	}
	p := posts[0]
	if p.ShortCode != "Dc4K16zEUA8" || p.OwnerUsername != "thebonniebar" {
		t.Errorf("post = %s by %q", p.ShortCode, p.OwnerUsername)
	}
	if p.Timestamp == "" || p.Caption == "" || len(p.Images) != 2 {
		t.Errorf("timestamp=%q caption-empty=%v slides=%d", p.Timestamp, p.Caption == "", len(p.Images))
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

// TestItemToPostProfileItemFallsBackToDisplayURIAndPK covers the lighter item
// shape a PROFILE page embeds: no image_versions2 (only display_uri) and no
// taken_at (only pk). The cover must still land in DisplayURL and the
// timestamp must be derived from the pk rather than reading as 1970.
func TestItemToPostProfileItemFallsBackToDisplayURIAndPK(t *testing.T) {
	it := igItem{Code: "DctKcq3RvVx", PK: "3975879996673029489", MediaType: 1, DisplayURI: "https://cdn/cover.jpg"}
	p := it.toPost("thebonniebar")
	if p.DisplayURL != "https://cdn/cover.jpg" {
		t.Errorf("DisplayURL = %q, want display_uri", p.DisplayURL)
	}
	if !strings.HasPrefix(p.Timestamp, "2026-08-31") {
		t.Errorf("Timestamp = %q, want the pk-derived date 2026-08-31", p.Timestamp)
	}
}

// serveFeed spins up a stub Instagram and points igBaseURL at it.
//
// It also clears bioStore and the raw cache, which are package-level state:
// without this, state from one test leaks into the next and makes results
// order-dependent.
func serveFeed(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := igBaseURL
	igBaseURL = srv.URL
	t.Cleanup(func() { igBaseURL = old })

	// ALL of these must be zeroed. The cool-down defaults to 300s and doubles per
	// retry, so a throttle test that only zeroes the delay would really sleep for
	// 15 minutes instead of failing fast.
	t.Setenv("IG_FETCH_DELAY_SECONDS", "0")
	t.Setenv("IG_FETCH_POST_DELAY_SECONDS", "0")
	t.Setenv("IG_FETCH_COOLDOWN_SECONDS", "0")

	oldBios := bioStore
	bioStore = map[string]bioEntry{}
	t.Cleanup(func() { bioStore = oldBios })

	cacheMu.Lock()
	oldRaw := cache.RawByHandle
	cache.RawByHandle = map[string]*Profile{}
	cacheMu.Unlock()
	t.Cleanup(func() {
		cacheMu.Lock()
		cache.RawByHandle = oldRaw
		cacheMu.Unlock()
	})
}

// isProfileReq / isPostReq classify stub requests. Request-count assertions
// must filter on these: a cold sweep makes one profile request plus one post
// page per post it hasn't seen before.
func isProfileReq(r *http.Request) bool { return !strings.HasPrefix(r.URL.Path, "/p/") }
func isPostReq(r *http.Request) bool    { return strings.HasPrefix(r.URL.Path, "/p/") }

// serveBonnie is the standard stub: every profile is thebonniebar's page and
// every post page is the matching fixture (the carousel for Dc4K16zEUA8, the
// single image for everything else). Returns the request tallies.
func serveBonnie(t *testing.T, override func(w http.ResponseWriter, r *http.Request) bool) (profiles, posts *int) {
	t.Helper()
	profile := readFixture(t, "profile_thebonniebar.html")
	carousel := readFixture(t, "post_carousel_Dc4K16zEUA8.html")
	single := readFixture(t, "post_single_DctKcq3RvVx.html")
	profiles, posts = new(int), new(int)
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if override != nil && override(w, r) {
			return
		}
		if isPostReq(r) {
			*posts++
			if strings.Contains(r.URL.Path, "Dc4K16zEUA8") {
				w.Write(carousel)
			} else {
				w.Write(single)
			}
			return
		}
		*profiles++
		w.Write(profile)
	})
	return profiles, posts
}

func TestFreeFetchProfilesHappyPath(t *testing.T) {
	profiles, posts := serveBonnie(t, nil)

	got, err := freeFetchProfiles([]string{"TheBonnieBar"}, 12)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	p := got["thebonniebar"] // keys must be lowercased — refresh() looks them up that way
	if p == nil {
		t.Fatalf("no profile under lowercased key; got keys %v", keysOf(got))
	}
	if len(p.Posts) != 12 {
		t.Fatalf("len(Posts) = %d, want 12", len(p.Posts))
	}
	if *profiles != 1 {
		t.Errorf("made %d profile requests for 1 handle, want 1", *profiles)
	}
	if *posts != 12 {
		t.Errorf("made %d post-page requests on a cold cache, want 12 (one per unseen post)", *posts)
	}
	if !strings.Contains(p.Biography, "Trivia Tuesdays") {
		t.Errorf("Biography = %q, want the bio from the profile page", p.Biography)
	}
	if p.Username != "thebonniebar" {
		t.Errorf("Username = %q", p.Username)
	}
	var car *Post
	for i := range p.Posts {
		if p.Posts[i].ShortCode == "Dc4K16zEUA8" {
			car = &p.Posts[i]
		}
	}
	if car == nil {
		t.Fatal("carousel post missing")
	}
	if len(car.Images) != 2 {
		t.Errorf("carousel Images = %d slides, want 2 from the post page", len(car.Images))
	}
	if want := time.Unix(1788551102, 0).UTC().Format(time.RFC3339); car.Timestamp != want {
		t.Errorf("carousel Timestamp = %q, want the post page's taken_at %q", car.Timestamp, want)
	}
	if car.Type != "Sidecar" {
		t.Errorf("carousel Type = %q, want Sidecar", car.Type)
	}
}

func TestFreeFetchProfilesReusesKnownPostDetails(t *testing.T) {
	profiles, posts := serveBonnie(t, nil)

	// Everything but the carousel is already known from the last good scan,
	// with details that only a post page provides.
	pp, _ := parseProfilePage(readFixture(t, "profile_thebonniebar.html"))
	prev := &Profile{Username: "thebonniebar"}
	for _, it := range pp.Items {
		if it.Code == "Dc4K16zEUA8" {
			continue
		}
		prev.Posts = append(prev.Posts, Post{
			ShortCode: it.Code, Timestamp: "2026-01-01T00:00:00Z", LocationName: "KNOWN",
			Images: []string{"https://cdn/expired-slide.jpg"}, DisplayURL: "https://cdn/expired-cover.jpg",
		})
	}
	cacheMu.Lock()
	cache.RawByHandle["thebonniebar"] = prev
	cacheMu.Unlock()

	got, err := freeFetchProfiles([]string{"thebonniebar"}, 12)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	if *profiles != 1 || *posts != 1 {
		t.Errorf("requests = %d profile + %d post, want 1 + 1 (only the unseen post costs a page)", *profiles, *posts)
	}
	p := got["thebonniebar"]
	if p == nil || len(p.Posts) != 12 {
		t.Fatalf("want 12 posts, got %+v", p)
	}
	for _, post := range p.Posts {
		if post.ShortCode == "Dc4K16zEUA8" {
			continue
		}
		if post.Timestamp != "2026-01-01T00:00:00Z" || post.LocationName != "KNOWN" {
			t.Errorf("%s: Timestamp/LocationName = %q/%q, want the cached details reused", post.ShortCode, post.Timestamp, post.LocationName)
		}
		if len(post.Images) != 1 || post.Images[0] != "https://cdn/expired-slide.jpg" {
			t.Errorf("%s: Images = %v, want the cached slides (vision keys OCR on shortcode, URLs don't matter)", post.ShortCode, post.Images)
		}
		if post.DisplayURL == "https://cdn/expired-cover.jpg" || post.DisplayURL == "" {
			t.Errorf("%s: DisplayURL = %q, want the FRESH cover from the profile page (CDN URLs expire)", post.ShortCode, post.DisplayURL)
		}
		if post.Caption == "" {
			t.Errorf("%s: Caption empty — captions come fresh from the profile page", post.ShortCode)
		}
	}
}

func TestFreeFetchProfilesPostPageFailureFallsBackToPK(t *testing.T) {
	serveBonnie(t, func(w http.ResponseWriter, r *http.Request) bool {
		if isPostReq(r) {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return false
	})

	got, err := freeFetchProfiles([]string{"thebonniebar"}, 12)
	if err != nil {
		t.Fatalf("a post-page failure must not fail the handle: %v", err)
	}
	p := got["thebonniebar"]
	if p == nil || len(p.Posts) != 12 {
		t.Fatalf("want all 12 posts from the profile page alone, got %+v", p)
	}
	for _, post := range p.Posts {
		if !strings.HasPrefix(post.Timestamp, "2026-") {
			t.Errorf("%s: Timestamp = %q, want a pk-derived 2026 date", post.ShortCode, post.Timestamp)
		}
		if post.DisplayURL == "" {
			t.Errorf("%s: DisplayURL empty — the profile page's display_uri should be kept", post.ShortCode)
		}
	}
}

func TestFreeFetchProfilesPostPageThrottleStopsPostFetches(t *testing.T) {
	// A throttle on a post page must not trip the per-handle retry ladder 12
	// times over; the sweep falls back to pk timestamps for the rest.
	var postHits int
	serveBonnie(t, func(w http.ResponseWriter, r *http.Request) bool {
		if isPostReq(r) {
			postHits++
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"require_login":true}`))
			return true
		}
		return false
	})
	got, err := freeFetchProfiles([]string{"thebonniebar"}, 12)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	if len(got["thebonniebar"].Posts) != 12 {
		t.Errorf("want 12 posts regardless, got %d", len(got["thebonniebar"].Posts))
	}
	if postHits != 1 {
		t.Errorf("made %d post-page requests after a throttle, want 1 (stop hammering)", postHits)
	}
}

func TestFreeFetchProfilesPartialSuccessIsNotAnError(t *testing.T) {
	serveBonnie(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/bad/") {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<html>Sorry, this page isn't available.</html>"))
			return true
		}
		return false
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
		w.WriteHeader(http.StatusNotFound)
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
	var n int
	serveBonnie(t, func(w http.ResponseWriter, r *http.Request) bool {
		if !isProfileReq(r) {
			return false
		}
		n++
		if n == 2 { // throttle exactly once, then recover
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"message":"Please wait a few minutes before you try again.","require_login":true,"status":"fail"}`))
			return true
		}
		return false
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
	serveBonnie(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/blocked/") {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"require_login":true,"status":"fail"}`))
			return true
		}
		return false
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
	profiles, _ := serveBonnie(t, nil)
	t.Setenv("IG_FETCH_MAX_SWEEP_MINUTES", "0") // deadline already passed

	got, _ := freeFetchProfiles([]string{"a", "b", "c", "d", "e"}, 12)
	// Deadline is checked between handles, so the first still runs — but no more.
	if len(got) != 1 {
		t.Errorf("fetched %d handles past the sweep deadline, want exactly 1", len(got))
	}
	if *profiles != 1 {
		t.Errorf("made %d profile requests, want 1", *profiles)
	}
}

// TestFreeFetchProfilesAbandonsRetryPastSweepDeadline proves the sweep deadline is
// authoritative over a handle's own retry cool-downs: a cool-down that would
// sleep past the deadline is skipped, not run.
func TestFreeFetchProfilesAbandonsRetryPastSweepDeadline(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"require_login":true,"status":"fail"}`))
	})
	t.Setenv("IG_FETCH_COOLDOWN_SECONDS", "600") // 10 minutes per cool-down

	sess := newGuestSession()
	deadline := time.Now().Add(50 * time.Millisecond)

	start := time.Now()
	_, err := fetchOneProfile(sess, "blocked", 12, deadline)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error for a permanently-throttled handle")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("fetchOneProfile took %s — a cool-down slept past the sweep deadline instead of being skipped", elapsed)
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

func TestFreeFetchProfilesStrippedPageIsAMiss(t *testing.T) {
	// A 200 with the blobs stripped (private account, or Instagram deciding we
	// don't look like a browser) yields no posts — a total miss must error so
	// refresh() keeps its cache, and must NOT burn the throttle retry ladder.
	var n int
	stripped := readFixture(t, "profile_stripped.html")
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Write(stripped)
	})

	got, err := freeFetchProfiles([]string{"astoriafridge"}, 12)
	if err == nil {
		t.Fatal("a zero-post sweep is a total failure -> error, so the cache is kept")
	}
	if len(got) != 0 {
		t.Errorf("got %v, want no profiles for a stripped page", keysOf(got))
	}
	if n != 1 {
		t.Errorf("made %d requests, want 1 — a stripped page is not a throttle, retrying is pointless", n)
	}
}

func TestFreeFetchProfilesHonoursPostsPerHandle(t *testing.T) {
	_, posts := serveBonnie(t, nil)
	got, err := freeFetchProfiles([]string{"thebonniebar"}, 3)
	if err != nil {
		t.Fatalf("freeFetchProfiles() error = %v", err)
	}
	if n := len(got["thebonniebar"].Posts); n != 3 {
		t.Errorf("len(Posts) = %d, want 3", n)
	}
	if *posts != 3 {
		t.Errorf("fetched %d post pages, want 3 — don't pay for posts we won't keep", *posts)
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

// ---- bios ----
//
// Bios now ride along on the profile page (web_profile_info is dead for
// logged-out clients). applyBios only reconciles page-sourced bios with the
// persisted bioStore: a fresh bio replaces the cache; an empty one never
// clobbers a bio we already know.

func TestApplyBiosStoresPageSourcedBio(t *testing.T) {
	bioStore = map[string]bioEntry{}
	t.Cleanup(func() { bioStore = map[string]bioEntry{} })

	out := map[string]*Profile{"chess": {Username: "chess", Biography: "Wednesday 6pm-10pm", ExternalURL: "https://linktr.ee/x"}}
	applyBios(out)

	e, ok := bioStore["chess"]
	if !ok || e.Biography != "Wednesday 6pm-10pm" || e.ExternalURL != "https://linktr.ee/x" {
		t.Errorf("bioStore[chess] = %+v, want the page bio persisted", e)
	}
	if e.FetchedAt.IsZero() {
		t.Error("FetchedAt must be stamped")
	}
}

func TestApplyBiosEmptyPageBioKeepsCachedBio(t *testing.T) {
	bioStore = map[string]bioEntry{
		"chess": {Biography: "Wednesday 6pm-10pm", FetchedAt: time.Now().Add(-30 * 24 * time.Hour)},
	}
	t.Cleanup(func() { bioStore = map[string]bioEntry{} })

	out := map[string]*Profile{"chess": {Username: "chess"}}
	applyBios(out)

	if out["chess"].Biography != "Wednesday 6pm-10pm" {
		t.Errorf("Biography = %q — an empty page bio must never discard a known bio", out["chess"].Biography)
	}
	if bioStore["chess"].Biography != "Wednesday 6pm-10pm" {
		t.Error("bioStore entry was clobbered by an empty bio")
	}
}

func TestApplyBiosFillsFullNameFromCache(t *testing.T) {
	bioStore = map[string]bioEntry{"x": {FullName: "Cached Name", Biography: "b", FetchedAt: time.Now()}}
	t.Cleanup(func() { bioStore = map[string]bioEntry{} })

	out := map[string]*Profile{"x": {Username: "x"}}
	applyBios(out)
	if out["x"].FullName != "Cached Name" {
		t.Errorf("FullName = %q, want the cached name when the page had none", out["x"].FullName)
	}
}
