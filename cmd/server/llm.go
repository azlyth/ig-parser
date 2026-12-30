package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// This is the EXTRACTION half: caption -> structured Event, done by the local
// `claude` CLI in headless mode (`claude -p`, reading the prompt on stdin) — the
// same mechanism astoria-directory's discover.py uses, already authenticated for
// this user. No new API key: headless CLI use is officially supported, and at
// this volume (a handful of calls per refresh) it barely dents the subscription's
// monthly programmatic-credit pool. To move off the subscription later, set
// CLAUDE_MODEL or swap runClaude for an ANTHROPIC_API_KEY HTTP client — nothing
// else changes.

// llmEvent is what we ask the model to emit per real event. PostIndex points back
// at the 1-based post we listed in the prompt, so we can recover its URL + image
// (which the model never sees the raw form of) rather than trusting it to echo them.
type llmEvent struct {
	Title      string    `json:"title"`
	DateTime   string    `json:"dateTime"` // ISO 8601; date-only ok when no time is stated
	EndTime    string    `json:"endTime"`
	Location   *Location `json:"location"`
	Descr      string    `json:"description"`
	PostIndex  int       `json:"postIndex"`
	Confidence string    `json:"confidence"` // high | medium | low
}

// extractEvents runs the profile's bio + recent posts through the LLM once and
// maps the result onto our Event shape. Best-effort: any error (CLI missing, model
// hiccup, unparseable output) logs and yields no events rather than failing the
// whole refresh — the raw posts are still served at /api/raw.
// extractEvents runs both passes over a profile and merges them: a TEXT pass (one
// LLM call over bio + all captions) and, for flyer-first accounts, a VISION pass
// (OCR of each post's carousel images — the events are often in the graphics, not
// the caption). Dedupes across the two. Called sequentially from refresh, so the
// caches (extractStore/usedHashes) need no locking here.
func extractEvents(p *Profile) []Event {
	if p == nil || len(p.Posts) == 0 {
		return nil
	}
	textEvents := textExtractEvents(p)
	visionEvents := visionExtractEvents(p, textEvents)
	return mergePasses(textEvents, visionEvents)
}

// mergePasses combines the caption (text) and flyer-OCR (vision) passes. For any post
// the vision pass produced events from, the flyer graphic is authoritative — it lists
// the day/time/venue the caption usually omits, and the model saw the caption as
// context too — so the caption-pass events for that SAME post are dropped. Otherwise a
// single-image flyer yields two events (a date-only caption copy and the richer timed
// flyer copy) that the title-slug dedupe can't reconcile, since the two passes title
// the same event differently. Posts the vision pass didn't cover keep their text
// events. A final dedupe drops any residual within-pass duplicates.
func mergePasses(textEvents, visionEvents []Event) []Event {
	ocrd := map[string]bool{}
	for _, e := range visionEvents {
		if e.srcPost != "" {
			ocrd[e.srcPost] = true
		}
	}
	var merged []Event
	for _, e := range textEvents {
		if e.srcPost != "" && ocrd[e.srcPost] {
			continue // superseded by this post's flyer OCR
		}
		merged = append(merged, e)
	}
	merged = append(merged, visionEvents...)
	return dedupeEvents(merged)
}

// textExtractEvents is the caption pass: one LLM call per handle over bio + captions.
func textExtractEvents(p *Profile) []Event {
	prompt := buildExtractPrompt(p)
	h := hashStr(prompt)
	usedHashes[h] = true // retain this key when pruning, whether hit or freshly extracted

	items, hit := extractStore[h]
	if hit {
		log.Printf("text(@%s): cache hit — %d cached, no LLM call", p.Username, len(items))
	} else {
		raw, err := runClaude(prompt)
		if err != nil {
			log.Printf("text(@%s): claude failed: %v", p.Username, err)
			return nil
		}
		items, err = parseLLMEvents(raw)
		if err != nil {
			log.Printf("text(@%s): parse failed: %v (raw: %.180q)", p.Username, err, raw)
			return nil
		}
		extractStore[h] = items
		log.Printf("text(@%s): extracted %d via LLM", p.Username, len(items))
	}
	// Re-map against the current profile so photoUrl (a short-lived IG CDN URL) and
	// post links stay fresh even on a cache hit.
	return mapEvents(p, items)
}

