// Package web serves the BsonDeck HTML interface.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

//go:embed templates static
var assets embed.FS

const (
	sessionCookie = "bd_session"
	flashCookie   = "bd_flash"
	maxBodyBytes  = 64 << 20
	bodyTimeout   = time.Minute      // to receive a request body
	importTimeout = 15 * time.Minute // for an authorized upload
)

type Config struct {
	SessionTTL    time.Duration
	SecureCookies bool
	TrustedProxy  bool // the client address is the last X-Forwarded-For hop
	Version       string
}

type Server struct {
	cfg      Config
	store    *auth.Store
	pool     *explorer.Pool
	pages    map[string]*template.Template
	assetVer string
	logins   throttle // failed password checks
	large    largeRequests
}

type Crumb struct{ Label, URL string }

type Flash struct {
	Kind    string `json:"k"`
	Message string `json:"m"`
}

// ConnRef is the template-facing view of a connection; it never carries the URI.
// Host is the connection string's host list only, never credentials or options.
type ConnRef struct {
	ID, Name string
	Host     string
}

type View struct {
	Title    string
	Subtitle string
	Crumbs   []Crumb
	Data     any
	Bare     bool

	User        *auth.User
	Flash       *Flash
	Version     string
	AssetVer    string // content hash of static assets, for cache busting
	Path        string // request path, for active navigation state
	Connections []ConnRef
	CurrentConn string
	Conn        *ConnRef
	Databases   []string
	CurrentDB   string
	CurrentColl string
	Collections []explorer.CollRef
}

type (
	userKey struct{}
	connKey struct{}
	expKey  struct{}
)

type errorData struct {
	Status  int
	Message string
}

