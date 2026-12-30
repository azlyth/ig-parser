package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Page-embedded data: the logged-out access path since 2026-09.
//
// On 2026-09-03 Instagram closed the logged-out JSON endpoints
// (/api/v1/feed/user/…, /api/v1/users/web_profile_info/) — they now answer
// 401 {"require_login":true} to everyone, even a real browser session with all
// its cookies (verified via DevTools on 2026-09-09; it's not IP, TLS or UA
// keyed). What still works is the HTML: a profile page embeds its latest ~12
// posts (code, caption, media type, cover) plus the bio in
// <script type="application/json"> blobs, and a post page embeds that post's
// full media node (taken_at, location, carousel slides). The catch is the
// request must look like a browser NAVIGATION — Accept: text/html plus the
// Sec-Fetch-* headers. With a bare User-Agent the same URL returns a 200 shell
// with the blobs stripped out (bisected: Accept + Sec-Fetch-* is the minimum).

// errNoEmbeddedData means the page came back without the data blob we need —
// either the request didn't look browser-like enough, or Instagram changed the
// page. It is NOT a throttle: retrying without changing anything won't help.
var errNoEmbeddedData = errors.New("instagram: page has no embedded data")

// flexInt decodes a JSON number OR a numeric string. The profile blob ships
// media_type as "8" while the post page ships 8.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("flexInt: %q is not a number", s)
	}
	*f = flexInt(n)
	return nil
}

// pageUser is the bio-bearing user node from a profile page
// (data.xig_user_by_username).
type pageUser struct {
	Username    string `json:"username"`
	FullName    string `json:"full_name"`
	Biography   string `json:"biography"`
	IsPrivate   bool   `json:"is_private"`
	ExternalURL string `json:"-"`
	BioLinks    []struct {
		URL string `json:"url"`
	} `json:"bio_links"`
}

// pageProfile is what a profile page yields: the account and its latest posts.
type pageProfile struct {
	User  pageUser
	Items []igItem
}

var scriptJSONRe = regexp.MustCompile(`(?s)<script type="application/json"[^>]*>(.*?)</script>`)

// jsonBlobs returns every <script type="application/json"> body in the page,
// decoded. Undecodable blobs are skipped.
func jsonBlobs(html []byte) []any {
	var out []any
	for _, m := range scriptJSONRe.FindAllSubmatch(html, -1) {
		var v any
		if err := json.Unmarshal(m[1], &v); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// findKey depth-first searches decoded JSON for the first object holding key and
// returns that object's value for it.
func findKey(v any, key string) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		if x, ok := t[key]; ok {
			return x, true
		}
		for _, x := range t {
			if r, ok := findKey(x, key); ok {
				return r, true
			}
		}
	case []any:
		for _, x := range t {
			if r, ok := findKey(x, key); ok {
				return r, true
			}
		}
	}
	return nil, false
}

// reshape round-trips a decoded subtree into a typed struct.
func reshape(v any, dst any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

// parseProfilePage extracts the timeline and bio embedded in a profile page.
func parseProfilePage(html []byte) (*pageProfile, error) {
	pp := &pageProfile{}
	var gotTimeline bool
	for _, blob := range jsonBlobs(html) {
		if !gotTimeline {
			if conn, ok := findKey(blob, "polaris_ordered_timeline_connection"); ok {
				var c struct {
					Edges []struct {
						Node igItem `json:"node"`
					} `json:"edges"`
				}
				if err := reshape(conn, &c); err != nil {
					return nil, fmt.Errorf("decode timeline: %w", err)
				}
				for _, e := range c.Edges {
					pp.Items = append(pp.Items, e.Node)
				}
				gotTimeline = true
			}
		}
		if pp.User.Username == "" {
			if u, ok := findKey(blob, "xig_user_by_username"); ok {
				if m, isMap := u.(map[string]any); isMap {
					if _, hasBio := m["biography"]; hasBio {
						var pu pageUser
						if err := reshape(u, &pu); err == nil {
							if len(pu.BioLinks) > 0 {
								pu.ExternalURL = pu.BioLinks[0].URL
							}
							pp.User = pu
						}
					}
				}
			}
		}
	}
	if !gotTimeline {
		return nil, errNoEmbeddedData
	}
	return pp, nil
}

// parsePostPage extracts the full media node embedded in a /p/<code>/ page.
func parsePostPage(html []byte) (*igItem, error) {
	for _, blob := range jsonBlobs(html) {
		media, ok := findKey(blob, "xig_polaris_media")
		if !ok {
			continue
		}
		node := media
		if inner, ok := findKey(media, "if_not_gated_logged_out"); ok && inner != nil {
			node = inner
		}
		var it igItem
		if err := reshape(node, &it); err != nil {
			return nil, fmt.Errorf("decode media: %w", err)
		}
		if it.Code == "" {
			continue
		}
		return &it, nil
	}
	return nil, errNoEmbeddedData
}

// igEpochMS is Instagram's ID epoch (2011-08-24T21:07:01.721Z). A media pk's
// upper bits are milliseconds since then — minutes off the published taken_at,
// good enough as a fallback anchor for relative dates.
const igEpochMS = 1314220021721

func pkTimestamp(pk string) time.Time {
	n, err := strconv.ParseInt(pk, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	ms := (n >> 23) + igEpochMS
	return time.UnixMilli(ms).UTC()
}

// errLoginWall is raised from CheckRedirect when Instagram bounces a page to
// the login screen — the page-level equivalent of require_login.
var errLoginWall = errors.New("instagram: redirected to login")

var pageClient = &http.Client{
	Timeout: 45 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(req.URL.Path, "/accounts/login") {
			return errLoginWall
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// getPage fetches a page as a browser navigation would: no XHR headers, but the
// Accept + Sec-Fetch-* set that makes Instagram embed the data blobs.
func (s *guestSession) getPage(url string) ([]byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", igUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Cookie", "csrftoken="+s.csrf)

	resp, err := pageClient.Do(req)
	if err != nil {
		if errors.Is(err, errLoginWall) {
			return nil, fmt.Errorf("%w: login wall", errThrottled)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: HTTP %d", errThrottled, resp.StatusCode)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(body))
	}
	return body, nil
}
