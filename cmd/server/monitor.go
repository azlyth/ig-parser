package main

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"
)

// Push heartbeats to an Uptime Kuma instance (optional). ig-parser is loopback-only and
// its refresh is an in-process loop (no systemd timer to hang an ExecStartPost on),
// so the service pushes its own heartbeats — the same "job pinged, so it's up"
// convention the timer jobs use, just self-emitted. Both are no-ops if their env URL
// is unset, so local runs and the tests don't ping anything.
//
//	KUMA_PUSH_LIVE    — liveness: self-probes /health every 5m; a dead/wedged
//	                    server stops pinging → Kuma flips DOWN after its window.
//	KUMA_PUSH_REFRESH — refresh: pinged on each successful refresh (DOWN if the run
//	                    produced 0 events), so a stuck fetch/LLM pipeline trips it.

func kumaLiveURL() string    { return os.Getenv("KUMA_PUSH_LIVE") }
func kumaRefreshURL() string { return os.Getenv("KUMA_PUSH_REFRESH") }

// startHeartbeats begins the liveness loop (no-op if KUMA_PUSH_LIVE unset).
func startHeartbeats(port string) {
	if kumaLiveURL() == "" {
		log.Print("heartbeats: KUMA_PUSH_LIVE unset — liveness pings disabled")
		return
	}
	go func() {
		time.Sleep(10 * time.Second) // let the HTTP server bind before the first probe
		probeAndPush(port)
		for range time.Tick(5 * time.Minute) {
			probeAndPush(port)
		}
	}()
}

// probeAndPush GETs our own /health and reports up/down to Kuma — this catches a
// wedged server (ticker alive but HTTP not serving), not just a live process.
func probeAndPush(port string) {
	c := &http.Client{Timeout: 8 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		pushKuma(kumaLiveURL(), "down", err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		pushKuma(kumaLiveURL(), "down", fmt.Sprintf("HTTP %d", resp.StatusCode))
		return
	}
	pushKuma(kumaLiveURL(), "up", "OK")
}

// pushRefreshHeartbeat reports the outcome of a completed refresh.
func pushRefreshHeartbeat(upcoming, past int) {
	if kumaRefreshURL() == "" {
		return
	}
	if upcoming+past == 0 {
		pushKuma(kumaRefreshURL(), "down", "refresh produced 0 events")
		return
	}
	pushKuma(kumaRefreshURL(), "up", fmt.Sprintf("%du/%dp events", upcoming, past))
}

// pushKuma fires one Kuma push (GET /api/push/<token>?status=&msg=). Best-effort.
func pushKuma(base, status, msg string) {
	u := base
	sep := "?"
	if containsRune(base, '?') {
		sep = "&"
	}
	u += sep + "status=" + status + "&msg=" + url.QueryEscape(msg)
	c := &http.Client{Timeout: 10 * time.Second}
	resp, err := c.Get(u)
	if err != nil {
		log.Printf("kuma push failed: %v", err)
		return
	}
	resp.Body.Close()
}

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}