func New(cfg Config, store *auth.Store, pool *explorer.Pool) (*Server, error) {
	s := &Server{cfg: cfg, store: store, pool: pool, pages: map[string]*template.Template{}}
	entries, err := fs.ReadDir(assets, "templates")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".html") || name == "layout.html" || name == "partials.html" || name == "logs_table.html" {
			continue
		}
		t, err := template.New("layout.html").Funcs(templateFuncs).
			ParseFS(assets, "templates/layout.html", "templates/partials.html", "templates/logs_table.html", "templates/"+name)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
		if t.Lookup("content") == nil {
			return nil, fmt.Errorf("template %s: missing {{define \"content\"}}", name)
		}
		s.pages[strings.TrimSuffix(name, ".html")] = t
	}
	for _, p := range []string{"login", "error", "account"} {
		if s.pages[p] == nil {
			return nil, fmt.Errorf("template %s.html not found", p)
		}
	}
	h := sha256.New()
	for _, f := range []string{"static/app.css", "static/app.js", "static/perf.js", "static/datamodel.js"} {
		b, err := assets.ReadFile(f)
		if err != nil {
			return nil, err
		}
		h.Write(b)
	}
	s.assetVer = fmt.Sprintf("%x", h.Sum(nil))[:12]
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, err := fs.Sub(assets, "static")
	if err != nil {
		panic(err) // embedded directory always exists
	}
	mux.Handle("GET /static/", staticHandler(static))
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.Handle("POST /login", s.audit(http.HandlerFunc(s.handleLogin)))
	mux.Handle("POST /logout", s.audit(http.HandlerFunc(s.handleLogout)))
	mux.HandleFunc("/", s.handleNotFound)

	authed := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.requireUser(h)) }
	admin := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.requireUser(s.requireAdmin(h))) }
	conn := func(method, path string, h http.HandlerFunc) {
		mux.Handle(method+" /conn/{conn}"+path, s.requireUser(s.requireConn(h)))
	}
	connAdmin := func(method, path string, h http.HandlerFunc) {
		mux.Handle(method+" /conn/{conn}"+path, s.requireUser(s.requireAdmin(s.requireConn(h))))
	}

	authed("GET /{$}", s.handleHome)
	authed("GET /account", s.handleAccount)
	authed("POST /account/password", s.handleChangePassword)

	conn("GET", "", s.handleDashboard)
	conn("POST", "/databases", s.handleCreateDatabase)
	conn("GET", "/db/{db}", s.handleDatabase)
	conn("GET", "/db/{db}/model", s.handleDataModel)
	conn("POST", "/db/{db}/drop", s.handleDropDatabase)
	conn("POST", "/db/{db}/collections", s.handleCreateCollection)
	connAdmin("POST", "/db/{db}/views", s.handleCreateView)
	conn("POST", "/db/{db}/c/{coll}/rename", s.handleRenameCollection)
	conn("POST", "/db/{db}/c/{coll}/drop", s.handleDropCollection)

	const c = "/db/{db}/c/{coll}"
	conn("GET", c, s.handleCollection)
	conn("GET", c+"/new", s.handleNewDoc)
	conn("POST", c+"/docs", s.handleInsertDocs)
	conn("GET", c+"/d/{id}", s.handleDoc)
	conn("POST", c+"/d/{id}", s.handleSaveDoc)
	conn("POST", c+"/d/{id}/delete", s.handleDeleteDoc)
	conn("GET", c+"/bulk", s.handleBulk)
	conn("POST", c+"/update-many", s.handleUpdateMany)
	conn("POST", c+"/delete-many", s.handleDeleteMany)
	conn("GET", c+"/import", s.handleImportPage)
	conn("POST", c+"/import", s.handleImport)
	conn("GET", c+"/export", s.handleExport)

	conn("GET", c+"/aggregate", s.handleAggregate)
	conn("POST", c+"/aggregate", s.handleAggregate)
	conn("GET", c+"/schema", s.handleSchema)
	conn("GET", c+"/indexes", s.handleIndexes)
	conn("POST", c+"/indexes", s.handleCreateIndex)
	conn("POST", c+"/indexes/{name}/drop", s.handleDropIndex)
	conn("POST", c+"/indexes/{name}/hidden", s.handleHideIndex)
	conn("GET", c+"/validation", s.handleValidation)
	conn("POST", c+"/validation", s.handleSaveValidation)
	conn("POST", c+"/saved", s.handleSaveQuery)
	conn("POST", c+"/saved/{sid}/delete", s.handleDeleteSavedQuery)
	conn("POST", c+"/code", s.handleQueryCode)
	connAdmin("GET", c+"/view", s.handleEditView)
	connAdmin("POST", c+"/view", s.handleUpdateView)

	connAdmin("GET", "/server", s.handleServer)
	connAdmin("GET", "/ops", s.handleOps)
	connAdmin("POST", "/ops/kill", s.handleKillOp)
	connAdmin("GET", "/shell", s.handleShell)
	connAdmin("POST", "/shell", s.handleShell)
	connAdmin("GET", "/performance", s.handlePerformance)
	connAdmin("GET", "/performance/data", s.handlePerformanceData)

	admin("GET /admin/users", s.handleUsers)
	admin("GET /admin/users/new", s.handleNewUser)
	admin("POST /admin/users", s.handleCreateUser)
	admin("GET /admin/users/{id}", s.handleEditUser)
	admin("POST /admin/users/{id}", s.handleUpdateUser)
	admin("POST /admin/users/{id}/password", s.handleSetUserPassword)
	admin("POST /admin/users/{id}/delete", s.handleDeleteUser)
	admin("GET /admin/users/{id}/activity", s.handleUserActivity)

	admin("GET /admin/logs", s.handleLogs)
	admin("GET /admin/logs/{id}", s.handleLogDetail)

	admin("GET /admin/groups", s.handleGroups)
	admin("GET /admin/groups/new", s.handleNewGroup)
	admin("POST /admin/groups", s.handleCreateGroup)
	admin("GET /admin/groups/{id}", s.handleEditGroup)
	admin("POST /admin/groups/{id}", s.handleUpdateGroup)
	admin("POST /admin/groups/{id}/delete", s.handleDeleteGroup)

	admin("GET /admin/connections", s.handleConnections)
	admin("GET /admin/connections/new", s.handleNewConnection)
	admin("POST /admin/connections", s.handleCreateConnection)
	admin("POST /admin/connections/test", s.handleTestConnection)
	admin("GET /admin/connections/{id}", s.handleEditConnection)
	admin("POST /admin/connections/{id}", s.handleUpdateConnection)
	admin("POST /admin/connections/{id}/delete", s.handleDeleteConnection)
	admin("GET /admin/connections/{id}/databases", s.handleConnectionDatabases)

	var h http.Handler = mux
	h = http.NewCrossOriginProtection().Handler(h)
	h = bodyDeadline(h)
	h = securityHeaders(h)
	h = recoverPanics(h)
	return logRequests(h)
}

