// ig-parser — a generic service that turns a list of Instagram handles into an
// events API, in the same JSON shape as meetup-api. Point it at the Astoria
// accounts that only post events on Instagram; it fetches their profile + posts
// (cookie-free by default, fetch.go; Apify as a fallback, apify.go), LLM-extracts
// events, and serves them for astoria-directory to consume.
//
// Status: ACCESS (fetch.go default, apify.go fallback) + EXTRACTION (llm.go, local
// `claude` CLI) both wired. /api/raw shows the raw fetched posts; /api/events serves
// the LLM-extracted events.
package main

import (
	"bufio"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	cache   = Cache{RawByHandle: map[string]*Profile{}, ByHandle: map[string][]Event{}}
	cacheMu sync.RWMutex

	refreshing atomic.Bool // ensures scheduled + manual refreshes never overlap
	curToken   string      // captured in main for the /refresh handler
	curHandles []string
)

// tryRefresh runs a refresh unless one is already in flight (returns false if busy).
func tryRefresh(token string, handles []string) bool {
	if !refreshing.CompareAndSwap(false, true) {
		return false
	}
	defer refreshing.Store(false)
	refresh(token, handles)
	return true
}

func main() {
	port := env("PORT", "3001")
	token := os.Getenv("APIFY_TOKEN")
	handles := loadHandles()
	interval := time.Duration(atoiDefault(env("REFRESH_INTERVAL_HOURS", "6"), 6)) * time.Hour
	log.Printf("ig-parser starting on 127.0.0.1:%s — %d handles, refresh every %s", port, len(handles), interval)
	if token == "" && (fetcherMode() == "apify" || len(loadPosts()) > 0) {
		log.Print("WARNING: APIFY_TOKEN not set — Apify fetch will fail (the whole handle fetch if IG_FETCHER=apify, posts.txt one-offs regardless)")
	}
	log.Printf("fetcher: %s", fetcherMode())

	// Serve the last scan from disk immediately, then refresh in the background
	// (a free-fetcher sweep is slow — ~15-19 min, paced to avoid throttling — and
	// even on the Apify fallback each run costs money). Skip the immediate refresh
	// when the cache is still fresh and the handle set is unchanged — a
	// restart/redeploy shouldn't re-scrape (time either way, $ on the Apify
	// fallback) or re-extract (LLM credit) for nothing. A changed handle set (e.g.
	// a new account added) forces a refresh so it gets scanned now.
	loadCache()
	curToken, curHandles = token, handles
	go func() {
		// Skip the immediate refresh only if the cache is fresh AND neither the
		// handle set nor the posts.txt set changed — adding a handle or a single
		// post forces a scan so the new content shows now.
		if cacheFresh(interval) && sameHandles(handles, lastHandles) && sameHandles(loadPosts(), lastPosts) {
			log.Printf("cache fresh (last refresh %s ago) and handles+posts unchanged — skipping immediate refresh",
				time.Since(lastRefresh()).Round(time.Minute))
		} else {
			tryRefresh(token, handles)
		}
		for range time.Tick(interval) {
			tryRefresh(token, handles)
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleRoot)
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/api/upcoming", handleUpcoming) // today-onward (incl. same-day)
	mux.HandleFunc("/api/past", handlePast)         // last pastWindowDays
	mux.HandleFunc("/api/events", handleUpcoming)   // back-compat alias for /api/upcoming
	mux.HandleFunc("/api/raw", handleRaw)
	mux.HandleFunc("/refresh", handleRefresh) // loopback op lever: force a re-scan now
	startHeartbeats(port)                     // uptime-kuma liveness pings (if configured)
	// Loopback-only by decision (2026-07-19): the one consumer runs on this Pi.
	log.Fatal(http.ListenAndServe("127.0.0.1:"+port, mux))
}

// refresh fetches every handle's profile+posts — one request per handle on the
// default free fetcher, one batched Apify run for all handles on the fallback —
// then extracts events. Defensive: a failed run keeps the whole existing cache; a
// handle missing from a run (private/renamed/blocked) keeps its own previous entry.
func refresh(token string, handles []string) {
	profiles, err := fetchProfiles(token, handles, atoiDefault(env("POSTS_PER_HANDLE", "12"), 12))
	if err != nil {
		log.Printf("refresh: fetch failed: %v (keeping cache)", err)
		return
	}
	usedHashes = map[string]bool{} // track which extraction-cache keys this run touches
	rawNext := map[string]*Profile{}
	evNext := map[string][]Event{}
	for _, h := range handles {
		p := profiles[strings.ToLower(h)]
		// A profile that's absent OR a shell with zero posts is a transient scrape
		// miss (either fetcher can return the profile but no posts) — NOT "this
		// account deleted everything". Fall back to the last good profile so we
		// keep serving its events (and, via the cache-hit re-run below, keep its
		// extract entry live).
		if p == nil || len(p.Posts) == 0 {
			cacheMu.RLock()
			prev := cache.RawByHandle[h]
			cacheMu.RUnlock()
			if prev == nil || len(prev.Posts) == 0 {
				continue // no prior good data either — nothing to serve for this handle
			}
			// p can be nil here (the handle was absent from the fetch result
			// entirely — throttled, unparseable, or cut off by the sweep deadline)
			// or a non-nil shell with 0 posts. Compute the scraped count
			// defensively so a nil p doesn't panic on len(p.Posts).
			if p == nil {
				log.Printf("refresh: @%s missing from fetch result — keeping last good scan (%d posts)", h, len(prev.Posts))
			} else {
				log.Printf("refresh: @%s scraped %d posts — keeping last good scan (%d posts)", h, len(p.Posts), len(prev.Posts))
			}
			p = prev
		}
		rawNext[h] = p
		evNext[h] = extractEvents(p) // cache hit → no LLM call
	}
	refreshPosts(token, rawNext, evNext) // one-off events from posts.txt
	cacheMu.Lock()
	cache.RawByHandle, cache.ByHandle, cache.LastUpdated = rawNext, evNext, time.Now()
	cacheMu.Unlock()
	pruneExtract()                  // drop extraction entries for posts/handles no longer present
	saveCache(handles, loadPosts()) // persist scan + events + extraction cache to disk
	up, past := len(upcomingEvents()), len(pastEvents())
	pushRefreshHeartbeat(up, past) // uptime-kuma: refresh ran + produced events
	log.Printf("refresh done: %d profiles, %d upcoming + %d past events across %d handles",
		nonNil(rawNext), up, past, len(handles))
}

// refreshPosts adds one-off events from posts.txt to the refresh's rawNext/evNext
// under "post:<shortcode>" keys. A post whose owner we already scan as a handle
// (same shortcode present in a handle's scan) is skipped to avoid double-listing.
// Per-post defensive fallback mirrors the handle loop: a requested post the run
// didn't return (transient miss on the posts.txt Apify run) keeps its last good scan.
func refreshPosts(token string, rawNext map[string]*Profile, evNext map[string][]Event) {
	urls := loadPosts()
	if len(urls) == 0 {
		return
	}
	covered := map[string]bool{} // shortcodes already pulled in via a handle scan
	for _, p := range rawNext {
		for _, post := range p.Posts {
			covered[post.ShortCode] = true
		}
	}
	posts, err := fetchPosts(token, urls)
	if err != nil {
		log.Printf("refresh: posts fetch failed: %v (falling back to cached post events)", err)
	}
	bySC := map[string]Post{}
	for _, p := range posts {
		bySC[p.ShortCode] = p
	}
	for _, url := range urls {
		sc := postShortcode(url)
		if sc == "" {
			log.Printf("refresh: posts.txt line is not a post URL, skipping: %q", url)
			continue
		}
		if covered[sc] {
			log.Printf("refresh: post %s already covered by a handle scan — skipping", sc)
			continue
		}
		key := "post:" + sc
		if post, ok := bySC[sc]; ok {
			owner := post.OwnerUsername
			if owner == "" {
				owner = "post"
			}
			pr := &Profile{Username: owner, Posts: []Post{post}}
			rawNext[key] = pr
			evNext[key] = extractEvents(pr)
			log.Printf("refresh: post %s (@%s) → %d event(s)", sc, owner, len(evNext[key]))
			continue
		}
		// Not returned this run — keep the last good scan for this post, if any.
		cacheMu.RLock()
		prev := cache.RawByHandle[key]
		cacheMu.RUnlock()
		if prev != nil && len(prev.Posts) > 0 {
			rawNext[key] = prev
			evNext[key] = extractEvents(prev)
			log.Printf("refresh: post %s not returned this run — keeping last good scan", sc)
		}
	}
}

// pastWindowDays is how far back /api/past reaches (mirrors meetup-api's recent-past
// view). mapEvents keeps events from this floor onward, so the window always has data.
const pastWindowDays = 14

func today() string        { return time.Now().Format("2006-01-02") }
func daysAgo(n int) string { return time.Now().AddDate(0, 0, -n).Format("2006-01-02") }

// eventsWhere returns cached events whose date (YYYY-MM-DD prefix) matches pred,
// sorted by dateTime. The date compare is lexicographic — valid for ISO dates.
func eventsWhere(pred func(date string) bool) []Event {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	var out []Event
	for _, evs := range cache.ByHandle {
		for _, e := range evs {
			if d := datePrefix(e.DateTime); d != "" && pred(d) {
				out = append(out, e)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DateTime < out[j].DateTime })
	return out
}

// upcomingEvents is today-onward INCLUDING same-day (a 9am event still shows at 5pm —
// we compare by date, not time). pastEvents is the trailing pastWindowDays before today.
func upcomingEvents() []Event {
	t := today()
	return eventsWhere(func(d string) bool { return d >= t })
}
func pastEvents() []Event {
	t, floor := today(), daysAgo(pastWindowDays)
	return eventsWhere(func(d string) bool { return d < t && d >= floor })
}
func allEvents() []Event { return eventsWhere(func(string) bool { return true }) }

func nonNil(m map[string]*Profile) (n int) {
	for _, p := range m {
		if p != nil {
			n++
		}
	}
	return
}

// ---- handlers ----

func handleUpcoming(w http.ResponseWriter, r *http.Request) { writeJSON(w, upcomingEvents()) }
func handlePast(w http.ResponseWriter, r *http.Request)     { writeJSON(w, pastEvents()) }

// handleRefresh forces a re-scan (async). Useful to recover a transient scrape miss
// or pick up freshly-added content without waiting for the interval. Healthy handles
// are extraction-cache hits, so the marginal cost is one fetch sweep + LLM only for
// changed/missing handles. Loopback-only service, so no auth.
func handleRefresh(w http.ResponseWriter, r *http.Request) {
	if refreshing.Load() {
		writeJSON(w, map[string]any{"status": "already refreshing"})
		return
	}
	go tryRefresh(curToken, curHandles)
	writeJSON(w, map[string]any{"status": "refresh started"})
}

func handleRaw(w http.ResponseWriter, r *http.Request) {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	writeJSON(w, cache.RawByHandle)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	cacheMu.RLock()
	updated := cache.LastUpdated
	handles, posts := 0, 0
	for k, p := range cache.RawByHandle {
		if p == nil {
			continue
		}
		if strings.HasPrefix(k, "post:") {
			posts++
		} else {
			handles++
		}
	}
	cacheMu.RUnlock()
	writeJSON(w, map[string]any{
		"status":      "ok",
		"profiles":    handles,
		"upcoming":    len(upcomingEvents()),
		"past":        len(pastEvents()),
		"handles":     handles,
		"posts":       posts,
		"lastUpdated": updated.Format(time.RFC3339),
	})
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ig-parser — Instagram handles -> events API (meetup-api-shaped)\n\n" +
		"  GET /health        health + counts\n" +
		"  GET /api/upcoming  upcoming events, today-onward incl. same-day (JSON)\n" +
		"  GET /api/past      recent past events, last 2 weeks (JSON)\n" +
		"  GET /api/events    alias for /api/upcoming (back-compat)\n" +
		"  GET /api/raw       raw fetched profiles + recent posts\n" +
		"  POST /refresh      force a re-scan now (async)\n"))
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=600")
	json.NewEncoder(w).Encode(v)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return def
}

// loadHandles reads handles from IG_HANDLES (comma-separated) if set, else from
// the file at HANDLES_FILE (default ./handles.txt), one per line, '#' comments ok.
func loadHandles() []string {
	if v := os.Getenv("IG_HANDLES"); v != "" {
		return splitClean(v, ",")
	}
	path := env("HANDLES_FILE", "handles.txt")
	f, err := os.Open(path)
	if err != nil {
		log.Printf("no handles source (IG_HANDLES unset, %s: %v) — starting empty", path, err)
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// allow a trailing '# comment' after a handle
		if i := strings.Index(line, "#"); i > 0 {
			line = strings.TrimSpace(line[:i])
		}
		out = append(out, strings.TrimPrefix(line, "@"))
	}
	return out
}

func splitClean(s, sep string) []string {
	var out []string
	for _, p := range strings.Split(s, sep) {
		if p = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p), "@")); p != "" {
			out = append(out, p)
		}
	}
	return out
}
