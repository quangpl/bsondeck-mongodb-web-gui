package web

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/quangpl/mongoview/internal/auth"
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
	if data.Username == "" || password == "" {
		data.Error = "Enter your username and password."
		s.render(w, r, http.StatusBadRequest, "login", View{Title: "Sign in", Bare: true, Data: data})
		return
	}
	u, err := s.store.Authenticate(data.Username, password)
	if errors.Is(err, auth.ErrInvalidCredentials) {
		slog.Warn("failed login", "username", data.Username, "remote", r.RemoteAddr)
		data.Error = "Invalid username or password"
		s.render(w, r, http.StatusUnauthorized, "login", View{Title: "Sign in", Bare: true, Data: data})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	token, err := s.store.CreateSession(u.ID, s.cfg.SessionTTL)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setSessionCookie(w, token)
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
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if err := s.store.DeleteSession(c.Value); err != nil && !errors.Is(err, auth.ErrNotFound) {
			slog.Warn("delete session", "err", err)
		}
	}
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

type accountGrant struct {
	auth.Grant
	ConnName           string // "" when Conn is "*"
	ConnEnv            auth.Env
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
			ag.ConnName, ag.ConnEnv = c.Name, c.Env
		}
		d.Grants = append(d.Grants, ag)
	}
	return d
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, errs map[string]string) {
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
	current, password := r.PostFormValue("current"), r.PostFormValue("password")
	if password != r.PostFormValue("confirm") {
		s.renderAccount(w, r, http.StatusBadRequest, map[string]string{"confirm": "The new passwords don't match."})
		return
	}
	if _, err := s.store.Authenticate(u.Username, current); err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			s.renderAccount(w, r, http.StatusBadRequest, map[string]string{"current": "Your current password is incorrect."})
			return
		}
		s.serverError(w, r, err)
		return
	}
	if err := s.store.SetPassword(u.ID, password); err != nil {
		if errors.Is(err, auth.ErrWeakPassword) {
			s.renderAccount(w, r, http.StatusBadRequest, map[string]string{"password": userMessage(err)})
			return
		}
		s.serverError(w, r, err)
		return
	}
	// SetPassword revoked every session, including this one; issue a fresh one so the user stays signed in here.
	token, err := s.store.CreateSession(u.ID, s.cfg.SessionTTL)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setSessionCookie(w, token)
	s.flashRedirect(w, r, "/account", "success", "Password changed. Your other sessions have been signed out.")
}
