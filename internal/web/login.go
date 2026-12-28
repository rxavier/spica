package web

import (
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/auth"
	"github.com/rxavier/spica/internal/config"
)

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
	configured, err := navidromeConfigured()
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
	renderPage(w, r, http.StatusOK, "login.html", map[string]any{
		"setup":    !hasAdmin,
		"error":    "",
		"username": "",
	})
}

func handleSetup(w http.ResponseWriter, r *http.Request) {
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
	token, err := auth.Issue()
	if err != nil {
		http.Error(w, "admin session unavailable", http.StatusInternalServerError)
		return
	}
	setAdminCookie(w, r, token)
	redirectTo(w, "/admin/settings?setup=1", http.StatusSeeOther)
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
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
	ok, err := auth.CheckPassword(username, password)
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if !ok {
		renderPage(w, r, http.StatusUnauthorized, "login.html", map[string]any{
			"setup": false, "error": "Wrong username or password.", "username": username,
		})
		return
	}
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
