package main

import "time"

// Event is one extracted event. The JSON shape deliberately mirrors meetup-api's
// event so downstream consumers (the astoria-directory calendar) can treat both
// APIs the same way. `Source` + `Confidence` are the IG-specific additions:
// Source is the handle it came from; Confidence is how sure the LLM extraction is
// (a public calendar shouldn't publish a low-confidence date/venue unreviewed).
type Event struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	DateTime    string    `json:"dateTime"` // RFC3339 / ISO 8601
	EndTime     string    `json:"endTime,omitempty"`
	Location    *Location `json:"location,omitempty"`
	EventURL    string    `json:"eventUrl,omitempty"` // link to the source post
	Source      string    `json:"source"`             // the IG handle, e.g. "@astoriachess"
	PhotoURL    string    `json:"photoUrl,omitempty"`
	Confidence  string    `json:"confidence,omitempty"` // high | medium | low

	// srcPost is the originating post's shortcode. Unexported (never serialized) —
	// it exists only so extractEvents can merge the text (caption) and vision (flyer
	// OCR) passes per post. The shortcode can't be recovered from ID reliably because
	// shortcodes may contain '-' (e.g. "DbB-60-JCuz"), which the ID slug-joins on.
	srcPost string
}

type Location struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"`
	City    string `json:"city,omitempty"`
	State   string `json:"state,omitempty"`
}

// Cache holds, per handle, the raw fetched profile+posts and the extracted events,
// plus when we last refreshed.
type Cache struct {
	RawByHandle map[string]*Profile // raw fetched data (bio, links, posts) — for /api/raw + LLM input
	ByHandle    map[string][]Event  // extracted events (empty until the LLM step lands)
	LastUpdated time.Time
}

// Profile is one Instagram account's public data: bio + link-in-bio + recent posts.
// Populated either by the cookie-free fetcher (fetch.go) or by Apify (apify.go);
// the JSON tags match Apify's field names because that is also the on-disk cache
// format in cache.json, and renaming them would invalidate every cached entry.
type Profile struct {
	Username    string `json:"username"`
	FullName    string `json:"fullName"`
	Biography   string `json:"biography"`
	ExternalURL string `json:"externalUrl"`
	Followers   int    `json:"followersCount"`
	URL         string `json:"url"`
	Private     bool   `json:"private"`
	Posts       []Post `json:"latestPosts"`
}

// Post is one recent post. Caption is the text the LLM reads for event details;
// Images are the carousel slide URLs (flyer roundups put the events in the graphics,
// not the caption — those get an OCR/vision pass, see vision.go).
type Post struct {
	ID            string   `json:"id"`
	ShortCode     string   `json:"shortCode"`
	Caption       string   `json:"caption"`
	Timestamp     string   `json:"timestamp"` // RFC3339, the post's date — anchors relative dates
	URL           string   `json:"url"`
	DisplayURL    string   `json:"displayUrl"` // cover image -> Event.PhotoURL
	Images        []string `json:"images"`     // all carousel slides
	Type          string   `json:"type"`       // "Image" | "Sidecar" (carousel) | "Video"
	LocationName  string   `json:"locationName"`
	OwnerUsername string   `json:"ownerUsername"` // groups posts by handle
	IsPinned      bool     `json:"isPinned"`
	Hashtags      []string `json:"hashtags"`
	Mentions      []string `json:"mentions"`
}

// slideURLs returns the images to OCR for this post: the full carousel if present,
// else the single cover image. IG CDN URLs are public (no auth) but expire, so they
// are downloaded fresh each vision pass.
func (p *Post) slideURLs() []string {
	if len(p.Images) > 0 {
		return p.Images
	}
	if p.DisplayURL != "" {
		return []string{p.DisplayURL}
	}
	return nil
}