// dedupeEvents drops duplicates across the text + vision passes (a caption and its
// flyer can announce the same event). Keyed by source + date + title slug.
func dedupeEvents(in []Event) []Event {
	seen := map[string]bool{}
	var out []Event
	for _, e := range in {
		k := e.Source + "|" + datePrefix(e.DateTime) + "|" + slug(e.Title)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, e)
	}
	return out
}

// buildExtractPrompt gives the model the account context plus every recent post,
// each anchored to its own timestamp so relative dates ("this Saturday") resolve.
func buildExtractPrompt(p *Profile) string {
	var b strings.Builder
	b.WriteString("You extract calendar events from an Instagram account's profile and recent posts.\n")
	b.WriteString("This account belongs to a community/venue in or around Astoria, Queens, NYC.\n\n")
	b.WriteString("ACCOUNT\n")
	fmt.Fprintf(&b, "handle: @%s\n", p.Username)
	if p.FullName != "" {
		fmt.Fprintf(&b, "name: %s\n", p.FullName)
	}
	if p.Biography != "" {
		fmt.Fprintf(&b, "bio: %s\n", oneLine(p.Biography))
	}
	if p.ExternalURL != "" {
		fmt.Fprintf(&b, "link: %s\n", p.ExternalURL)
	}
	b.WriteString("\nPOSTS (each has a timestamp — resolve relative dates like \"this Saturday\" against it)\n")
	for i, post := range p.Posts {
		fmt.Fprintf(&b, "\n[%d] posted %s\n%s\n", i+1, post.Timestamp, oneLine(post.Caption))
	}
	b.WriteString(`
TASK
Return ONLY a JSON array (no prose, no markdown fences). One object per CONCRETE,
DATED event you can identify — a specific happening on a specific day. Rules:
- ABSTAIN generously: skip posts that are not event announcements (photos, recaps,
  memes, general promotion, "link in bio" with no date). If none, return [].
- Resolve relative dates against that post's timestamp. Prefer events dated on or
  after the newest post's date; do not invent dates.
- A recurring schedule stated in the bio (e.g. "Chess every Wednesday 7pm") MAY be
  one event with the next occurrence as dateTime and confidence "medium".
- Each object: {"title": string, "dateTime": ISO 8601 (include the time when the
  caption states one, else date-only "YYYY-MM-DD"), "endTime": ISO 8601 or "",
  "location": {"name","address","city","state"} or null (name/venue if stated),
  "description": short string or "", "postIndex": the [n] of the source post,
  "confidence": "high" if the date+event are explicit, "medium" if inferred,
  "low" if a guess}.
Output the JSON array and nothing else.`)
	return b.String()
}

// mapEvents turns model output into served Events, recovering URL + photo from the
// referenced post and stamping source/confidence. Keeps events from the start of the
// past window (today - pastWindowDays) onward — recent-past events feed /api/past;
// the floor drops dateless items and stale hallucinations (e.g. a 2025 date). Re-run
// every refresh (even on a cache hit), so the floor advances daily.
func mapEvents(p *Profile, items []llmEvent) []Event {
	var out []Event
	for _, it := range items {
		if ev, ok := eventFromLLM(p.Username, postAt(p, it.PostIndex), it); ok {
			out = append(out, ev)
		}
	}
	return out
}

// eventFromLLM builds one served Event from a model item + its source post (nil ok),
// applying the past-window floor and recovering URL/photo/venue from the post. Shared
// by the text pass (post via postIndex) and the vision pass (a fixed post). Returns
// ok=false to drop dateless, titleless, or below-floor (stale/hallucinated) items.
func eventFromLLM(username string, post *Post, it llmEvent) (Event, bool) {
	d := datePrefix(it.DateTime)
	if strings.TrimSpace(it.Title) == "" || d == "" || d < daysAgo(pastWindowDays) {
		return Event{}, false
	}
	ev := Event{
		Title:       strings.TrimSpace(it.Title),
		Description: strings.TrimSpace(it.Descr),
		DateTime:    strings.TrimSpace(it.DateTime),
		EndTime:     strings.TrimSpace(it.EndTime),
		Location:    it.Location,
		Source:      "@" + username,
		Confidence:  normConf(it.Confidence),
	}
	if post != nil {
		if ev.Location == nil && post.LocationName != "" {
			ev.Location = &Location{Name: post.LocationName}
		}
		ev.EventURL = post.URL
		ev.PhotoURL = post.DisplayURL
		ev.srcPost = postKey(post)
		ev.ID = "ig-" + strings.ToLower(username) + "-" + postKey(post) + "-" + slug(ev.Title)
	} else {
		ev.ID = "ig-" + strings.ToLower(username) + "-" + slug(ev.Title)
	}
	return ev, true
}

