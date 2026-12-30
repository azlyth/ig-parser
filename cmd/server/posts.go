package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Single-post support: turn individual Instagram POST urls (posts.txt) into one-off
// events, for events posted by accounts we don't track as full handles. Reuses the
// whole handle pipeline — a post is fetched via the same Apify actor (resultsType
// "posts", so carousel images come through for the vision pass) and run through the
// same extractEvents. Post-derived events live in the served cache under a
// "post:<shortcode>" key alongside the handle buckets, so /api/upcoming picks them
// up with no consumer change.

func postsFile() string { return env("POSTS_FILE", "posts.txt") }

// _postShortcode pulls the shortcode from an IG post/reel/tv URL.
var _postShortcode = regexp.MustCompile(`instagram\.com/(?:p|reel|tv)/([^/?#]+)`)

// postShortcode returns the shortcode of an IG post URL, or "" if it isn't one.
func postShortcode(url string) string {
	if m := _postShortcode.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

// loadPosts reads posts.txt into a list of post URLs (blank lines + '#' comments
// skipped, inline comments trimmed). A missing file just means the feature is off.
func loadPosts() []string {
	b, err := os.ReadFile(postsFile())
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// fetchPosts fetches specific posts by URL in one Apify run, then keeps only the
// posts whose shortcode was actually requested (the actor can over-return a
// profile's recent posts when handed a post URL).
func fetchPosts(token string, urls []string) ([]Post, error) {
	if token == "" {
		return nil, fmt.Errorf("APIFY_TOKEN not set")
	}
	if len(urls) == 0 {
		return nil, nil
	}
	want := map[string]bool{}
	for _, u := range urls {
		if sc := postShortcode(u); sc != "" {
			want[sc] = true
		}
	}
	var items []Post
	if err := apifyRun(token, map[string]any{
		"directUrls": urls, "resultsType": "posts", "resultsLimit": 1,
	}, &items); err != nil {
		return nil, err
	}
	var out []Post
	for i := range items {
		if items[i].ShortCode != "" && want[items[i].ShortCode] {
			out = append(out, items[i])
		}
	}
	return out, nil
}
