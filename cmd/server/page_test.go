package main

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Fixtures were captured live on 2026-09-09 from www.instagram.com with a
// browser-navigation header set (see testdata/*.html). They are the raw
// <script type="application/json"> blobs the page embeds, wrapped in a stub
// document; the surrounding markup is irrelevant to the parser.

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseProfilePageExtractsPosts(t *testing.T) {
	pp, err := parseProfilePage(readFixture(t, "profile_thebonniebar.html"))
	if err != nil {
		t.Fatalf("parseProfilePage() error = %v", err)
	}
	if len(pp.Items) != 12 {
		t.Fatalf("len(Items) = %d, want 12", len(pp.Items))
	}
	first := pp.Items[0]
	if first.Code != "DctKcq3RvVx" {
		t.Errorf("Items[0].Code = %q, want DctKcq3RvVx", first.Code)
	}
	if first.PK != "3975879996673029489" {
		t.Errorf("Items[0].PK = %q", first.PK)
	}
	if first.Caption == nil || !strings.Contains(first.Caption.Text, "RUNNING IT BACK") {
		t.Errorf("Items[0].Caption = %+v, want the caption text", first.Caption)
	}
	if first.DisplayURI == "" {
		t.Error("Items[0].DisplayURI empty — the cover image is needed for PhotoURL and single-image OCR")
	}
	// media_type arrives as the STRING "8" in the profile blob but the number 8
	// on a post page; both must decode to the same value.
	var carousel *igItem
	for i := range pp.Items {
		if pp.Items[i].Code == "Dc4K16zEUA8" {
			carousel = &pp.Items[i]
		}
	}
	if carousel == nil {
		t.Fatal("carousel post Dc4K16zEUA8 missing from the timeline")
	}
	if int(carousel.MediaType) != 8 {
		t.Errorf("carousel MediaType = %d, want 8", int(carousel.MediaType))
	}
}

func TestParseProfilePageExtractsBio(t *testing.T) {
	pp, err := parseProfilePage(readFixture(t, "profile_thebonniebar.html"))
	if err != nil {
		t.Fatalf("parseProfilePage() error = %v", err)
	}
	if pp.User.Username != "thebonniebar" {
		t.Errorf("Username = %q", pp.User.Username)
	}
	if !strings.Contains(pp.User.Biography, "Trivia Tuesdays") {
		t.Errorf("Biography = %q, want the recurring-event text", pp.User.Biography)
	}
	if pp.User.FullName == "" {
		t.Error("FullName empty")
	}
	if pp.User.IsPrivate {
		t.Error("IsPrivate = true for a public account")
	}
	if pp.User.ExternalURL == "" {
		t.Error("ExternalURL empty — bio_links[0].url should be surfaced as the link-in-bio")
	}
}

func TestParseProfilePageStrippedIsNoEmbeddedData(t *testing.T) {
	// What Instagram serves when the request doesn't look like a browser
	// navigation: a 200 shell with the timeline blob stripped out.
	_, err := parseProfilePage(readFixture(t, "profile_stripped.html"))
	if !errors.Is(err, errNoEmbeddedData) {
		t.Fatalf("err = %v, want errNoEmbeddedData", err)
	}
}

func TestParsePostPageCarousel(t *testing.T) {
	it, err := parsePostPage(readFixture(t, "post_carousel_Dc4K16zEUA8.html"))
	if err != nil {
		t.Fatalf("parsePostPage() error = %v", err)
	}
	if it.Code != "Dc4K16zEUA8" {
		t.Errorf("Code = %q", it.Code)
	}
	if it.TakenAt != 1788551102 {
		t.Errorf("TakenAt = %d, want 1788551102", it.TakenAt)
	}
	if int(it.MediaType) != 8 {
		t.Errorf("MediaType = %d, want 8", int(it.MediaType))
	}
	if len(it.CarouselMedia) != 2 {
		t.Fatalf("len(CarouselMedia) = %d, want 2", len(it.CarouselMedia))
	}
	for i, c := range it.CarouselMedia {
		if c.ImageVersions2.best() == "" {
			t.Errorf("slide %d has no image candidate", i)
		}
	}
	if it.User.Username != "thebonniebar" {
		t.Errorf("User.Username = %q", it.User.Username)
	}
}

