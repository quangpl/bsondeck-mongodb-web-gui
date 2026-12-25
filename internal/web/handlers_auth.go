package web

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
)

// handleHealth reports process liveness only; MongoDB connections are per-request and may legitimately be down.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, "ok\n")
}

type loginData struct{ Username, Next, Error string }

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.sessionUser(w, r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "login", View{
		Title: "Sign in", Bare: true,
		Data: loginData{Next: safeNext(r.URL.Query().Get("next"))},
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	data := loginData{
		Username: strings.TrimSpace(r.PostFormValue("username")),
		Next:     safeNext(r.PostFormValue("next")),
	}
	password := r.PostFormValue("password")
	rec := auditFrom(r)
	rec.username = data.Username // the attempted name; replaced by the stored one on success
	if data.Username == "" || password == "" {
		rec.Skip = true // nothing was tried, so blank posts must not grow the log
		data.Error = "Enter your username and password."
		s.render(w, r, http.StatusBadRequest, "login", View{Title: "Sign in", Bare: true, Data: data})
		return
	}
	ip := s.clientIP(r)
	if wait := s.logins.take(data.Username, ip, time.Now()); wait > 0 {
		rec.Skip = true // the failures that led here are recorded; refusals must not grow the log
		data.Error = tooManyAttempts(w, wait)
		s.render(w, r, http.StatusTooManyRequests, "login", View{Title: "Sign in", Bare: true, Data: data})
		return
	}
	var token string
	u, err := s.store.Authenticate(data.Username, password)
	if err == nil {
		s.logins.succeeded(data.Username, ip)
		token, err = s.store.CreateSession(u, s.cfg.SessionTTL)
	}
	if errors.Is(err, auth.ErrInvalidCredentials) {
		slog.Warn("failed login", "username", data.Username, "remote", ip)
		data.Error = "Invalid username or password"
		rec.Action, rec.Error = actLoginFailed, data.Error
		s.render(w, r, http.StatusUnauthorized, "login", View{Title: "Sign in", Bare: true, Data: data})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setSessionCookie(w, token)
	rec.userID, rec.username, rec.Summary = u.ID, u.Username, "Signed in"
	slog.Info("login", "username", u.Username)
	http.Redirect(w, r, data.Next, http.StatusSeeOther)
}

// safeNext only allows same-origin paths; browsers treat "//x", "/\x" and embedded tabs/newlines as cross-origin.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/login") ||
		strings.ContainsFunc(next, func(c rune) bool { return c < 0x20 || c == 0x7f || c == '\\' }) {
		return "/"
	}
	return next
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	rec := auditFrom(r)
	if u := s.sessionUser(w, r); u != nil {
		rec.userID, rec.username, rec.Summary = u.ID, u.Username, "Signed out"
	} else {
		rec.Skip = true // nobody was signed in, so nothing changes
	}
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if err := s.store.DeleteSession(c.Value); err != nil && !errors.Is(err, auth.ErrNotFound) {
			slog.Warn("delete session", "err", err)
			rec.Failed, rec.Error = true, "Could not end the session"
		}
	}
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

type accountGrant struct {
	auth.Grant
	ConnName, ConnHost string // "" when Conn is "*"
	Label, Description string
}

type accountData struct {
	Groups []auth.Group
	Grants []accountGrant
	Errors map[string]string // change-password field → inline error
}

func (s *Server) accountData(u *auth.User) accountData {
	var d accountData
	for _, g := range s.store.ListGroups() {
		if slices.Contains(u.Groups, g.ID) {
			d.Groups = append(d.Groups, g)
		}
	}
	conns := map[string]auth.Connection{}
	for _, c := range s.store.ListConnections() {
		conns[c.ID] = c
	}
	roles := map[auth.DBRole]auth.RoleInfo{}
	for _, ri := range auth.DBRoles() {
		roles[ri.Role] = ri
	}
	d.Grants = make([]accountGrant, 0, len(u.Grants))
	for _, g := range u.Grants {
		ag := accountGrant{Grant: g, Label: roles[g.Role].Label, Description: roles[g.Role].Description}
		if ag.Label == "" {
			ag.Label = string(g.Role)
		}
		if g.Conn != "*" {
			c, ok := conns[g.Conn]
			if !ok {
				continue // grant outlived its connection; it grants nothing
			}
			ag.ConnName, ag.ConnHost = c.Name, connHosts(c.URI)
		}
		d.Grants = append(d.Grants, ag)
	}
	return d
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, errs map[string]string) {
	for _, msg := range errs {
		auditFrom(r).Error = msg
	}
	d := s.accountData(s.user(r))
	d.Errors = errs
	s.render(w, r, status, "account", View{
		Title:    "Account",
		Subtitle: "Your profile, the access your groups give you, and your password.",
		Crumbs:   []Crumb{{Label: "Account"}},
		Data:     d,
	})
}

func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, http.StatusOK, nil)
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	u := s.user(r)
	rec := auditFrom(r)
	rec.Target = u.Username
	current, password := r.PostFormValue("current"), r.PostFormValue("password")
	if password != r.PostFormValue("confirm") {
		s.renderAccount(w, r, http.StatusBadRequest, map[string]string{"confirm": "The new passwords don't match."})
		return
	}
	ip := s.clientIP(r)
	if wait := s.logins.take(u.Username, ip, time.Now()); wait > 0 {
		rec.Skip = true
		s.renderAccount(w, r, http.StatusTooManyRequests, map[string]string{"current": tooManyAttempts(w, wait)})
		return
	}
	var token string
	verified, err := s.store.Authenticate(u.Username, current)
	if err == nil {
		s.logins.succeeded(u.Username, ip)
		// Revokes every session, including this one, and returns a fresh one so the user stays signed in here.
		token, err = s.store.ChangePassword(verified, password, s.cfg.SessionTTL)
	}
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		s.renderAccount(w, r, http.StatusBadRequest, map[string]string{"current": "Your current password is incorrect."})
		return
	case errors.Is(err, auth.ErrWeakPassword):
		s.renderAccount(w, r, http.StatusBadRequest, map[string]string{"password": userMessage(err)})
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.setSessionCookie(w, token)
	s.flashRedirect(w, r, "/account", "success", "Password changed. Your other sessions have been signed out.")
}
