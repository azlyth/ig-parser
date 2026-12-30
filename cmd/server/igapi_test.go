package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewGuestSessionMintsToken(t *testing.T) {
	s := newGuestSession()
	if len(s.csrf) != 32 {
		t.Fatalf("csrf length = %d, want 32", len(s.csrf))
	}
	if s2 := newGuestSession(); s2.csrf == s.csrf {
		t.Fatal("two sessions minted the same csrftoken; it must be random")
	}
}

func TestGuestGetSendsRequiredHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	s := newGuestSession()
	if _, err := s.get(srv.URL, "https://www.instagram.com/someone/"); err != nil {
		t.Fatalf("get() error = %v", err)
	}

	if got.Get("x-ig-app-id") != igAppID {
		t.Errorf("x-ig-app-id = %q, want %q", got.Get("x-ig-app-id"), igAppID)
	}
	if got.Get("x-csrftoken") != s.csrf {
		t.Errorf("x-csrftoken = %q, want %q", got.Get("x-csrftoken"), s.csrf)
	}
	if c := got.Get("Cookie"); !strings.Contains(c, "csrftoken="+s.csrf) {
		t.Errorf("Cookie = %q, want it to carry csrftoken=%s", c, s.csrf)
	}
	if got.Get("Referer") != "https://www.instagram.com/someone/" {
		t.Errorf("Referer = %q", got.Get("Referer"))
	}
	if got.Get("User-Agent") == "" {
		t.Error("User-Agent must not be empty")
	}
}

func TestGuestGetDetectsThrottleByStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Please wait a few minutes before you try again.","require_login":true,"status":"fail"}`))
	}))
	defer srv.Close()

	if _, err := newGuestSession().get(srv.URL, ""); !errors.Is(err, errThrottled) {
		t.Fatalf("get() error = %v, want errThrottled", err)
	}
}

func TestGuestGetDetectsThrottleInBodyDespite200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"message":"Please wait a few minutes before you try again.","require_login":true,"status":"fail"}`))
	}))
	defer srv.Close()

	if _, err := newGuestSession().get(srv.URL, ""); !errors.Is(err, errThrottled) {
		t.Fatalf("get() error = %v, want errThrottled (200 with a require_login body)", err)
	}
}

func TestGuestGetDetectsThrottleWhenMessageIsObject(t *testing.T) {
	// Instagram sometimes sends "message" as an object (e.g. {"code":"rate_limit"})
	// instead of a string. json.Unmarshal still sets RequireLogin correctly before
	// failing on the message field's type mismatch — that must not hide the throttle.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"require_login":true,"message":{"code":"rate_limit"},"status":"fail"}`))
	}))
	defer srv.Close()

	if _, err := newGuestSession().get(srv.URL, ""); !errors.Is(err, errThrottled) {
		t.Fatalf("get() error = %v, want errThrottled (200 with require_login and an object message)", err)
	}
}

func TestGuestGetReturnsBodyOnSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[],"status":"ok"}`))
	}))
	defer srv.Close()

	b, err := newGuestSession().get(srv.URL, "")
	if err != nil {
		t.Fatalf("get() error = %v", err)
	}
	if !strings.Contains(string(b), `"status":"ok"`) {
		t.Fatalf("body = %q", b)
	}
}

func TestIsThrottleBodyNonJSONReturnsFalse(t *testing.T) {
	if isThrottleBody([]byte("<html>not json at all</html>")) {
		t.Fatal("isThrottleBody(non-JSON) = true, want false")
	}
}

func TestGuestGetNonThrottleErrorIsNotThrottled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"Asset asset://laser.provider/ig_business_category_subvertical has been deleted. You cannot use this schema","status":"fail"}`))
	}))
	defer srv.Close()

	_, err := newGuestSession().get(srv.URL, "")
	if err == nil {
		t.Fatal("expected an error for HTTP 400")
	}
	if errors.Is(err, errThrottled) {
		t.Fatal("a 400 business-schema error must NOT be classified as throttling")
	}
}
