package main

// Tests for the single-image flyer OCR gate (ocrCandidate) and the cross-pass
// merge (mergePasses): a flyer's day/time/venue often lives in the IMAGE of a
// SINGLE-image post, not the caption, so the default OCR mode must read single
// images, and the vision pass must supersede the caption pass for that post
// (otherwise the same event lands twice — a date-only caption copy and the
// richer timed flyer copy the title-slug dedupe can't reconcile).

import (
	"os"
	"testing"
	"time"
)

func TestOCRCandidateSingleImageDefault(t *testing.T) {
	os.Unsetenv("OCR_IMAGES") // default mode
	recent := time.Now().Format(time.RFC3339)

	single := &Post{Type: "Image", DisplayURL: "https://cdn/flyer.jpg", Timestamp: recent}
	if !ocrCandidate(single) {
		t.Error("default mode should OCR a recent single-image post (flyer), got false")
	}

	// A single image with no downloadable URL is still nothing to OCR.
	blank := &Post{Type: "Image", Timestamp: recent}
	if ocrCandidate(blank) {
		t.Error("a post with no image URL should never be an OCR candidate")
	}

	// Old posts are skipped regardless of mode (their events are past).
	old := &Post{Type: "Image", DisplayURL: "https://cdn/old.jpg",
		Timestamp: time.Now().AddDate(0, 0, -(ocrMaxAgeDays() + 5)).Format(time.RFC3339)}
	if ocrCandidate(old) {
		t.Error("a post older than the OCR age window should be skipped")
	}
}

func TestOCRCandidateSidecarAndOffModes(t *testing.T) {
	recent := time.Now().Format(time.RFC3339)
	single := &Post{Type: "Image", DisplayURL: "https://cdn/flyer.jpg", Timestamp: recent}
	carousel := &Post{Type: "Sidecar", Images: []string{"https://cdn/a.jpg", "https://cdn/b.jpg"}, Timestamp: recent}

	os.Setenv("OCR_IMAGES", "sidecar")
	defer os.Unsetenv("OCR_IMAGES")
	if ocrCandidate(single) {
		t.Error("sidecar mode should skip a single-image post")
	}
	if !ocrCandidate(carousel) {
		t.Error("sidecar mode should still OCR a carousel")
	}

	os.Setenv("OCR_IMAGES", "off")
	if ocrCandidate(single) || ocrCandidate(carousel) {
		t.Error("off mode should OCR nothing")
	}
}

func TestMergePassesVisionSupersedesText(t *testing.T) {
	// Same post (srcPost "ABC"): the caption pass got a date-only event; the flyer
	// OCR got the same event with the real time + venue. The richer flyer event wins.
	text := []Event{{Title: "LFA Book Club: The Astral Library", DateTime: "2026-07-28",
		Source: "@ladiesfirstastoria", srcPost: "ABC"}}
	vision := []Event{{Title: "July Book Club", DateTime: "2026-07-28T19:00",
		Location: &Location{Name: "Bohemian Beer Garden"}, Source: "@ladiesfirstastoria", srcPost: "ABC"}}

	got := mergePasses(text, vision)
	if len(got) != 1 {
		t.Fatalf("want 1 merged event (vision supersedes text for the same post), got %d: %+v", len(got), got)
	}
	if got[0].DateTime != "2026-07-28T19:00" || got[0].Location == nil {
		t.Errorf("want the richer flyer/vision event to win, got %+v", got[0])
	}
}

func TestOCRTargetsEnrichesBeyondCap(t *testing.T) {
	// A frequently-posting handle: 3 recent image posts plus an OLDER book-club flyer
	// the caption pass already flagged as an upcoming, date-only, location-less event.
	// With OCR_MAX_POSTS=2 the two newest posts would eat the whole speculative budget
	// and crowd the book-club flyer out — the exact bug seen 2026-07-27. Enrichment
	// must OCR the flagged post anyway (its caption told us it's an upcoming event whose
	// time/venue is only on the graphic), while speculative OCR still respects the cap.
	os.Unsetenv("OCR_IMAGES") // "all"
	os.Setenv("OCR_MAX_POSTS", "2")
	defer os.Unsetenv("OCR_MAX_POSTS")

	recent := time.Now().Format(time.RFC3339)
	old := time.Now().AddDate(0, 0, -46).Format(time.RFC3339)
	p := &Profile{Username: "lfa", Posts: []Post{
		{ShortCode: "N1", Type: "Image", DisplayURL: "u1", Timestamp: recent},
		{ShortCode: "N2", Type: "Image", DisplayURL: "u2", Timestamp: recent},
		{ShortCode: "N3", Type: "Image", DisplayURL: "u3", Timestamp: recent},
		{ShortCode: "BOOK", Type: "Image", DisplayURL: "u4", Timestamp: old},
	}}
	future := time.Now().AddDate(0, 0, 1).Format("2006-01-02") // date-only, upcoming
	textEvents := []Event{{Title: "Book Club", DateTime: future, srcPost: "BOOK"}}

	got := map[string]bool{}
	for _, post := range ocrTargets(p, textEvents) {
		got[post.ShortCode] = true
	}
	if !got["BOOK"] {
		t.Errorf("enrichment must OCR the caption-flagged upcoming book-club post despite the cap; got %v", got)
	}
	spec := 0
	for c := range got {
		if c != "BOOK" {
			spec++
		}
	}
	if spec > 2 {
		t.Errorf("speculative OCR should respect OCR_MAX_POSTS=2, got %d non-enrich targets", spec)
	}
}

func TestMergePassesKeepsTextForUnOCRdPost(t *testing.T) {
	// Different posts: vision only covered P2, so the text event for P1 must survive.
	text := []Event{{Title: "Pool Day", DateTime: "2026-08-09T10:45", Source: "@x", srcPost: "P1"}}
	vision := []Event{{Title: "Flyer Night", DateTime: "2026-07-30T19:00", Source: "@x", srcPost: "P2"}}

	got := mergePasses(text, vision)
	if len(got) != 2 {
		t.Fatalf("want both events (vision didn't cover P1), got %d: %+v", len(got), got)
	}
}