func TestParsePostPageSingleImage(t *testing.T) {
	it, err := parsePostPage(readFixture(t, "post_single_DctKcq3RvVx.html"))
	if err != nil {
		t.Fatalf("parsePostPage() error = %v", err)
	}
	if it.TakenAt != 1788183308 {
		t.Errorf("TakenAt = %d, want 1788183308", it.TakenAt)
	}
	if len(it.CarouselMedia) != 0 {
		t.Errorf("single image post has %d carousel slides, want 0", len(it.CarouselMedia))
	}
	if it.Location != nil {
		t.Errorf("Location = %+v, want nil (the fixture's location is null)", it.Location)
	}
	if it.ImageVersions2.best() == "" {
		t.Error("no cover image candidate")
	}
}

func TestParsePostPageStrippedIsNoEmbeddedData(t *testing.T) {
	_, err := parsePostPage(readFixture(t, "profile_stripped.html"))
	if !errors.Is(err, errNoEmbeddedData) {
		t.Fatalf("err = %v, want errNoEmbeddedData", err)
	}
}

// Instagram media IDs embed their mint time: (pk >> 23) ms after 2011-08-24.
// It's minutes off the published taken_at, which is fine as a fallback for
// anchoring "this Friday" when the post page can't be fetched.
func TestPKTimestampApproximatesTakenAt(t *testing.T) {
	got := pkTimestamp("3975879996673029489")
	want := time.Unix(1788183308, 0)
	if d := got.Sub(want); d > time.Hour || d < -time.Hour {
		t.Errorf("pkTimestamp = %s, want within an hour of %s", got.UTC(), want.UTC())
	}
	if !pkTimestamp("not-a-number").IsZero() {
		t.Error("garbage pk must yield the zero time, not a bogus date")
	}
}

func TestGetPageSendsNavigationHeaders(t *testing.T) {
	var got http.Header
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Write([]byte("<html></html>"))
	})
	if _, err := newGuestSession().getPage(igBaseURL + "/x/"); err != nil {
		t.Fatalf("getPage() error = %v", err)
	}
	// These are the headers that make Instagram embed the timeline blob; with a
	// bare User-Agent the same URL returns a stripped shell (bisected 2026-09-09).
	if !strings.HasPrefix(got.Get("Accept"), "text/html") {
		t.Errorf("Accept = %q, want a browser navigation Accept", got.Get("Accept"))
	}
	if got.Get("Sec-Fetch-Dest") != "document" || got.Get("Sec-Fetch-Mode") != "navigate" {
		t.Errorf("Sec-Fetch-Dest/Mode = %q/%q, want document/navigate",
			got.Get("Sec-Fetch-Dest"), got.Get("Sec-Fetch-Mode"))
	}
	if got.Get("Upgrade-Insecure-Requests") != "1" {
		t.Error("Upgrade-Insecure-Requests missing")
	}
	if got.Get("X-Ig-App-Id") != "" {
		t.Error("X-Ig-App-Id must NOT be sent on a page navigation — it's an XHR header")
	}
}

func TestGetPageLoginRedirectIsThrottled(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/accounts/login/") {
			w.Write([]byte("<html>log in</html>"))
			return
		}
		http.Redirect(w, r, "/accounts/login/?next="+r.URL.Path, http.StatusFound)
	})
	_, err := newGuestSession().getPage(igBaseURL + "/somebody/")
	if !errors.Is(err, errThrottled) {
		t.Fatalf("err = %v, want errThrottled for a login-wall redirect", err)
	}
}

func TestGetPage429IsThrottled(t *testing.T) {
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := newGuestSession().getPage(igBaseURL + "/somebody/")
	if !errors.Is(err, errThrottled) {
		t.Fatalf("err = %v, want errThrottled", err)
	}
}
