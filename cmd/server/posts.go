package main

import (
	"errors"
	"log"
	"os"
	"regexp"
	"strings"
)

// Single-post support: turn individual Instagram POST urls (posts.txt) into one-off
// events, for events posted by accounts we don't track as full handles. Reuses the
// whole handle pipeline — a post is read from its own page (fetchPosts below) and
// run through the same extractEvents. Post-derived events live in the served cache under a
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

// fetchPosts loads each post's own page (the same logged-out page load the handle
// sweep uses for post details) and returns the posts it could read. The page
// carries the caption, timestamp, location, slides and the owner's username, so a
// post URL needs nothing else. Paced like every other post-page fetch. A post that
// fails is simply absent; refreshPosts keeps its last good scan.
func fetchPosts(codes []string) []Post {
	if len(codes) == 0 {
		return nil
	}
	sess := newGuestSession()
	var out []Post
	for _, code := range codes {
		pace(postDelay())
		body, err := sess.getPage(postPageURL(code))
		if err != nil {
			log.Printf("fetch: post %s page failed (%v)", code, err)
			if errors.Is(err, errThrottled) {
				break // don't turn one throttle into several
			}
			continue
		}
		it, err := parsePostPage(body)
		if err != nil {
			log.Printf("fetch: post %s page unparseable (%v)", code, err)
			continue
		}
		out = append(out, it.toPost(""))
	}
	return out
}