// runClaude invokes the local CLI headless: `claude -p --output-format text` with
// leanSystemPrompt replaces the Claude Code AGENT system prompt (and its cwd/env/
// git preamble) for these calls. Extraction is text-in/JSON-out; none of the agent
// framing earns its tokens here.
const leanSystemPrompt = "You extract calendar events from Instagram content. " +
	"Follow the user's instructions exactly and reply with the requested JSON and nothing else."

// leanClaudeArgs is the no-harness argv for a headless `claude -p` call.
//
// A bare `claude -p` run from this WorkingDirectory inherits the whole Claude Code
// harness: this repo's CLAUDE.md, the fleet and machine CLAUDE.md above it, the
// memory files, the skill listing, hooks, MCP servers and every tool schema — all to
// turn a dozen captions into a JSON array. Measured 2026-09-21 on CLI 2.1.274 against
// a real @astoriachess prompt: 39,797 input-side tokens ($0.33) before, 2,677 ($0.020)
// after, with the extracted events unchanged (7 handles compared old vs new at a fixed
// model; the run-to-run spread is the same on both paths).
//
//	--setting-sources ""       the load-bearing one: settings files are what pull in
//	                           the CLAUDE.md / memory stack, not the system prompt
//	--strict-mcp-config        no MCP servers (none are wanted here)
//	--disable-slash-commands   no skill listing
//	--no-session-persistence   no per-call transcript under ~/.claude/projects
//	--system-prompt            one line instead of the agent prompt
//	--safe-mode                no ~/.claude/CLAUDE.md or memory in the model's context
//	                           (added 2026-11-19; --setting-sources "" alone left a leak)
//
// The caller adds its own tool policy: the text pass appends `--tools ""` (it needs
// none), the vision pass keeps Read so the CLI can open the slide images.
//
// ⚠ --bare looks like the flag for this and is NOT: it forces ANTHROPIC_API_KEY /
// apiKeyHelper auth, and this Pi's CLI is on OAuth with no such key, so the job
// would stop authenticating at all.
func leanClaudeArgs(systemPrompt string) []string {
	return []string{"-p", "--output-format", "text",
		"--system-prompt", systemPrompt,
		"--setting-sources", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--safe-mode",
	}
}

// the prompt on stdin. CLAUDE_MODEL (optional) picks a model, e.g. "sonnet".
func runClaude(prompt string) (string, error) {
	bin, err := resolveClaude()
	if err != nil {
		return "", err
	}
	args := append(leanClaudeArgs(leanSystemPrompt), "--tools", "")
	if m := os.Getenv("CLAUDE_MODEL"); m != "" {
		args = append(args, "--model", m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// resolveClaude finds the CLI on PATH, falling back to ~/.local/bin/claude (where
// it lives for this user), mirroring discover.py.
func resolveClaude() (string, error) {
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		fb := filepath.Join(home, ".local", "bin", "claude")
		if _, err := os.Stat(fb); err == nil {
			return fb, nil
		}
	}
	return "", fmt.Errorf("'claude' CLI not found (PATH or ~/.local/bin)")
}

// parseLLMEvents pulls the JSON array out of the model's text response (which may
// carry stray prose or code fences despite instructions) and unmarshals it.
func parseLLMEvents(s string) ([]llmEvent, error) {
	i, j := strings.IndexByte(s, '['), strings.LastIndexByte(s, ']')
	if i < 0 || j < i {
		return nil, fmt.Errorf("no JSON array in response")
	}
	var items []llmEvent
	if err := json.Unmarshal([]byte(s[i:j+1]), &items); err != nil {
		return nil, err
	}
	return items, nil
}

// ---- small helpers ----

func postAt(p *Profile, idx1 int) *Post {
	if idx1 >= 1 && idx1 <= len(p.Posts) {
		return &p.Posts[idx1-1]
	}
	return nil
}

func postKey(post *Post) string {
	if post.ShortCode != "" {
		return post.ShortCode
	}
	return post.ID
}

func normConf(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "high", "medium", "low":
		return strings.ToLower(strings.TrimSpace(c))
	default:
		return "medium"
	}
}

func datePrefix(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return ""
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func slug(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
		if b.Len() >= 40 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
