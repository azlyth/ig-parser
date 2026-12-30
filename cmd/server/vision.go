package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Vision/OCR pass: flyer-first accounts (e.g. Astoria Live) put their event listings
// in the post's carousel IMAGES ("TOP PICKS: WEEKEND" graphics), not the caption. We
// download a post's slides and have the local `claude` CLI read them (its Read tool
// is vision-capable) and extract events, same schema as the text pass. Cached per post
// (keyed by shortcode+caption), so only new posts pay the vision cost.
//
// Bounded by env so we don't OCR every food photo forever:
//   OCR_IMAGES    = "all" (default) — any recent post with an image, INCLUDING
//                   single-image flyers (their day/time/venue is baked into the graphic,
//                   not the caption). Bounded by OCR_MAX_POSTS + OCR_MAX_AGE_DAYS + the
//                   per-post cache, so the steady-state cost is only genuinely-new posts.
//                 | "sidecar" — carousels only (the narrower legacy mode: multi-image
//                   roundup flyers, misses single-image flyers)
//                 | "off"
//   OCR_MAX_POSTS = per handle, most-recent first (default 5)
//   OCR_MAX_SLIDES= per post (default 12)

func ocrMode() string    { return strings.ToLower(env("OCR_IMAGES", "all")) }
func ocrMaxPosts() int   { return atoiDefault(env("OCR_MAX_POSTS", "5"), 5) }
func ocrMaxSlides() int  { return atoiDefault(env("OCR_MAX_SLIDES", "12"), 12) }
func ocrMaxAgeDays() int { return atoiDefault(env("OCR_MAX_AGE_DAYS", "60"), 60) }
func ocrModel() string   { return env("CLAUDE_MODEL", "") } // reuse the text-pass model knob

// ocrCandidate decides whether a post gets an OCR pass under the current mode.
func ocrCandidate(post *Post) bool {
	if len(post.slideURLs()) == 0 {
		return false
	}
	// Skip posts too old to plausibly announce an upcoming event (their flyers cost
	// the most to OCR). The window (default 60d) is a lead-time ceiling, not a
	// roundup horizon: event accounts announce weeks ahead (a book club posted 46
	// days out), and those advance flyers carry the day/time/venue in the graphic.
	// This can only skip work, never leak stale events — eventFromLLM's past-window
	// floor drops any event that turns out to be past, whatever the post's age.
	if d := datePrefix(post.Timestamp); d != "" && d < daysAgo(ocrMaxAgeDays()) {
		return false
	}
	switch ocrMode() {
	case "off":
		return false
	case "sidecar": // carousels only (multi-image roundups/flyers) — legacy narrow mode
		return post.Type == "Sidecar" || len(post.Images) > 1
	default: // "all" (default): any recent post with an image, single-image flyers included
		return true
	}
}

// visionExtractEvents OCRs a handle's flyer posts. textEvents is the caption pass's
// output (nil ok) so the OCR budget can be steered toward posts a caption already
// flagged as upcoming-but-underspecified — see ocrTargets.
func visionExtractEvents(p *Profile, textEvents []Event) []Event {
	var out []Event
	for _, post := range ocrTargets(p, textEvents) {
		out = append(out, extractPostImageEvents(p, post)...)
	}
	return out
}

