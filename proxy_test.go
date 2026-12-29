package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAppProxyRewrite(t *testing.T) {
	var got *http.Request
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		io.WriteString(w, "ok")
	}))
	defer up.Close()
	a := &app{ID: "demo", Name: "Demo", proxy: strings.TrimPrefix(up.URL, "http://")}

	req := httptest.NewRequest("POST", "https://enzo.local:9090/apps/demo/api/snapshot?x=1", strings.NewReader("{}"))
	req.Header.Set("Cookie", sessionCookie+"=secret")
	req.Header.Set("X-CSRF-Token", "token")
	rec := httptest.NewRecorder()
	appProxy(a).ServeHTTP(rec, req)

	if rec.Code != 200 || got == nil {
		t.Fatalf("status %d, upstream reached: %v", rec.Code, got != nil)
	}
	if got.URL.Path != "/api/snapshot" || got.URL.RawQuery != "x=1" {
		t.Errorf("upstream path %q query %q", got.URL.Path, got.URL.RawQuery)
	}
	if got.Host != a.proxy {
		t.Errorf("upstream Host %q, want %q", got.Host, a.proxy)
	}
	if got.Header.Get("Cookie") != "" || got.Header.Get("X-CSRF-Token") != "" {
		t.Error("the WebUI session leaked to the app")
	}
}

func TestAppProxyDown(t *testing.T) {
	a := &app{ID: "demo", Name: "Demo", proxy: "127.0.0.1:1"}
	rec := httptest.NewRecorder()
	appProxy(a).ServeHTTP(rec, httptest.NewRequest("GET", "/apps/demo/", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "not running") {
		t.Errorf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestAppCSPAllowsVideo(t *testing.T) {
	// without its own rule for blob: the browser blocks AvaScan's stream preview
	if !strings.Contains(appCSP, "media-src 'self' blob:;") {
		t.Errorf("video from blob: addresses is blocked: %s", appCSP)
	}
}

func TestSameOrigin(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://enzo.local:9090":    true,
		"http://enzo.local:9090":     false,
		"https://evil.example":       false,
		"https://enzo.local:9090.ev": false,
		"":                           false,
		"null":                       false,
	} {
		r := httptest.NewRequest("POST", "https://enzo.local:9090/apps/avascan/api/stop_scan", nil)
		r.Host = "enzo.local:9090"
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if got := sameOrigin(r); got != want {
			t.Errorf("Origin %q: got %v", origin, got)
		}
	}
}

func TestAppProxyNeedsLogin(t *testing.T) {
	s := &server{sessions: newSessionStore(), limiter: newLoginLimiter(), apps: newAppManager()}
	h := s.routes()
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/apps/nope/", 404},
		{"GET", "/apps/avascan", 301},
		{"GET", "/apps/avascan/", 404},      // not installed on the test machine
		{"POST", "/apps/iperf3/api/x", 404}, // no proxy for this app
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}
