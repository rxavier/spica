package web

import (
	"net/http"
	"time"

	"github.com/rxavier/spica/internal/auth"
	"github.com/rxavier/spica/internal/config"
)

func handleLoginForm(w http.ResponseWriter, r *http.Request) {
	renderPage(w, r, http.StatusOK, "login.html", map[string]any{
		"error": "",
	})
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	if _, ok := r.Form["password"]; !ok {
		fastAPIError(w, http.StatusUnprocessableEntity, "field required")
		return
	}
	password := postValue(r, "password")
	if !auth.CheckPassword(password) {
		renderPage(w, r, http.StatusUnauthorized, "login.html", map[string]any{
			"error": "Contraseña incorrecta",
		})
		return
	}
	token, err := auth.Issue()
	if err != nil {
		http.Error(w, "admin session unavailable", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.Cookie,
		Value:    token,
		Path:     "/",
		MaxAge:   config.SessionHours * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	redirectTo(w, "/admin/stations", http.StatusSeeOther)
}

func handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:    auth.Cookie,
		Value:   "",
		Path:    "/",
		MaxAge:  -1,
		Expires: time.Unix(0, 0),
	})
	redirectTo(w, "/", http.StatusSeeOther)
}
