package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"strings"
	"time"
)

// Persistent cache — two wins:
//   1. LLM extraction cache: a handle's extraction is keyed by a hash of the exact
//      prompt (bio + captions + timestamps). Captions don't change between refreshes,
//      so a handle with no new posts is a cache HIT → zero `claude` calls. This is
//      the expensive part (metered credit pool), so it's the main saving.
//   2. Served-state persistence: the last scan + events survive a restart/redeploy,
//      so the service serves immediately and skips a redundant fetch+LLM run when the
//      last refresh is still fresh (younger than the interval) and the handle set
//      hasn't changed. Adding a handle forces a refresh so the new account is scanned.
//
// The scan itself runs once per refresh regardless — you must re-fetch to see new
// posts (slow on the default free fetcher, $ on the Apify fallback) — but
// persistence means restarts don't each trigger a fresh run.

// extractStore maps promptHash -> the LLM's raw output for that handle. Guarded by
// extractMu (declared with the served cache mutex in main.go's var block is avoided;
// keep its own). usedHashes tracks which keys this refresh touched, for pruning.
var (
	extractStore = map[string][]llmEvent{}
	usedHashes   = map[string]bool{}
	lastHandles  []string // the handle set the persisted cache was built for
	lastPosts    []string // the posts.txt set the persisted cache was built for
)

type persisted struct {
	Handles     []string              `json:"handles"`
	Posts       []string              `json:"posts"`
	Extract     map[string][]llmEvent `json:"extract"`
	RawByHandle map[string]*Profile   `json:"rawByHandle"`
	ByHandle    map[string][]Event    `json:"byHandle"`
	LastUpdated time.Time             `json:"lastUpdated"`
	Bios        map[string]bioEntry   `json:"bios"`
}

func cacheFile() string { return env("CACHE_FILE", "cache.json") }

func hashStr(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8]) // 16 hex chars is plenty to key a handful of handles
}

// loadCache hydrates the served cache + extraction cache from disk at startup.
func loadCache() {
	b, err := os.ReadFile(cacheFile())
	if err != nil {
		log.Printf("cache: none on disk (%v) — cold start", err)
		return
	}
	var p persisted
	if err := json.Unmarshal(b, &p); err != nil {
		log.Printf("cache: unreadable (%v) — ignoring", err)
		return
	}
	if p.Extract != nil {
		extractStore = p.Extract
	}
	if p.Bios != nil {
		bioStore = p.Bios
	}
	seedBiosFromRaw(p)
	lastHandles = p.Handles
	lastPosts = p.Posts
	cacheMu.Lock()
	if p.RawByHandle != nil {
		cache.RawByHandle = p.RawByHandle
	}
	if p.ByHandle != nil {
		cache.ByHandle = p.ByHandle
	}
	cache.LastUpdated = p.LastUpdated
	cacheMu.Unlock()
	log.Printf("cache: loaded %d extractions, %d profiles, last refresh %s",
		len(extractStore), nonNil(p.RawByHandle), p.LastUpdated.Format(time.RFC3339))
}

// seedBiosFromRaw is a one-time migration for a cache.json written before the
// weekly bio store existed (e.g. by the old Apify-only path): those files have no
// top-level "bios" key, but each rawByHandle entry may still carry a real
// Biography/ExternalURL scraped at the time. Without this, bioStore starts empty,
// every handle looks "due" for a bio fetch, and for accounts whose bio endpoint
// permanently 400s (Instagram Business accounts) the very next refresh would
// negative-cache an empty bio and overwrite the only copy on disk.
//
// Only seeds handles NOT already present in bioStore — an existing bios entry
// (including one loaded from p.Bios just above) is always authoritative. FetchedAt
// is left at its zero value so the seeded entry is still "stale" and gets picked up
// by the normal weekly refresh cadence; it just can never be clobbered by a failed
// or empty fetch in the meantime. "post:"-prefixed keys are one-off post entries,
// not handles, and are skipped.
func seedBiosFromRaw(p persisted) {
	for h, prof := range p.RawByHandle {
		if strings.HasPrefix(h, "post:") {
			continue
		}
		if prof == nil || prof.Biography == "" {
			continue
		}
		// bioStore is keyed lowercased (applyBios looks up strings.ToLower(handle)),
		// but rawByHandle carries whatever casing handles.txt used. Seeding under the
		// raw key would silently no-op the whole migration for a mixed-case handle.
		key := strings.ToLower(h)
		if _, have := bioStore[key]; have {
			continue
		}
		bioStore[key] = bioEntry{
			Biography:   prof.Biography,
			ExternalURL: prof.ExternalURL,
			FullName:    prof.FullName,
		}
		log.Printf("cache: seeded bio for @%s from rawByHandle (pre-bios-key cache migration)", h)
	}
}

// saveCache atomically writes the current served + extraction state to disk.
func saveCache(handles, posts []string) {
	cacheMu.RLock()
	p := persisted{
		Handles:     handles,
		Posts:       posts,
		Extract:     extractStore,
		RawByHandle: cache.RawByHandle,
		ByHandle:    cache.ByHandle,
		LastUpdated: cache.LastUpdated,
		Bios:        bioStore,
	}
	cacheMu.RUnlock()
	b, err := json.MarshalIndent(p, "", " ")
	if err != nil {
		log.Printf("cache: marshal failed: %v", err)
		return
	}
	tmp := cacheFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		log.Printf("cache: write failed: %v", err)
		return
	}
	if err := os.Rename(tmp, cacheFile()); err != nil {
		log.Printf("cache: rename failed: %v", err)
	}
}

// pruneExtract drops extraction entries no handle used this refresh (posts aged out
// of the fetch, or a handle removed) so the file doesn't grow without bound.
func pruneExtract() {
	for h := range extractStore {
		if !usedHashes[h] {
			delete(extractStore, h)
		}
	}
}

// lastRefresh is the timestamp of the last completed refresh (zero if never).
func lastRefresh() time.Time {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	return cache.LastUpdated
}

// cacheFresh reports whether the loaded cache is recent enough to serve without an
// immediate refresh (last refresh younger than the interval).
func cacheFresh(interval time.Duration) bool {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	return !cache.LastUpdated.IsZero() && time.Since(cache.LastUpdated) < interval
}

// sameHandles is set-equality on the two handle lists (order-insensitive).
func sameHandles(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]bool{}
	for _, h := range a {
		seen[h] = true
	}
	for _, h := range b {
		if !seen[h] {
			return false
		}
	}
	return true
}