// ---- middleware ----

func (s *Server) requireUser(next http.Handler) http.Handler {
	next = s.audit(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := s.sessionUser(w, r)
		if u == nil {
			target := "/login"
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				if p := r.URL.RequestURI(); p != "/" {
					target += "?next=" + url.QueryEscape(p)
				}
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.user(r).IsAdmin() {
			s.fail(w, r, http.StatusForbidden, "This page is only available to the administrator.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireConn resolves /conn/{conn} to a visible connection and its live explorer.
// Path visibility is checked before dialing so forbidden URLs never open a client.
func (s *Server) requireConn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := s.user(r)
		id := r.PathValue("conn")
		const noConn = "Connection not found, or you don't have access to it."
		if !u.CanSeeConn(id) {
			s.deny(w, r, http.StatusNotFound, noConn)
			return
		}
		c, err := s.store.GetConnection(id)
		if err != nil {
			s.fail(w, r, http.StatusNotFound, noConn)
			return
		}
		if db := r.PathValue("db"); db != "" {
			if !u.CanSeeDB(id, db) {
				s.deny(w, r, http.StatusNotFound, "Database not found, or you don't have access to it.")
				return
			}
			if coll := r.PathValue("coll"); coll != "" && !u.CanSeeCollection(id, db, coll) {
				s.deny(w, r, http.StatusNotFound, "Collection not found, or you don't have access to it.")
				return
			}
		}
		ctx := context.WithValue(r.Context(), connKey{}, c)
		ex, err := s.pool.Get(ctx, c.ID, c.URI)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			failed := "Could not connect to " + c.Name + ": "
			s.fail(w, r.WithContext(ctx), http.StatusBadGateway, failed+connErrFor(u, err, *c))
			auditFrom(r).Error = failed + connErrText(err, *c) // the audit log is administrator-only
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, expKey{}, ex)))
	})
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	if u := s.sessionUser(w, r); u != nil {
		r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
	}
	s.fail(w, r, http.StatusNotFound, "The page you're looking for doesn't exist.")
}

func securityHeaders(next http.Handler) http.Handler {
	// 'unsafe-inline' styles only: templates may size bars with style attributes; scripts stay strictly 'self'.
	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
		"font-src 'self' https://fonts.gstatic.com; img-src 'self' data:; connect-src 'self'; object-src 'none'; " +
		"base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// bodyDeadline stops a client that stalls its request body from holding a connection forever.
// Size limits are set where bodies are parsed, in audit.
func bodyDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Without a body the server is already reading in the background, and a deadline
		// would cancel the request's context.
		if r.Body != http.NoBody {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTimeout))
		}
		next.ServeHTTP(w, r)
	})
}

func recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("panic", "method", r.Method, "path", r.URL.Path, "err", v, "stack", string(debug.Stack()))
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush keeps streaming exports working for handlers that type-assert http.Flusher.
func (w *statusWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", sw.status, "dur", time.Since(start).Round(time.Microsecond))
	})
}

