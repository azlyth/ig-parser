package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRefreshFallsBackWhenHandleMissingFromFetchResult is Finding 1: the free
// fetcher (unlike the old all-or-nothing Apify path) can come back having simply
// omitted a handle entirely — throttled, unparseable, or cut off by the sweep
// deadline — rather than returning a shell profile. When that handle already has a
// prior good scan in cache.RawByHandle, refresh()'s fallback branch must serve that
// prior scan rather than dereferencing the nil profile from the fetch result.
//
// Pre-fix, this panics: prev != nil (so the "no prior data" continue doesn't fire),
// but the log.Printf on the next line dereferences len(p.Posts) with p == nil.
func TestRefreshFallsBackWhenHandleMissingFromFetchResult(t *testing.T) {
	profile, err := os.ReadFile("testdata/profile_thebonniebar.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	// serveFeed (fetch_test.go) points igBaseURL at the stub, zeroes the fetch
	// pacing/cooldown envs, and resets bioStore + the raw cache — everything
	// needed to keep this test hermetic and fast with no real network traffic.
	serveFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/good/") {
			w.Write(profile)
			return
		}
		// Every other request (the "missing" handle's profile page, and every
		// post page) fails, so "missing" is entirely absent from the fetch
		// result and "good" is built from profile-page data alone.
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("<html>Sorry, this page isn't available.</html>"))
	})
	t.Setenv("IG_FETCHER", "free")
	t.Setenv("OCR_IMAGES", "off") // no vision pass — keep this test to the fallback logic
	t.Setenv("CACHE_FILE", filepath.Join(t.TempDir(), "cache.json"))

	// Reset the package-level served + extraction caches so this test is hermetic
	// and doesn't depend on (or pollute) other tests' state.
	origCache, origExtractStore, origUsedHashes := cache, extractStore, usedHashes
	t.Cleanup(func() {
		cache, extractStore, usedHashes = origCache, origExtractStore, origUsedHashes
	})
	extractStore = map[string][]llmEvent{}
	usedHashes = map[string]bool{}

	prevMissing := &Profile{
		Username: "missing",
		Posts: []Post{
			{ID: "old1", ShortCode: "old1", Caption: "old good scan", Timestamp: "2026-07-01T00:00:00Z"},
		},
	}
	cache = Cache{
		RawByHandle: map[string]*Profile{"missing": prevMissing},
		ByHandle:    map[string][]Event{},
	}

	// Seed the extraction cache for both profiles' exact prompts so extractEvents
	// hits the cache instead of shelling out to the real `claude` CLI (slow, and it
	// would draw on the metered programmatic-credit pool for no reason in a unit
	// test). The "good" handle's profile is built by the very same code refresh()
	// will run against the same stub, so the prompt hash matches exactly.
	extractStore[hashStr(buildExtractPrompt(prevMissing))] = []llmEvent{}
	goodProfile, err := fetchOneProfile(newGuestSession(), "good", 12, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("fetchOneProfile(good): %v", err)
	}
	extractStore[hashStr(buildExtractPrompt(goodProfile))] = []llmEvent{}

	// This must not panic. Reaching the assertions below is itself proof of the fix.
	refresh("", []string{"good", "missing"})

	cacheMu.RLock()
	got := cache.RawByHandle["missing"]
	cacheMu.RUnlock()
	if got != prevMissing {
		t.Fatalf("cache.RawByHandle[missing] = %+v, want the retained prior scan (%+v)", got, prevMissing)
	}
}