// ocrTargets picks which posts to OCR, in priority order:
//  1. ENRICHMENT — every post a caption event needs filled in (upcoming, but missing a
//     time or location). Uncapped and bypassing the recency/count gates: these are
//     exactly the advance-announced flyers whose day/time/venue live only in the
//     graphic, and a frequently-posting handle would otherwise spend its whole OCR
//     budget on newer posts and crowd them out (the 2026-07-27 book-club bug).
//  2. SPECULATIVE — up to OCR_MAX_POSTS other recent image posts, to catch pure flyers
//     with no caption event at all.
//
// Enrichment targets are inherently few (a handle rarely has many upcoming events), so
// this stays bounded. Skipped entirely when OCR is off.
func ocrTargets(p *Profile, textEvents []Event) []*Post {
	if ocrMode() == "off" {
		return nil
	}
	needsEnrich := enrichPosts(textEvents)
	var targets []*Post
	seen := map[string]bool{}

	// 1) enrichment — flagged posts first, so they never lose the budget race.
	for i := range p.Posts {
		post := &p.Posts[i]
		k := postKey(post)
		if needsEnrich[k] && !seen[k] && len(post.slideURLs()) > 0 {
			targets = append(targets, post)
			seen[k] = true
		}
	}
	// 2) speculative — recent image posts, capped by OCR_MAX_POSTS.
	done := 0
	for i := range p.Posts {
		if done >= ocrMaxPosts() {
			break
		}
		post := &p.Posts[i]
		k := postKey(post)
		if seen[k] || !ocrCandidate(post) {
			continue
		}
		done++
		targets = append(targets, post)
		seen[k] = true
	}
	return targets
}

// enrichPosts returns the shortcodes of posts whose caption-extracted event is upcoming
// but underspecified (date-only time, or no location) — the ones worth OCRing the flyer
// to complete. Relies on Event.srcPost stamped in eventFromLLM.
func enrichPosts(textEvents []Event) map[string]bool {
	m := map[string]bool{}
	today := daysAgo(0)
	for _, e := range textEvents {
		if e.srcPost == "" || datePrefix(e.DateTime) < today {
			continue // no source post, or already past — not worth enriching
		}
		dateOnly := len(strings.TrimSpace(e.DateTime)) <= 10 // "YYYY-MM-DD", no time
		if dateOnly || e.Location == nil {
			m[e.srcPost] = true
		}
	}
	return m
}

// extractPostImageEvents runs (or reuses a cached) OCR extraction for one post's slides.
func extractPostImageEvents(p *Profile, post *Post) []Event {
	slides := post.slideURLs()
	if len(slides) > ocrMaxSlides() {
		slides = slides[:ocrMaxSlides()]
	}
	// Stable cache key: image URLs rotate, so key on the post + caption, not the URLs.
	key := hashStr("vis:" + post.ShortCode + ":" + oneLine(post.Caption) + ":" + strconv.Itoa(len(slides)))
	usedHashes[key] = true

	items, hit := extractStore[key]
	if hit {
		log.Printf("vision(@%s %s): cache hit — %d cached, no OCR", p.Username, post.ShortCode, len(items))
	} else {
		dir, paths, cleanup, err := downloadSlides(post.ShortCode, slides)
		defer cleanup()
		if err != nil {
			log.Printf("vision(@%s %s): download failed: %v", p.Username, post.ShortCode, err)
			return nil
		}
		raw, err := runClaudeVision(buildVisionPrompt(p, post, paths))
		if err != nil {
			log.Printf("vision(@%s %s): claude failed: %v", p.Username, post.ShortCode, err)
			return nil
		}
		items, err = parseLLMEvents(raw)
		if err != nil {
			log.Printf("vision(@%s %s): parse failed: %v (raw: %.160q)", p.Username, post.ShortCode, err, raw)
			return nil
		}
		extractStore[key] = items
		log.Printf("vision(@%s %s): OCR'd %d slides -> %d events", p.Username, post.ShortCode, len(paths), len(items))
		_ = dir
	}
	var out []Event
	for _, it := range items {
		if ev, ok := eventFromLLM(p.Username, post, it); ok {
			out = append(out, ev)
		}
	}
	return out
}