func staticHandler(fsys fs.FS) http.Handler {
	files := http.StripPrefix("/static/", http.FileServerFS(fsys))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		files.ServeHTTP(w, r)
	})
}

// ---- sessions & flash ----

func (s *Server) sessionUser(w http.ResponseWriter, r *http.Request) *auth.User {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	u, err := s.store.SessionUser(c.Value)
	if err != nil {
		if errors.Is(err, auth.ErrNotFound) {
			s.clearSessionCookie(w)
		} else {
			slog.Error("session lookup failed", "err", err)
		}
		return nil
	}
	return u
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: int(s.cfg.SessionTTL.Seconds()),
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) flashRedirect(w http.ResponseWriter, r *http.Request, url, kind, msg string) {
	switch rec := auditFrom(r); kind {
	case "error":
		rec.Failed, rec.Error = true, msg
	case "success":
		rec.flash = msg
	}
	if utf8.RuneCountInString(msg) > 400 {
		msg = string([]rune(msg)[:400]) + "…"
	}
	b, _ := json.Marshal(Flash{Kind: kind, Message: msg})
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: base64.RawURLEncoding.EncodeToString(b), Path: "/", MaxAge: 60,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, url, http.StatusSeeOther)
}

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *Flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return nil
	}
	var f Flash
	if json.Unmarshal(b, &f) != nil || f.Message == "" {
		return nil
	}
	if f.Kind != "success" && f.Kind != "error" {
		f.Kind = "info"
	}
	return &f
}

