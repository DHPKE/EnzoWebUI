package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/GehirnInc/crypt"
	_ "github.com/GehirnInc/crypt/sha256_crypt"
	_ "github.com/GehirnInc/crypt/sha512_crypt"
	"github.com/openwall/yescrypt-go"
)

const (
	sessionCookie   = "enzo_session"
	sessionIdle     = 30 * time.Minute
	sessionAbsolute = 12 * time.Hour
	adminGroup      = "sudo"
)

type session struct {
	User    string
	Admin   bool
	CSRF    string
	Created time.Time
	Seen    time.Time
}

type sessionStore struct {
	mu sync.Mutex
	m  map[string]*session
}

func newSessionStore() *sessionStore { return &sessionStore{m: map[string]*session{}} }

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (st *sessionStore) create(user string, admin bool) (string, *session) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	for k, s := range st.m { // drop expired sessions
		if now.Sub(s.Seen) > sessionIdle || now.Sub(s.Created) > sessionAbsolute {
			delete(st.m, k)
		}
	}
	tok := randomHex(32)
	s := &session{User: user, Admin: admin, CSRF: randomHex(16), Created: now, Seen: now}
	st.m[tok] = s
	return tok, s
}

func (st *sessionStore) get(tok string) *session {
	st.mu.Lock()
	defer st.mu.Unlock()
	s, ok := st.m[tok]
	if !ok {
		return nil
	}
	now := time.Now()
	if now.Sub(s.Seen) > sessionIdle || now.Sub(s.Created) > sessionAbsolute {
		delete(st.m, tok)
		return nil
	}
	s.Seen = now
	return s
}

func (st *sessionStore) drop(tok string) {
	st.mu.Lock()
	delete(st.m, tok)
	st.mu.Unlock()
}

// dropUser ends every session of a user (after deletion or password change).
func (st *sessionStore) dropUser(user string) {
	st.mu.Lock()
	for k, s := range st.m {
		if s.User == user {
			delete(st.m, k)
		}
	}
	st.mu.Unlock()
}

// ---- brute-force protection: 5 failures per client address in 10 minutes ----

type loginLimiter struct {
	mu   sync.Mutex
	fail map[string][]time.Time
}

func newLoginLimiter() *loginLimiter { return &loginLimiter{fail: map[string][]time.Time{}} }

const (
	maxFailures   = 5
	failureWindow = 10 * time.Minute
)

func (l *loginLimiter) recent(ip string) []time.Time {
	cut := time.Now().Add(-failureWindow)
	var keep []time.Time
	for _, t := range l.fail[ip] {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	l.fail[ip] = keep
	return keep
}

func (l *loginLimiter) blocked(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recent(ip)
	if len(r) < maxFailures {
		return 0
	}
	return time.Until(r[0].Add(failureWindow))
}

func (l *loginLimiter) failed(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.fail) > 1000 { // forget addresses whose failures have expired
		for k := range l.fail {
			if len(l.recent(k)) == 0 {
				delete(l.fail, k)
			}
		}
	}
	l.fail[ip] = append(l.recent(ip), time.Now())
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.fail, ip)
	l.mu.Unlock()
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- password check against /etc/shadow ----

func shadowHash(user string) string {
	f, err := os.Open("/etc/shadow")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) > 1 && p[0] == user {
			return p[1]
		}
	}
	return ""
}

// checkPassword verifies a password. Empty, locked ("!", "*") and unknown
// hash formats never match.
func checkPassword(user, pass string) bool {
	return checkHash(shadowHash(user), pass)
}

func checkHash(h, pass string) bool {
	if h == "" || pass == "" || strings.HasPrefix(h, "!") || strings.HasPrefix(h, "*") {
		return false
	}
	switch {
	case strings.HasPrefix(h, "$y$"):
		out, err := yescrypt.Hash([]byte(pass), []byte(h))
		return err == nil && subtle.ConstantTimeCompare(out, []byte(h)) == 1
	case strings.HasPrefix(h, "$6$"), strings.HasPrefix(h, "$5$"):
		c := crypt.NewFromHash(h)
		return c != nil && c.Verify(h, []byte(pass)) == nil
	}
	return false
}

// ---- handlers and middleware ----

func setSessionCookie(w http.ResponseWriter, val string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: val, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if d := s.limiter.blocked(ip); d > 0 {
		log.Printf("login refused from %s: too many failed logins", ip)
		fail(w, http.StatusTooManyRequests, "Too many failed logins. Try again in "+d.Round(time.Second).String()+".")
		return
	}
	var req struct {
		User string `json:"user"`
		Pass string `json:"pass"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	req.User = strings.TrimSpace(req.User)
	if shadowHash(req.User) == "" {
		req.User = strings.ToLower(req.User) // a phone may have capitalised it
	}
	if !validUsername(req.User) || !checkPassword(req.User, req.Pass) {
		// the journal says why (never the password), so a failing login can be looked into
		why := "wrong password"
		switch {
		case !validUsername(req.User):
			why, req.User = "invalid user name", "?"
		case shadowHash(req.User) == "":
			why = "no such user"
		case req.Pass == "":
			why = "empty password"
		}
		log.Printf("login failed from %s as %q: %s", ip, req.User, why)
		s.limiter.failed(ip)
		time.Sleep(time.Second)
		fail(w, http.StatusUnauthorized, "Wrong user name or password.")
		return
	}
	s.limiter.reset(ip)
	log.Printf("login from %s as %q", ip, req.User)
	admin := inGroup(req.User, adminGroup)
	tok, sess := s.sessions.create(req.User, admin)
	setSessionCookie(w, tok, int(sessionAbsolute.Seconds()))
	writeJSON(w, http.StatusOK, map[string]any{"user": sess.User, "admin": sess.Admin, "csrf": sess.CSRF})
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request, _ *session) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.drop(c.Value)
	}
	setSessionCookie(w, "", -1)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *server) handleMe(w http.ResponseWriter, _ *http.Request, sess *session) {
	writeJSON(w, http.StatusOK, map[string]any{"user": sess.User, "admin": sess.Admin, "csrf": sess.CSRF, "version": version})
}

type authedHandler func(http.ResponseWriter, *http.Request, *session)

// auth wraps a handler: requires a valid session, and for every request that
// changes something the CSRF token header. admin=true additionally requires
// membership in the sudo group.
func (s *server) auth(admin bool, h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		var sess *session
		if err == nil {
			sess = s.sessions.get(c.Value)
		}
		if sess == nil {
			fail(w, http.StatusUnauthorized, "Not logged in.")
			return
		}
		if r.Method != http.MethodGet {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sess.CSRF)) != 1 {
				fail(w, http.StatusForbidden, "Invalid request token. Reload the page.")
				return
			}
		}
		if admin && !(sess.Admin && inGroup(sess.User, adminGroup) && shadowUsable(sess.User)) {
			fail(w, http.StatusForbidden, "Only members of the sudo group can change settings.")
			return
		}
		h(w, r, sess)
	}
}
