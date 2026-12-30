package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Instagram's public web app id. Sent by every browser request to the /api/v1
// endpoints; without it they 401. This is a public constant, not a credential.
const igAppID = "936619743392459"

// The UA is a plain desktop Chrome string. Go's own TLS fingerprint was verified
// to be accepted by these endpoints (2026-07-24), so no uTLS/curl_cffi-style
// impersonation is needed — which is why this package has no dependencies.
const igUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// errThrottled means Instagram asked us to slow down. It is transient and recovers
// on its own — callers must keep their last good data rather than treating the
// handle as empty.
var errThrottled = errors.New("instagram: throttled (require_login)")

// guestSession holds a self-minted csrftoken. This is NOT a login: anonymous
// clients generate a random token and echo it in both the cookie and the header.
// Omitting it is what makes Instagram throttle aggressively.
type guestSession struct {
	csrf   string
	client *http.Client
}

const csrfAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func newGuestSession() *guestSession {
	b := make([]byte, 32)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(csrfAlphabet))))
		if err != nil {
			// crypto/rand failing is not recoverable and not worth a plumbed error
			// for a token whose only job is to look like a browser's.
			panic(fmt.Sprintf("csrf mint: %v", err))
		}
		b[i] = csrfAlphabet[n.Int64()]
	}
	return &guestSession{
		csrf:   string(b),
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// get performs a guest GET and returns the raw body. referer may be "".
func (s *guestSession) get(url, referer string) ([]byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", igUserAgent)
	req.Header.Set("x-ig-app-id", igAppID)
	req.Header.Set("x-csrftoken", s.csrf)
	req.Header.Set("Cookie", "csrftoken="+s.csrf)
	req.Header.Set("x-asbd-id", "129477")
	req.Header.Set("x-ig-www-claim", "0")
	req.Header.Set("x-requested-with", "XMLHttpRequest")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}

	// Throttling shows up as 401, but ALSO as a 200 carrying a require_login body,
	// so the body is always checked.
	if isThrottleBody(body) {
		return nil, errThrottled
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: HTTP %d", errThrottled, resp.StatusCode)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(body))
	}
	return body, nil
}

// isThrottleBody reports whether a response body is Instagram's back-off message.
// Checked independently of status code because it arrives with 200s too.
func isThrottleBody(b []byte) bool {
	// "message" is a string in most throttle bodies, but Instagram sometimes sends
	// it as an object instead (e.g. {"code":"rate_limit"}). json.Unmarshal decodes
	// fields left-to-right and stops at the first type mismatch, but everything
	// decoded *before* that point is still valid — so a struct with Message string
	// gets RequireLogin set correctly and then returns a non-nil UnmarshalTypeError
	// for message. Bailing out on any non-nil error here would silently discard a
	// correctly-decoded require_login:true. So RequireLogin is decoded into its own
	// probe (only a genuinely malformed body, e.g. non-JSON, fails to decode it at
	// all) and checked first; Message is decoded separately and best-effort — if it
	// isn't a plain string, the "please wait" substring check is simply skipped
	// rather than losing the whole probe. Do not collapse this back into one struct
	// with an early return on error.
	var login struct {
		RequireLogin bool `json:"require_login"`
	}
	if err := json.Unmarshal(b, &login); err != nil {
		return false
	}
	if login.RequireLogin {
		return true
	}

	var msg struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(b, &msg); err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(msg.Message), "please wait a few minutes")
}

func snippet(b []byte) string {
	const max = 160
	s := strings.TrimSpace(string(b))
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}