// ---- rendering & errors ----

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page string, v View) {
	t, ok := s.pages[page]
	if !ok {
		slog.Error("unknown template", "page", page)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	v.User = s.user(r)
	v.Flash = s.takeFlash(w, r)
	v.Version = s.cfg.Version
	v.AssetVer = s.assetVer
	v.Path = r.URL.Path
	v.CurrentConn = s.connID(r)
	v.CurrentDB = r.PathValue("db")
	v.CurrentColl = r.PathValue("coll")
	if v.User != nil && !v.Bare {
		v.Connections = s.connRefs(v.User)
		for i := range v.Connections {
			if v.Connections[i].ID == v.CurrentConn {
				v.Conn = &v.Connections[i]
			}
		}
		if ex := s.exp(r); ex != nil {
			if dbs, err := s.visibleDatabases(r); err == nil {
				for _, d := range dbs {
					v.Databases = append(v.Databases, d.Name)
				}
			}
			if v.CurrentDB != "" {
				if cols, err := ex.CollectionNames(r.Context(), v.CurrentDB); err == nil {
					for _, c := range cols {
						if v.User.CanSeeCollection(v.CurrentConn, v.CurrentDB, c.Name) {
							v.Collections = append(v.Collections, c)
						}
					}
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", v); err != nil {
		slog.Error("render template", "page", page, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (s *Server) user(r *http.Request) *auth.User {
	u, _ := r.Context().Value(userKey{}).(*auth.User)
	return u
}

// exp is the explorer of the current connection; nil outside /conn/ routes.
func (s *Server) exp(r *http.Request) *explorer.Explorer {
	ex, _ := r.Context().Value(expKey{}).(*explorer.Explorer)
	return ex
}

func (s *Server) connID(r *http.Request) string { return r.PathValue("conn") }

func (s *Server) conn(r *http.Request) *auth.Connection {
	c, _ := r.Context().Value(connKey{}).(*auth.Connection)
	return c
}

func (s *Server) can(w http.ResponseWriter, r *http.Request, a auth.Action, db, coll string) bool {
	if u := s.user(r); u != nil && u.Can(a, s.connID(r), db, coll) {
		return true
	}
	ns := db
	if coll != "" {
		ns += "." + coll
	}
	s.fail(w, r, http.StatusForbidden, fmt.Sprintf("Your account lacks the %q privilege on %s. Ask the administrator to add you to a group that includes it.", a, ns))
	return false
}

// deny rejects a request the user has no access to; it is audited as access.denied.
func (s *Server) deny(w http.ResponseWriter, r *http.Request, status int, msg string) {
	auditFrom(r).denied = true
	s.fail(w, r, status, msg)
}

// fail renders the error page. 403 always counts as an access denial in the audit log.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	rec := auditFrom(r)
	rec.Failed, rec.Error = true, msg
	if status == http.StatusForbidden {
		rec.denied = true
	}
	s.render(w, r, status, "error", View{
		Title: http.StatusText(status),
		Data:  errorData{Status: status, Message: msg},
		Bare:  s.user(r) == nil,
	})
}

// auth errors are user-facing sentences, possibly wrapped with detail (e.g. which grant is invalid).
var authErrors = []error{
	auth.ErrInvalidCredentials, auth.ErrUsernameTaken, auth.ErrAdminProtected, auth.ErrWeakPassword, auth.ErrInvalidUsername,
	auth.ErrInvalidGrant, auth.ErrNameTaken, auth.ErrInvalidName, auth.ErrInvalidURI,
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	var ie *explorer.InputError
	var se mongo.ServerError
	switch {
	case errors.As(err, &ie):
		s.fail(w, r, http.StatusBadRequest, ie.Msg)
	case errors.Is(err, explorer.ErrNotFound), errors.Is(err, auth.ErrNotFound), errors.Is(err, mongo.ErrNoDocuments):
		s.fail(w, r, http.StatusNotFound, "The requested item was not found. It may have been deleted.")
	case errors.Is(err, context.Canceled):
		slog.Debug("request canceled", "path", r.URL.Path)
	case slices.ContainsFunc(authErrors, func(e error) bool { return errors.Is(err, e) }):
		s.fail(w, r, http.StatusBadRequest, userMessage(err))
	case mongo.IsTimeout(err):
		slog.Warn("operation timed out", "method", r.Method, "path", r.URL.Path, "err", err)
		s.fail(w, r, http.StatusGatewayTimeout, userMessage(err))
	case isConnError(err):
		s.fail(w, r, http.StatusBadGateway, userMessage(err))
	case errors.As(err, &se):
		slog.Warn("mongodb rejected request", "method", r.Method, "path", r.URL.Path, "err", err)
		s.fail(w, r, http.StatusBadRequest, userMessage(err))
	default:
		slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		s.fail(w, r, http.StatusInternalServerError, "Something went wrong while talking to MongoDB. Check the server logs for details.")
	}
}

// isConnError reports whether err came from reaching or signing in to MongoDB rather than
// from a reply to the request. Its text names server addresses.
func isConnError(err error) bool {
	var ce topology.ConnectionError
	return mongo.IsNetworkError(err) || errors.As(err, &ce)
}

func userMessage(err error) string {
	var ie *explorer.InputError
	if errors.As(err, &ie) {
		return ie.Msg
	}
	if isConnError(err) {
		slog.Warn("mongodb connection failed", "err", err)
		if mongo.IsTimeout(err) {
			return "The operation timed out. Try a narrower filter or add an index."
		}
		return "The connection to MongoDB failed. Try again, or ask the administrator to check it."
	}
	var we mongo.WriteException
	if errors.As(err, &we) {
		if len(we.WriteErrors) > 0 {
			return we.WriteErrors[0].Message
		}
		if we.WriteConcernError != nil {
			return we.WriteConcernError.Message
		}
	}
	var bwe mongo.BulkWriteException
	if errors.As(err, &bwe) {
		if len(bwe.WriteErrors) > 0 {
			return bwe.WriteErrors[0].Message
		}
		if bwe.WriteConcernError != nil {
			return bwe.WriteConcernError.Message
		}
	}
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Message != "" {
		return ce.Message
	}
	for _, e := range authErrors {
		if errors.Is(err, e) {
			return err.Error()
		}
	}
	switch {
	case errors.Is(err, auth.ErrNotFound), errors.Is(err, explorer.ErrNotFound), errors.Is(err, mongo.ErrNoDocuments):
		return "Not found. It may have been deleted."
	case mongo.IsTimeout(err):
		return "The operation timed out. Try a narrower filter or add an index."
	}
	return "Something went wrong. Check the server logs for details."
}

// ---- visibility helpers ----

// hideSource blanks a view's source collection name when the user may not see that collection.
func (s *Server) hideSource(r *http.Request, db string, ci *explorer.CollInfo) {
	if ci.ViewOn != "" && !s.user(r).CanSeeCollection(s.connID(r), db, ci.ViewOn) {
		ci.ViewOn = ""
	}
}

// sameOrigin reports whether a GET came from BsonDeck itself or was typed or bookmarked.
// CrossOriginProtection does not cover GET, so handlers that record something check this.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "": // browsers omit it over plain HTTP, except on localhost
		ref, err := url.Parse(r.Referer())
		return err == nil && ref.Host != "" && ref.Host == r.Host
	}
	return false
}

var errNoConn = errors.New("no connection selected")

func (s *Server) visibleDatabases(r *http.Request) ([]explorer.DBInfo, error) {
	ex := s.exp(r)
	if ex == nil {
		return nil, errNoConn
	}
	all, err := ex.ListDatabases(r.Context())
	if err != nil {
		return nil, err
	}
	u, conn := s.user(r), s.connID(r)
	out := all[:0]
	for _, d := range all {
		if u.CanSeeDB(conn, d.Name) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *Server) visibleCollections(r *http.Request, db string) ([]explorer.CollInfo, error) {
	ex := s.exp(r)
	if ex == nil {
		return nil, errNoConn
	}
	all, err := ex.ListCollections(r.Context(), db)
	if err != nil {
		return nil, err
	}
	u, conn := s.user(r), s.connID(r)
	out := all[:0]
	for _, c := range all {
		if u.CanSeeCollection(conn, db, c.Name) {
			s.hideSource(r, db, &c)
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *Server) policy(r *http.Request, db string) explorer.PipelinePolicy {
	u, conn := s.user(r), s.connID(r)
	return explorer.PipelinePolicy{
		Read:  func(c string) bool { return u.Can(auth.ActFind, conn, db, c) },
		Write: func(c string) bool { return u.Can(auth.ActInsert, conn, db, c) && u.Can(auth.ActRemove, conn, db, c) },
	}
}

// connRefs lists the connections u may use, sorted by name.
func (s *Server) connRefs(u *auth.User) []ConnRef {
	var out []ConnRef
	for _, c := range s.store.ListConnections() {
		if u.CanSeeConn(c.ID) {
			out = append(out, ConnRef{ID: c.ID, Name: c.Name, Host: connHosts(c.URI)})
		}
	}
	return out
}

// connHosts returns the host list of a MongoDB URI without scheme, userinfo,
// database or options; "" when uri is not a mongodb:// or mongodb+srv:// URI.
func connHosts(uri string) string {
	rest, ok := strings.CutPrefix(uri, "mongodb://")
	if !ok {
		if rest, ok = strings.CutPrefix(uri, "mongodb+srv://"); !ok {
			return ""
		}
	}
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		// An '@' out here means a password with an unencoded '/' or '?': the "host" is part of it.
		if strings.Contains(rest[i:], "@") {
			return ""
		}
		rest = rest[:i]
	}
	return rest[strings.LastIndexByte(rest, '@')+1:]
}

func connURL(conn string) string { return "/conn/" + url.PathEscape(conn) }

func dbURL(conn, db string) string { return connURL(conn) + "/db/" + url.PathEscape(db) }

func collURL(conn, db, coll string) string { return dbURL(conn, db) + "/c/" + url.PathEscape(coll) }

// ---- template funcs ----

var templateFuncs = template.FuncMap{
	"bytes":    fmtBytes,
	"num":      fmtNum,
	"pct":      fmtPct,
	"ago":      fmtAgo,
	"date":     fmtDate,
	"dur":      fmtDur,
	"dict":     dict,
	"list":     func(v ...any) []any { return v },
	"pathEsc":  url.PathEscape,
	"queryEsc": url.QueryEscape,
	"connURL":  connURL,
	"dbURL":    dbURL,
	"collURL":  collURL,
	"can": func(u *auth.User, action, conn, db, coll string) bool {
		return u != nil && u.Can(auth.Action(action), conn, db, coll)
	},
	"initials":  initials,
	"json":      func(v any) string { return explorer.ToJSON(v, true) },
	"add":       func(a, b any) int64 { return toInt64(a) + toInt64(b) },
	"truncate":  truncate,
	"contains":  func(list []string, s string) bool { return slices.Contains(list, s) },
	"hasPrefix": strings.HasPrefix,
	"join":      strings.Join,
	"lower":     strings.ToLower,
	"upper":     strings.ToUpper,
}

// initials gives up to two uppercase letters: first letters of the first two words, else the first two letters.
func initials(name string) string {
	words := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	var rs []rune
	switch len(words) {
	case 0:
		return "?"
	case 1:
		rs = []rune(words[0])
		rs = rs[:min(2, len(rs))]
	default:
		rs = []rune{[]rune(words[0])[0], []rune(words[1])[0]}
	}
	return strings.ToUpper(string(rs))
}

// numeric deref+convert so templates can pass any int/uint/float (or pointer to one).
func toFloat(v any) float64 {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer && !rv.IsNil() {
		rv = rv.Elem()
	}
	switch {
	case rv.CanInt():
		return float64(rv.Int())
	case rv.CanUint():
		return float64(rv.Uint())
	case rv.CanFloat():
		return rv.Float()
	}
	return 0
}

func toInt64(v any) int64 {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer && !rv.IsNil() {
		rv = rv.Elem()
	}
	switch {
	case rv.CanInt():
		return rv.Int()
	case rv.CanUint():
		return int64(rv.Uint())
	case rv.CanFloat():
		return int64(rv.Float())
	}
	return 0
}

func fmtBytes(v any) string {
	n := toFloat(v)
	if n < 1024 {
		return strconv.FormatInt(int64(n), 10) + " B"
	}
	const units = "KMGTPE"
	i := -1
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %cB", n, units[i])
}

func fmtNum(v any) string {
	s := strconv.FormatInt(toInt64(v), 10)
	sign := ""
	if s[0] == '-' {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	b.WriteString(sign)
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func fmtPct(v any) string {
	return strings.TrimSuffix(strconv.FormatFloat(toFloat(v), 'f', 1, 64), ".0") + "%"
}

func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, !t.IsZero()
	case *time.Time:
		if t != nil && !t.IsZero() {
			return *t, true
		}
	}
	return time.Time{}, false
}

func fmtAgo(v any) string {
	t, ok := asTime(v)
	if !ok {
		return "never"
	}
	d := time.Since(t)
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit + " ago"
		}
		return strconv.Itoa(n) + " " + unit + "s ago"
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min ago"
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour")
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/24), "day")
	}
	return t.UTC().Format("2006-01-02")
}

func fmtDate(v any) string {
	t, ok := asTime(v)
	if !ok {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

func fmtDur(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 2, 64) + " ms"
	case d < time.Second:
		return strconv.FormatInt(d.Milliseconds(), 10) + " ms"
	case d < time.Minute:
		return strconv.FormatFloat(d.Seconds(), 'f', 2, 64) + " s"
	case d < 24*time.Hour:
		return d.Round(time.Second).String()
	}
	days := int(d / (24 * time.Hour))
	return fmt.Sprintf("%dd %dh", days, int((d-time.Duration(days)*24*time.Hour)/time.Hour))
}

func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, errors.New("dict: odd number of arguments")
	}
	m := make(map[string]any, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
		}
		m[k] = kv[i+1]
	}
	return m, nil
}

func truncate(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