// buildVisionPrompt tells the model to read the downloaded slide files and extract
// events, anchored to the post date. Same output contract as the text pass.
func buildVisionPrompt(p *Profile, post *Post, paths []string) string {
	var b strings.Builder
	b.WriteString("You extract calendar events from the IMAGES of an Instagram post.\n")
	b.WriteString("This account (@" + p.Username + ") is an events source in/around Astoria, Queens, NYC.\n")
	b.WriteString("The images are often event-roundup flyers or graphics listing day/time/venue.\n\n")
	fmt.Fprintf(&b, "Post date: %s\n", post.Timestamp)
	if c := oneLine(post.Caption); c != "" {
		fmt.Fprintf(&b, "Caption (context only): %s\n", c)
	}
	b.WriteString("\nUse the Read tool on EACH of these image files, then extract events from what they show:\n")
	for _, p := range paths {
		fmt.Fprintf(&b, "  %s\n", p)
	}
	b.WriteString(`
Return ONLY a JSON array (no prose, no fences). One object per CONCRETE, DATED event
shown in the images. Rules:
- Resolve relative dates ("Saturday", "this weekend") against the post date above.
  A flyer usually states explicit weekday + date (e.g. "Sunday, July 19") — use it.
- ABSTAIN on anything without a specific date. If none, return [].
- Each object: {"title": string, "dateTime": ISO 8601 (include the time when shown,
  else date-only "YYYY-MM-DD"), "endTime": ISO 8601 or "", "location":
  {"name","address","city","state"} or null (the venue named on the flyer),
  "description": short string or "", "postIndex": 1, "confidence": "high" if the
  date+event are printed explicitly, else "medium"}.
Output the JSON array and nothing else.`)
	return b.String()
}

// downloadSlides fetches each slide URL into a temp dir, returning local file paths
// and a cleanup func. IG CDN URLs are public; a browser-y User-Agent avoids 403s.
func downloadSlides(shortcode string, urls []string) (dir string, paths []string, cleanup func(), err error) {
	dir, err = os.MkdirTemp("", "igp-ocr-"+sanitize(shortcode)+"-")
	cleanup = func() {
		if dir != "" {
			os.RemoveAll(dir)
		}
	}
	if err != nil {
		return "", nil, func() {}, err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	for i, u := range urls {
		path := filepath.Join(dir, fmt.Sprintf("%d.jpg", i+1))
		if e := downloadOne(client, u, path); e != nil {
			log.Printf("vision: slide %d download failed (%v) — skipping", i+1, e)
			continue
		}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return dir, nil, cleanup, fmt.Errorf("no slides downloaded")
	}
	return dir, paths, cleanup, nil
}

func downloadOne(client *http.Client, url, dst string) error {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; ig-parser/1.0)")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

// visionSystemPrompt replaces the agent prompt for the OCR pass. Unlike the text
// pass this one MUST still ask for the Read tool, so the instruction to use it is
// part of the system prompt rather than left to the agent framing we removed.
const visionSystemPrompt = "You read images of Instagram event flyers and extract " +
	"calendar events. Use the Read tool on every image file the user lists, then " +
	"follow the user's instructions exactly and reply with the requested JSON and " +
	"nothing else."

// runClaudeVision invokes the CLI with the Read tool enabled so it can see the images.
//
// ⚠ This pass may NOT take the text pass's `--tools ""` — Read is how the CLI opens
// the downloaded slides, and removing it breaks OCR entirely. It takes `--tools Read`
// instead: the SAME one tool, with the other ~15 schemas dropped. Everything else in
// leanClaudeArgs is safe here and does most of the work. Measured 2026-09-21 on the
// real 4-slide @astorialive roundup, one step at a time:
//
//	today (default model)                       83,196 tok  $0.380
//	+ the leanClaudeArgs strip                  46,039 tok  $0.125
//	+ --tools Read (drop the other schemas)     15,033 tok  $0.053
//	+ --system-prompt                           10,703 tok  $0.047
//
// All four runs read the four slides and returned the SAME 7 events, same dates,
// same venues, same confidence. What is left is mostly the images themselves, which
// is irreducible. --allowedTools/--permission-mode stay: --tools decides what exists,
// those decide it may run unprompted.
func runClaudeVision(prompt string) (string, error) {
	bin, err := resolveClaude()
	if err != nil {
		return "", err
	}
	args := append(leanClaudeArgs(visionSystemPrompt),
		"--tools", "Read",
		"--allowedTools", "Read", "--permission-mode", "acceptEdits")
	if m := ocrModel(); m != "" {
		args = append(args, "--model", m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second) // OCR + multiple image reads is slow
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, s)
}
