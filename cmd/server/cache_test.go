package main

import (
	"os"
	"sort"
	"testing"
	"time"
)

// A pre-seeded extraction cache must be used without calling the `claude` CLI.
// If the cache path were broken, extractEvents would shell out to claude (slow,
// and it would not return our sentinel), so a match proves the hit path.
func TestExtractCacheHit(t *testing.T) {
	extractStore = map[string][]llmEvent{}
	usedHashes = map[string]bool{}

	p := &Profile{
		Username: "testhandle",
		Posts: []Post{
			{ID: "1", ShortCode: "abc", Caption: "come to our thing", Timestamp: "2026-07-19T00:00:00Z", URL: "https://insta/p/abc", DisplayURL: "https://img/abc.jpg"},
		},
	}
	seed := []llmEvent{{Title: "Seeded Event", DateTime: "2999-01-01", PostIndex: 1, Confidence: "high"}}
	extractStore[hashStr(buildExtractPrompt(p))] = seed

	got := extractEvents(p)
	if len(got) != 1 || got[0].Title != "Seeded Event" {
		t.Fatalf("cache miss — expected the seeded event, got %+v", got)
	}
	if got[0].EventURL != "https://insta/p/abc" || got[0].PhotoURL != "https://img/abc.jpg" {
		t.Fatalf("mapping did not re-attach post URL/photo on a cache hit: %+v", got[0])
	}
}

// TestSeedBiosFromRawMigratesPreBiosKeyCache is Finding 2: a cache.json written by
// the old Apify-only path has no top-level "bios" key, but each rawByHandle entry
// may still carry a real biography scraped at the time. Without seeding, bioStore
// starts empty and the very next free-fetcher sweep would negative-cache an empty
// bio for any handle whose bio endpoint permanently fails (Business accounts),
// destroying the only copy on disk. seedBiosFromRaw must recover it.
func TestSeedBiosFromRawMigratesPreBiosKeyCache(t *testing.T) {
	oldBioStore := bioStore
	bioStore = map[string]bioEntry{}
	t.Cleanup(func() { bioStore = oldBioStore })

	p := persisted{
		// No Bios field set at all — mirrors a pre-migration cache.json.
		RawByHandle: map[string]*Profile{
			"astorialive": {
				Username:    "astorialive",
				Biography:   "Astoria's community flyer board",
				ExternalURL: "https://linktr.ee/astorialive",
				FullName:    "Astoria Live",
			},
			"post:abc123": { // must be skipped — not a handle
				Username:  "someone",
				Biography: "should never end up in bioStore",
			},
			"nobio": {
				Username: "nobio", // empty Biography — nothing to seed
			},
		},
	}

	seedBiosFromRaw(p)

	got, ok := bioStore["astorialive"]
	if !ok {
		t.Fatalf("bioStore[astorialive] missing after seeding; keys=%v", bioStoreKeys())
	}
	if got.Biography != "Astoria's community flyer board" {
		t.Errorf("Biography = %q, want the rawByHandle value", got.Biography)
	}
	if got.ExternalURL != "https://linktr.ee/astorialive" {
		t.Errorf("ExternalURL = %q, want the rawByHandle value", got.ExternalURL)
	}
	if !got.FetchedAt.IsZero() {
		t.Errorf("FetchedAt = %v, want zero so the entry is still considered stale and refreshed on schedule", got.FetchedAt)
	}
	if _, ok := bioStore["post:abc123"]; ok {
		t.Errorf("post:-prefixed key leaked into bioStore — those are one-off posts, not handles")
	}
	if _, ok := bioStore["nobio"]; ok {
		t.Errorf("a handle with no biography should not get a bioStore entry")
	}
}

// TestSeedBiosFromRawNeverOverridesExistingBiosEntry proves the "bios" key (when
// present) is authoritative: a handle already in bioStore — whether it arrived via
// p.Bios or was already resident — must never be clobbered by the rawByHandle
// fallback, even if the raw biography differs.
func TestSeedBiosFromRawNeverOverridesExistingBiosEntry(t *testing.T) {
	oldBioStore := bioStore
	authoritative := bioEntry{Biography: "AUTHORITATIVE FROM BIOS KEY", FetchedAt: time.Now()}
	bioStore = map[string]bioEntry{"astorialive": authoritative}
	t.Cleanup(func() { bioStore = oldBioStore })

	p := persisted{
		RawByHandle: map[string]*Profile{
			"astorialive": {Username: "astorialive", Biography: "STALE RAW VALUE — must lose"},
		},
	}

	seedBiosFromRaw(p)

	if got := bioStore["astorialive"]; got.Biography != "AUTHORITATIVE FROM BIOS KEY" {
		t.Errorf("Biography = %q, want the pre-existing bios entry to win", got.Biography)
	}
}

func bioStoreKeys() []string {
	out := make([]string, 0, len(bioStore))
	for k := range bioStore {
		out = append(out, k)
	}
	return out
}

// loadCache must actually WIRE UP the bio migration, not merely have the function
// available. This is the guard the unit tests on seedBiosFromRaw cannot provide:
// deleting the seedBiosFromRaw call from loadCache leaves every other test passing
// while silently reintroducing a one-shot, irreversible data loss (the pre-bios-key
// cache.json on the live service holds the only copy of those bios).
//
// Mixed-case handle on purpose: bioStore is keyed lowercased, rawByHandle is not.
func TestLoadCacheWiresUpBioMigration(t *testing.T) {
	old := bioStore
	bioStore = map[string]bioEntry{}
	t.Cleanup(func() { bioStore = old })

	// An old-format cache: no "bios" key, but a biography inside rawByHandle.
	oldFormat := `{
	  "handles": ["AstoriaChess"],
	  "rawByHandle": {
	    "AstoriaChess": {"username":"AstoriaChess","biography":"Chess every Wednesday 6pm-10pm","externalUrl":"https://linktr.ee/x"},
	    "post:abc123": {"username":"someone","biography":"should be skipped"}
	  },
	  "lastUpdated": "2026-07-24T04:02:42Z"
	}`
	path := t.TempDir() + "/cache.json"
	if err := os.WriteFile(path, []byte(oldFormat), 0o644); err != nil {
		t.Fatalf("write temp cache: %v", err)
	}
	t.Setenv("CACHE_FILE", path)

	loadCache()

	got, ok := bioStore["astoriachess"]
	if !ok {
		t.Fatalf("loadCache did not seed the bio; bioStore keys = %v", keysOfBios())
	}
	if got.Biography != "Chess every Wednesday 6pm-10pm" {
		t.Errorf("Biography = %q, want the migrated text", got.Biography)
	}
	if got.ExternalURL != "https://linktr.ee/x" {
		t.Errorf("ExternalURL = %q, want it carried over too", got.ExternalURL)
	}
	if !got.FetchedAt.IsZero() {
		t.Errorf("FetchedAt = %v, want zero so the normal weekly cadence still refetches", got.FetchedAt)
	}
	if _, bad := bioStore["post:abc123"]; bad {
		t.Error("post:-prefixed key was seeded; those are one-off posts, not handles")
	}
}

func keysOfBios() []string {
	out := make([]string, 0, len(bioStore))
	for k := range bioStore {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
