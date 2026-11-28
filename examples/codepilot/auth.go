package main

import (
	"crypto/rand"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

// demoUsers are the people who can sign in. Two, so that one of them can try
// to open the other's conversations and be told there is no such thing.
var demoUsers = []string{"alice", "bob"}

// cookieName is the sign-in cookie.
const cookieName = "codepilot"

// signinLifetime is how long a sign-in lasts before it has to be done again.
const signinLifetime = 12 * time.Hour

// signins maps sign-in tokens to users.
//
// This is the stand-in for a product's own login, and the one part of the
// example meant to be replaced rather than copied: anyone who can reach the
// page can sign in as either user. What is worth keeping is the shape around
// it. The token is 128 random bits, kept server-side, in an HttpOnly cookie
// that page scripts cannot read and that a browser does not attach to
// requests other sites start (SameSite=Strict). Every route other than
// sign-in reads the user from it, never from anything the page sends.
type signins struct {
	mu     sync.Mutex
	tokens map[string]signin
}

type signin struct {
	user    string
	expires time.Time
}

func newSignins() *signins {
	return &signins{tokens: make(map[string]signin)}
}

// add signs user in and returns the new token.
func (s *signins) add(user string) string {
	token := rand.Text()
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for t, in := range s.tokens {
		if now.After(in.expires) {
			delete(s.tokens, t)
		}
	}
	s.tokens[token] = signin{user: user, expires: now.Add(signinLifetime)}
	return token
}

// user is who a token belongs to, or "" for a token that is unknown or has
// expired.
func (s *signins) user(token string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.tokens[token]
	if !ok || time.Now().After(in.expires) {
		return ""
	}
	return in.user
}

func (s *signins) remove(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, token)
}

// userOf is the user a request's cookie signs in, or "".
func (a *app) userOf(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return a.signins.user(c.Value)
}

// signedIn wraps a handler that needs a user, and answers 401 for a request
// without one.
func (a *app) signedIn(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := a.userOf(r)
		if user == "" {
			writeError(w, http.StatusUnauthorized, "signed_out", "Sign in first.")
			return
		}
		h(w, r, user)
	}
}

// login answers POST /api/login: {"user": "alice"} signs in as alice.
func (a *app) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User string `json:"user"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !slices.Contains(demoUsers, in.User) {
		writeError(w, http.StatusBadRequest, "unknown_user", "There is no such user.")
		return
	}
	// #nosec G124 -- HttpOnly and SameSite=Strict are set, and Secure is set
	// everywhere but on a loopback address; see secureCookie.
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    a.signins.add(in.User),
		Path:     "/",
		MaxAge:   int(signinLifetime / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secureCookie(r),
	})
	writeJSON(w, http.StatusOK, map[string]string{"user": in.User})
}

// logout answers POST /api/logout.
func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.signins.remove(c.Value)
	}
	// #nosec G124 -- the same cookie as login's, emptied and expired.
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureCookie(r),
	})
	w.WriteHeader(http.StatusNoContent)
}

// secureCookie reports whether the sign-in cookie is marked Secure, which
// keeps a browser from ever sending it over plain HTTP: always, except on a
// loopback address, where the demo is served over plain HTTP and nothing
// leaves the machine.
//
// The exception is needed, not merely convenient. Not every browser keeps a
// Secure cookie that arrived over plain HTTP from a loopback address. Measured
// on 2026-11-28 with Playwright's three engines: Chromium kept one from both
// 127.0.0.1 and localhost, Firefox from 127.0.0.1 only, and WebKit, which is
// Safari's, from neither. With the flag always on, signing in to the demo
// would silently fail in Safari.
//
// It is decided from the address the page was opened on, not from whether
// this request arrived over TLS. A real deployment usually sits behind a proxy
// that ends TLS and talks plain HTTP to codepilot, and r.TLS would leave the
// flag off for exactly that deployment.
func secureCookie(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}
