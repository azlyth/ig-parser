package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const apifyActor = "apify~instagram-scraper"

// apifyFetchProfiles gets each account's profile + recent posts, keyed by lowercased
// username, via TWO Apify passes (both batch all handles in one run each):
//   - "details" → profile bio/link (the "posts" pass carries no bio).
//   - "posts"   → posts WITH carousel slide images (the "details" pass omits them,
//     and event roundups put the events in the flyer images, not the caption).
//
// Posts come from the "posts" pass (has images); "details".latestPosts is a fallback
// for a handle the posts pass misses. A handle needs at least one pass to appear.
func apifyFetchProfiles(token string, handles []string, postsPerHandle int) (map[string]*Profile, error) {
	if token == "" {
		return nil, fmt.Errorf("APIFY_TOKEN not set")
	}
	if len(handles) == 0 {
		return map[string]*Profile{}, nil
	}
	urls := make([]string, len(handles))
	for i, h := range handles {
		urls[i] = "https://www.instagram.com/" + h + "/"
	}

	// Pass 1: profile details (bio/link). Decodes as []Profile.
	var details []Profile
	if err := apifyRun(token, map[string]any{
		"directUrls": urls, "resultsType": "details", "resultsLimit": postsPerHandle,
	}, &details); err != nil {
		return nil, fmt.Errorf("apify details: %w", err)
	}

	// Pass 2: posts with images. Decodes as flat []Post carrying ownerUsername.
	var postItems []Post
	if err := apifyRun(token, map[string]any{
		"directUrls": urls, "resultsType": "posts", "resultsLimit": postsPerHandle,
	}, &postItems); err != nil {
		return nil, fmt.Errorf("apify posts: %w", err)
	}
	postsBy := map[string][]Post{}
	for _, p := range postItems {
		u := strings.ToLower(p.OwnerUsername)
		postsBy[u] = append(postsBy[u], p)
	}

	out := make(map[string]*Profile, len(details))
	for i := range details {
		pr := details[i]
		u := strings.ToLower(pr.Username)
		if imgPosts := postsBy[u]; len(imgPosts) > 0 {
			pr.Posts = imgPosts // richer: carousel images + locationName
		}
		out[u] = &pr
	}
	// A handle the details pass missed but the posts pass found: synthesize a
	// minimal profile so its posts (and their flyers) still get processed.
	for u, imgPosts := range postsBy {
		if _, ok := out[u]; !ok && len(imgPosts) > 0 {
			out[u] = &Profile{Username: imgPosts[0].OwnerUsername, Posts: imgPosts}
		}
	}
	return out, nil
}

// apifyRun POSTs one synchronous actor run and decodes the dataset items into dst.
func apifyRun(token string, input map[string]any, dst any) error {
	body, _ := json.Marshal(input)
	// The token goes in a header, not the query string: Go puts the request URL in
	// transport errors, and those are logged.
	url := fmt.Sprintf("https://api.apify.com/v2/acts/%s/run-sync-get-dataset-items", apifyActor)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 5 * time.Minute} // actor cold start + scrape can be slow
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("decode items: %w", err)
	}
	return nil
}
