package main

// The web interfaces of apps without a login of their own (AvaScan) are served
// through this WebUI at /apps/<id>/: they listen on 127.0.0.1 only, and this
// proxy adds the WebUI's login, TLS and admin check in front of them.

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// The proxied interfaces use inline style attributes, and AvaScan's stream preview
// plays video from blob: addresses; everything else stays same-origin.
const appCSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func (s *server) handleAppProxy(w http.ResponseWriter, r *http.Request) {
	a := appByID(r.PathValue("id"))
	if a == nil || a.proxy == "" || !a.installed() {
		http.NotFound(w, r)
		return
	}
	var sess *session
	if c, err := r.Cookie(sessionCookie); err == nil {
		sess = s.sessions.get(c.Value)
	}
	if sess == nil {
		if r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "/api/") {
			http.Redirect(w, r, "/", http.StatusSeeOther) // log in first
			return
		}
		fail(w, http.StatusUnauthorized, "Not logged in.")
		return
	}
	if !(sess.Admin && inGroup(sess.User, adminGroup) && shadowUsable(sess.User)) {
		fail(w, http.StatusForbidden, "Only members of the sudo group can use "+a.Name+".")
		return
	}
	// The app's own pages do not send the WebUI's CSRF token. The session cookie
	// is SameSite=Strict, and a request that changes something must come from
	// a page of this origin.
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
		fail(w, http.StatusForbidden, "Cross-origin request refused.")
		return
	}
	w.Header().Set("Content-Security-Policy", appCSP)
	appProxy(a).ServeHTTP(w, r)
}

func sameOrigin(r *http.Request) bool {
	o, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && o.Scheme == "https" && o.Host == r.Host
}

func appProxy(a *app) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: a.proxy}
	prefix := "/apps/" + a.ID
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target) // also sets Host to the app's own address
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, prefix)
			pr.Out.URL.RawPath = ""
			// the WebUI's session never reaches the app
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("X-CSRF-Token")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			fail(w, http.StatusBadGateway, a.Name+" is not running. Start it under Apps.")
		},
	}
}
