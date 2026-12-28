package web

import (
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/auth"
	"github.com/rxavier/spica/internal/config"
)

type loginLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	max      int
	window   time.Duration
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		failures: map[string][]time.Time{},
		max:      10,
		window:   15 * time.Minute,
	}
}

func (l *loginLimiter) pruneLocked(key string, now time.Time) []time.Time {
	old := l.failures[key]
	cutoff := now.Add(-l.window)
	kept := old[:0]
	for _, at := range old {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	if len(kept) == 0 {
		delete(l.failures, key)
		return nil
	}
	l.failures[key] = kept
	return kept
}

func (l *loginLimiter) blocked(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	kept := l.pruneLocked(key, now)
	if len(kept) < l.max {
		return false, 0
	}
	wait := l.window - now.Sub(kept[0])
	if wait < time.Second {
		wait = time.Second
	}
	return true, wait
}

func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	kept := l.pruneLocked(key, now)
	l.failures[key] = append(kept, now)
	if len(l.failures) > 1000 {
		for k := range l.failures {
			if k != key {
				delete(l.failures, k)
			}
		}
	}
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, key)
}

func loginKey(r *http.Request, scope, username string) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host + "|" + scope + "|" + strings.ToLower(strings.TrimSpace(username))
}

func renderRateLimited(w http.ResponseWriter, r *http.Request, setup bool, username string, wait time.Duration) {
	seconds := int(wait.Seconds()) + 1
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	renderPage(w, r, http.StatusTooManyRequests, "login.html", map[string]any{
		"setup": setup, "error": "Too many attempts. Try again later.", "username": username,
	})
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func setAdminCookie(w http.ResponseWriter, r *http.Request, token string) {
	maxAge := config.SessionHours * 3600
	http.SetCookie(w, &http.Cookie{
		Name:     auth.Cookie,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		Expires:  time.Now().Add(time.Duration(maxAge) * time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
	})
}

func loginRedirectPath() (string, error) {
	configured, err := subsonicConfigured()
	if err != nil {
		return "", err
	}
	if !configured {
		return "/admin/settings", nil
	}
	return "/admin/stations", nil
}

func handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if auth.IsAdmin(r) {
		redirectTo(w, "/admin", http.StatusSeeOther)
		return
	}
	hasAdmin, err := auth.HasAdmin()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if !hasAdmin {
		if _, err := auth.EnsureSetupToken(); err != nil {
			serverError(w, r, "could not prepare first-run setup", err)
			return
		}
	}
	renderPage(w, r, http.StatusOK, "login.html", map[string]any{
		"setup":    !hasAdmin,
		"error":    "",
		"username": "",
	})
}

func handleSetup(w http.ResponseWriter, r *http.Request, limiter *loginLimiter) {
	if !parseURLFormOK(w, r) {
		return
	}
	hasAdmin, err := auth.HasAdmin()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if hasAdmin {
		http.Error(w, "an admin account already exists", http.StatusConflict)
		return
	}
	key := loginKey(r, "setup", "")
	if blocked, wait := limiter.blocked(key); blocked {
		renderRateLimited(w, r, true, "", wait)
		return
	}
	token := postValue(r, "setup_token")
	validToken, err := auth.SetupTokenValid(token)
	if err != nil {
		serverError(w, r, "could not verify the setup token", err)
		return
	}
	if !validToken {
		limiter.fail(key)
		renderPage(w, r, http.StatusUnprocessableEntity, "login.html", map[string]any{
			"setup": true, "error": "The setup token is missing or wrong.", "username": "",
		})
		return
	}
	username := strings.TrimSpace(postValue(r, "username"))
	password := postValue(r, "password")
	confirm := postValue(r, "password_confirm")
	renderError := func(msg string) {
		renderPage(w, r, http.StatusUnprocessableEntity, "login.html", map[string]any{
			"setup": true, "error": msg, "username": username,
		})
	}
	if username == "" {
		renderError("Choose a username.")
		return
	}
	if password == "" {
		renderError("Choose a password.")
		return
	}
	if confirm != password {
		renderError("The passwords do not match.")
		return
	}
	created, err := auth.CreateAdmin(username, password)
	if err != nil {
		renderError(err.Error())
		return
	}
	if !created {
		redirectTo(w, "/admin/login", http.StatusSeeOther)
		return
	}
	if err := auth.ClearSetupToken(); err != nil {
		log.Printf("web: clear setup token: %v", err)
	}
	token, err = auth.Issue()
	if err != nil {
		http.Error(w, "admin session unavailable", http.StatusInternalServerError)
		return
	}
	setAdminCookie(w, r, token)
	redirectTo(w, "/admin/settings?setup=1", http.StatusSeeOther)
}

func handleLogin(w http.ResponseWriter, r *http.Request, limiter *loginLimiter) {
	if !parseURLFormOK(w, r) {
		return
	}
	if _, ok := r.Form["password"]; !ok {
		fastAPIError(w, http.StatusUnprocessableEntity, "field required")
		return
	}
	if _, ok := r.Form["username"]; !ok {
		fastAPIError(w, http.StatusUnprocessableEntity, "field required")
		return
	}
	hasAdmin, err := auth.HasAdmin()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if !hasAdmin {
		redirectTo(w, "/admin/login", http.StatusSeeOther)
		return
	}
	username := strings.TrimSpace(postValue(r, "username"))
	password := postValue(r, "password")
	key := loginKey(r, "login", username)
	if blocked, wait := limiter.blocked(key); blocked {
		renderRateLimited(w, r, false, username, wait)
		return
	}
	ok, err := auth.CheckPassword(username, password)
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if !ok {
		limiter.fail(key)
		renderPage(w, r, http.StatusUnauthorized, "login.html", map[string]any{
			"setup": false, "error": "Wrong username or password.", "username": username,
		})
		return
	}
	limiter.reset(key)
	token, err := auth.Issue()
	if err != nil {
		http.Error(w, "admin session unavailable", http.StatusInternalServerError)
		return
	}
	setAdminCookie(w, r, token)
	redirect, err := loginRedirectPath()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	redirectTo(w, redirect, http.StatusSeeOther)
}

func handleLogout(w http.ResponseWriter, r *http.Request) {
	if !sameOriginRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	if !auth.IsAdmin(r) {
		http.Error(w, "admin login required", http.StatusUnauthorized)
		return
	}
	if err := auth.RevokeSessions(); err != nil {
		log.Printf("web: revoke sessions on logout: %v", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.Cookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
	})
	redirectTo(w, "/", http.StatusSeeOther)
}

func renewAdminCookie(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(auth.Cookie)
	if err != nil || !auth.NeedsRenewal(c.Value) {
		return
	}
	token, err := auth.Issue()
	if err != nil {
		log.Printf("web: renew admin session: %v", err)
		return
	}
	setAdminCookie(w, r, token)
}
