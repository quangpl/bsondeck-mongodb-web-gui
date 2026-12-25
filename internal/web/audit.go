package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

const (
	actLogin       = "auth.login"
	actLoginFailed = "auth.login_failed"
	actDenied      = "access.denied"
)

// auditActions maps route patterns to audit actions. Every POST route must be listed;
// an empty action marks a read-only POST. Among GET routes only exports are listed.
var auditActions = map[string]string{
	"POST /login":            actLogin,
	"POST /logout":           "auth.logout",
	"POST /account/password": "account.password",

	"POST /conn/{conn}/databases":                              "database.create",
	"POST /conn/{conn}/db/{db}/drop":                           "database.drop",
	"POST /conn/{conn}/db/{db}/collections":                    "collection.create",
	"POST /conn/{conn}/db/{db}/views":                          "view.create",
	"POST /conn/{conn}/db/{db}/c/{coll}/rename":                "collection.rename",
	"POST /conn/{conn}/db/{db}/c/{coll}/drop":                  "collection.drop",
	"POST /conn/{conn}/db/{db}/c/{coll}/docs":                  "document.insert",
	"POST /conn/{conn}/db/{db}/c/{coll}/d/{id}":                "document.update",
	"POST /conn/{conn}/db/{db}/c/{coll}/d/{id}/delete":         "document.delete",
	"POST /conn/{conn}/db/{db}/c/{coll}/update-many":           "document.update_many",
	"POST /conn/{conn}/db/{db}/c/{coll}/delete-many":           "document.delete_many",
	"POST /conn/{conn}/db/{db}/c/{coll}/import":                "document.import",
	"GET /conn/{conn}/db/{db}/c/{coll}/export":                 "document.export",
	"POST /conn/{conn}/db/{db}/c/{coll}/aggregate":             "aggregate.run",
	"POST /conn/{conn}/db/{db}/c/{coll}/indexes":               "index.create",
	"POST /conn/{conn}/db/{db}/c/{coll}/indexes/{name}/drop":   "index.drop",
	"POST /conn/{conn}/db/{db}/c/{coll}/indexes/{name}/hidden": "index.hide",
	"POST /conn/{conn}/db/{db}/c/{coll}/validation":            "validation.update",
	"POST /conn/{conn}/db/{db}/c/{coll}/saved":                 "query.save",
	"POST /conn/{conn}/db/{db}/c/{coll}/saved/{sid}/delete":    "query.delete",
	"POST /conn/{conn}/db/{db}/c/{coll}/code":                  "",
	"POST /conn/{conn}/db/{db}/c/{coll}/view":                  "view.update",
	"POST /conn/{conn}/ops/kill":                               "op.kill",
	"POST /conn/{conn}/shell":                                  "shell.run",
	"POST /admin/users":                                        "user.create",
	"POST /admin/users/{id}":                                   "user.update",
	"POST /admin/users/{id}/password":                          "user.password",
	"POST /admin/users/{id}/delete":                            "user.delete",
	"POST /admin/groups":                                       "group.create",
	"POST /admin/groups/{id}":                                  "group.update",
	"POST /admin/groups/{id}/delete":                           "group.delete",
	"POST /admin/connections":                                  "connection.create",
	"POST /admin/connections/test":                             "connection.test",
	"POST /admin/connections/{id}":                             "connection.update",
	"POST /admin/connections/{id}/delete":                      "connection.delete",
}

var auditLabels = map[string]string{
	actLogin:               "Signed in",
	"auth.logout":          "Signed out",
	actLoginFailed:         "Failed sign-in",
	actDenied:              "Access denied",
	"account.password":     "Change own password",
	"database.create":      "Create database",
	"database.drop":        "Drop database",
	"collection.create":    "Create collection",
	"collection.rename":    "Rename collection",
	"collection.drop":      "Drop collection",
	"view.create":          "Create view",
	"view.update":          "Update view",
	"document.insert":      "Insert documents",
	"document.update":      "Update document",
	"document.delete":      "Delete document",
	"document.update_many": "Update many documents",
	"document.delete_many": "Delete many documents",
	"document.import":      "Import documents",
	"document.export":      "Export documents",
	"aggregate.run":        "Run aggregation",
	"aggregate.explain":    "Explain aggregation",
	"aggregate.preview":    "Preview aggregation",
	"index.create":         "Create index",
	"index.drop":           "Drop index",
	"index.hide":           "Hide or unhide index",
	"validation.update":    "Update validation",
	"query.save":           "Save query",
	"query.delete":         "Delete saved query",
	"op.kill":              "Kill operation",
	"shell.run":            "Run shell command",
	"user.create":          "Create user",
	"user.update":          "Update user",
	"user.password":        "Reset user password",
	"user.delete":          "Delete user",
	"group.create":         "Create group",
	"group.update":         "Update group",
	"group.delete":         "Delete group",
	"connection.create":    "Add connection",
	"connection.update":    "Update connection",
	"connection.delete":    "Delete connection",
	"connection.test":      "Test connection",
}

func actionLabel(action string) string { return cmp.Or(auditLabels[action], action) }

// auditRecord is what a handler can add to the audit entry of the current request.
// The middleware fills in who, where and the outcome, and redacts every text field.
type auditRecord struct {
	Action, Target, Summary, Before, After, Error string
	Skip, Failed                                  bool

	userID, username string
	connID, connName string // set when the connection is not the {conn} path value
	flash            string // success message shown to the user; the default Summary
	denied           bool
}

type auditKey struct{}

// auditFrom returns the audit record of r; a throwaway one when the request isn't audited.
func auditFrom(r *http.Request) *auditRecord {
	if rec, ok := r.Context().Value(auditKey{}).(*auditRecord); ok {
		return rec
	}
	return &auditRecord{}
}

// Limits on the POST body the server parses: signed-out clients (the login form), ordinary
// forms, and maxBodyBytes only for the routes in bulkBodyRoutes.
const (
	maxAnonymousBody = 64 << 10
	maxFormBytes     = 1 << 20
)

const importRoute = "POST /conn/{conn}/db/{db}/c/{coll}/import"

// bulkBodyRoutes carry documents. The larger body limit applies only to users holding the action.
var bulkBodyRoutes = map[string]auth.Action{
	importRoute: auth.ActInsert,
	"POST /conn/{conn}/db/{db}/c/{coll}/docs":        auth.ActInsert,
	"POST /conn/{conn}/db/{db}/c/{coll}/d/{id}":      auth.ActUpdate,
	"POST /conn/{conn}/db/{db}/c/{coll}/update-many": auth.ActUpdate,
	"POST /conn/{conn}/db/{db}/c/{coll}/delete-many": auth.ActRemove,
}

// audit records one entry for every POST, every export and every denied request.
func (s *Server) audit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action, known := auditActions[r.Pattern]
		if !known && r.Method == http.MethodPost {
			action = "request.post" // a state change must never go unrecorded
		}
		rec := &auditRecord{Action: action}
		u := s.user(r)
		if u != nil {
			rec.userID, rec.username = u.ID, u.Username
		}
		r = r.WithContext(context.WithValue(r.Context(), auditKey{}, rec))
		sw := &statusWriter{ResponseWriter: w}
		done := false
		defer func() { // also runs while a panic unwinds towards recoverPanics
			if !done {
				rec.Failed, rec.Error = true, "Internal error: the request crashed"
			}
			s.writeAudit(r, rec, sw.status)
		}()
		if r.Method == http.MethodPost {
			limit := int64(maxFormBytes)
			if u == nil {
				limit = maxAnonymousBody
			} else if act, ok := bulkBodyRoutes[r.Pattern]; ok && u.Can(act, r.PathValue("conn"), r.PathValue("db"), r.PathValue("coll")) {
				limit = maxBodyBytes
				// Taken before the body is read, so that the memory of an upload is bounded too.
				if r.ContentLength < 0 || r.ContentLength > maxFormBytes {
					if !s.large.take(u.ID) {
						sw.Header().Set("Retry-After", "30")
						s.fail(sw, r, http.StatusServiceUnavailable, "The server is busy with other large uploads. Try again in a moment.")
						done = true
						return
					}
					defer s.large.release(u.ID)
				}
				if r.Pattern == importRoute {
					// Unsupported only by test recorders, which have no connection to time out.
					_ = http.NewResponseController(sw).SetReadDeadline(time.Now().Add(importTimeout))
				}
			}
			r.Body = http.MaxBytesReader(sw, r.Body, limit)
			// Parse here: handlers receive copies of r, whose parsed form would be invisible to us.
			err := auditParseForm(r)
			if err == nil {
				// Reaching EOF lifts the read deadline; multipart parsing can stop short of it.
				_, err = io.Copy(io.Discard, r.Body)
			}
			if err != nil {
				status, msg := http.StatusBadRequest, "Invalid form submission."
				if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
					status, msg = http.StatusRequestEntityTooLarge, "That upload or form is too large."
				}
				// Anyone can send a broken sign-in; it tried nothing and must not grow the log.
				rec.Skip = u == nil
				s.fail(sw, r, status, msg)
				done = true
				return
			}
		}
		next.ServeHTTP(sw, r)
		done = true
	})
}

// maxLargeRequests is how many bodies over maxFormBytes the server handles at once; each user
// gets one, so that a single account cannot hold them all.
const maxLargeRequests = 3

type largeRequests struct {
	mu   sync.Mutex
	busy map[string]bool // user IDs with a large request in flight
}

func (l *largeRequests) take(userID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy[userID] || len(l.busy) >= maxLargeRequests {
		return false
	}
	if l.busy == nil {
		l.busy = map[string]bool{}
	}
	l.busy[userID] = true
	return true
}

func (l *largeRequests) release(userID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.busy, userID)
}

func auditParseForm(r *http.Request) error {
	if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t == "multipart/form-data" {
		return r.ParseMultipartForm(maxBodyBytes)
	}
	return r.ParseForm()
}

func (s *Server) writeAudit(r *http.Request, rec *auditRecord, status int) {
	if rec.denied {
		// Another site can send the user's browser to any URL; that is not the user trying it.
		// A request with no browser headers at all (a script probing URLs) is still recorded.
		if r.Method != http.MethodPost && !sameOrigin(r) && (r.Header.Get("Sec-Fetch-Site") != "" || r.Referer() != "") {
			return
		}
		tried := r.Method + " " + r.URL.Path
		if rec.Action != "" {
			tried = strings.ToLower(actionLabel(rec.Action))
		}
		rec.Action, rec.Summary, rec.Target = actDenied, "Tried to "+tried, r.URL.Path
	}
	if rec.Skip || rec.Action == "" {
		return
	}
	if status == 0 && r.Context().Err() != nil {
		rec.Failed, rec.Error = true, cmp.Or(rec.Error, "The request was canceled before it finished")
	}

	// r.Form is what r.FormValue reads: body values first, then the URL query.
	form := r.Form
	if r.Method != http.MethodPost {
		form = r.URL.Query()
	}
	e := auth.AuditEntry{
		UserID:     rec.userID,
		Username:   rec.username,
		IP:         s.clientIP(r),
		Action:     rec.Action,
		ConnID:     cmp.Or(rec.connID, r.PathValue("conn")),
		ConnName:   rec.connName,
		DB:         r.PathValue("db"),
		Collection: r.PathValue("coll"),
		OK:         !rec.Failed && status < http.StatusBadRequest,
	}
	switch e.Action {
	case "database.create":
		e.DB, e.Collection = form.Get("db"), form.Get("collection")
	case "collection.create", "view.create":
		e.Collection = form.Get("name")
	case "shell.run":
		e.DB = cmp.Or(r.PostForm.Get("db"), "admin") // the shell ignores the query
	case "aggregate.run":
		switch r.PostForm.Get("action") {
		case "explain":
			e.Action = "aggregate.explain"
		case "preview":
			e.Action = "aggregate.preview"
		}
	}
	e.DB, e.Collection = clip(strings.TrimSpace(e.DB), maxAuditName), clip(strings.TrimSpace(e.Collection), maxAuditName)
	if e.ConnName == "" && e.ConnID != "" {
		if c, err := s.store.GetConnection(e.ConnID); err == nil {
			e.ConnName = c.Name
		}
	}

	target := rec.Target
	if target == "" {
		target = auditTarget(r, e.Action, form)
	}
	summary := cmp.Or(rec.Summary, rec.flash)
	before, after := rec.Before, rec.After
	// These actions carry credentials in their forms or are described by their handler.
	described := !rec.denied && slices.ContainsFunc([]string{"auth.", "account.", "user.", "group.", "connection."},
		func(p string) bool { return strings.HasPrefix(e.Action, p) })
	if !described && (summary == "" || before == "" && after == "") {
		lines := auditFormLines(r, form)
		if summary == "" {
			summary = truncate(strings.Join(strings.Fields(strings.Join(lines, " · ")), " "), 300)
		}
		if before == "" && after == "" {
			after = strings.Join(lines, "\n")
		}
	}
	e.Target, e.Summary = redactText(target), redactText(summary)
	e.Before, e.After = clipMarked(redactText(before), maxAuditDoc), clipMarked(redactText(after), maxAuditDoc)
	e.Error = redactText(rec.Error)
	if err := s.store.AppendAudit(e); err != nil {
		slog.Error("audit write failed", "action", e.Action, "user", e.Username, "err", err)
	}
}

func auditTarget(r *http.Request, action string, form url.Values) string {
	if id := r.PathValue("id"); id != "" {
		if strings.HasPrefix(action, "document.") {
			if v, err := explorer.DecodeID(id); err == nil {
				return "_id: " + explorer.ToJSON(v, false)
			}
		}
		return id
	}
	if action == "collection.rename" {
		return strings.TrimSpace(form.Get("to"))
	}
	return cmp.Or(r.PathValue("name"), r.PathValue("sid"))
}

const (
	maxAuditName  = 255
	maxAuditValue = 16 << 10
	maxAuditDoc   = 64 << 10 // what the store keeps of Before and After
	truncatedMark = " …[truncated]"
)

var secretFields = []string{"password", "pwd", "uri", "current", "confirm", "secret", "token"}

// auditFormLines lists the submitted values as "name: value" lines, with secrets removed.
// Uploads are described by name and size only. The lines stop at about maxAuditDoc bytes.
func auditFormLines(r *http.Request, form url.Values) []string {
	var lines []string
	left := maxAuditDoc
	add := func(line string) bool {
		if left <= 0 {
			lines = append(lines, "[more fields left out]")
			return false
		}
		left -= len(line) + 1
		lines = append(lines, line)
		return true
	}
	for _, name := range slices.Sorted(maps.Keys(form)) {
		switch name {
		case "action", "back", "next", "view": // navigation state; "back" is an encoded query that could hide secrets
			continue
		}
		values := form[name]
		if !slices.ContainsFunc(values, func(v string) bool { return strings.TrimSpace(v) != "" }) {
			continue
		}
		lower := strings.ToLower(name)
		var v string
		switch {
		case slices.ContainsFunc(secretFields, func(f string) bool { return strings.Contains(lower, f) }):
			v = "****"
		case name == "text": // pasted import data
			n := 0
			for _, s := range values {
				n += len(s)
			}
			v = fmtBytes(n) + " pasted"
		default:
			v = auditValue(values)
		}
		if !add(clipMarked(name, maxAuditName) + ": " + v) {
			return lines
		}
	}
	if r.MultipartForm != nil {
		for _, files := range r.MultipartForm.File {
			for _, f := range files {
				if f.Filename != "" && !add(fmt.Sprintf("file: %s (%s)", clipMarked(f.Filename, maxAuditName), fmtBytes(f.Size))) {
					return lines
				}
			}
		}
	}
	return lines
}

// auditValue joins and redacts one field's values, keeping at most maxAuditValue bytes.
// Surrounding whitespace is dropped first, so padding cannot push the content out.
func auditValue(values []string) string {
	v, cut := strings.TrimSpace(values[0]), false
	if len(values) > 1 {
		var b strings.Builder
		b.WriteString(clip(v, maxAuditValue+1))
		for _, s := range values[1:] {
			if b.Len() > maxAuditValue {
				break
			}
			b.WriteString(", ")
			b.WriteString(clip(strings.TrimSpace(s), maxAuditValue))
		}
		v = b.String()
	}
	if len(v) > maxAuditValue {
		v, cut = clip(v, maxAuditValue), true
	}
	v = redactText(v)
	if cut {
		v += truncatedMark // after redaction, which could otherwise swallow it
	}
	return v
}

// clipMarked cuts s to at most n bytes, saying so when it does.
func clipMarked(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return clip(s, n-len(truncatedMark)) + truncatedMark
}

// clip cuts s to at most n bytes; a split rune is dropped.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

var (
	// \u00XX escapes of ASCII letters, which could otherwise disguise a key such as "p\u0077d".
	escapedLetterRe = regexp.MustCompile(`\\u00(4[1-9a-fA-F]|5[0-9aA]|6[1-9a-fA-F]|7[0-9aA])`)
	uriPasswordRe   = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://[^\s"'/:@]*:)[^\s"']*@`)
	secretKeyRe     = regexp.MustCompile(`(?i)(?:password|passwd|passphrase|pwd|secret|token|credential|api_?key|private_?key)[\w$.\-]*\\?["']?\s*(?::|!?={1,3})`)
	saslPayloadRe   = regexp.MustCompile(`(?i)payload\\?["']?\s*:`)
)

// redactText removes passwords from free text: credentials in connection strings and the
// values of password-like keys in JSON, shell syntax or query strings.
func redactText(s string) string {
	// Cap the work; the store truncates to 64 KiB, well before anything cut off here.
	s = clip(s, 128<<10)
	if strings.Contains(s, `\u00`) {
		s = escapedLetterRe.ReplaceAllStringFunc(s, func(m string) string {
			n, _ := strconv.ParseUint(m[2:], 16, 8)
			return string(rune(n))
		})
	}
	if strings.Contains(s, "://") {
		s = uriPasswordRe.ReplaceAllString(s, "${1}****@")
	}
	s = redactValues(s, secretKeyRe)
	if strings.Contains(s, "sasl") { // saslStart/saslContinue payloads carry the password
		s = redactValues(s, saslPayloadRe)
	}
	return s
}

// redactValues replaces the value following every match of key.
func redactValues(s string, key *regexp.Regexp) string {
	matches := key.FindAllStringIndex(s, -1)
	if matches == nil {
		return s
	}
	var b strings.Builder
	done := 0
	for _, m := range matches {
		if m[0] < done {
			continue // inside a value already removed
		}
		b.WriteString(s[done:m[1]])
		if s[m[1]-1] == ':' {
			b.WriteString(` "****"`)
		} else {
			b.WriteString("****")
		}
		done = valueEnd(s, m[1], s[m[1]-1] == '=')
	}
	b.WriteString(s[done:])
	return b.String()
}

// valueEnd returns the index just past the value starting at s[i]: a string, a balanced
// object, array or call, or a bare token. assigned marks "key=value" syntax.
func valueEnd(s string, i int, assigned bool) int {
	for i < len(s) && strings.IndexByte(" \t\r\n", s[i]) >= 0 {
		i++
	}
	depth := 0
	for ; i < len(s); i++ {
		switch c := s[i]; c {
		case '"', '\'':
			for i++; i < len(s) && s[i] != c; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth == 0 {
				return i
			}
			depth--
		case '&':
			if depth == 0 {
				return i
			}
		case ' ', '\t', '\r':
			if depth == 0 && assigned {
				return i
			}
		case ',', ';':
			if depth == 0 && !assigned {
				return i
			}
		case '\n':
			if depth == 0 {
				return i
			}
		}
	}
	return len(s)
}

// auditJSON renders v as indented JSON for Before/After.
func auditJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		slog.Error("encode audit document", "err", err)
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// listChanges describes which items were added to and removed from a list, "" when none.
func listChanges(what string, before, after []string) []string {
	missing := func(from, in []string) []string {
		var out []string
		for _, v := range from {
			if !slices.Contains(in, v) {
				out = append(out, v)
			}
		}
		return out
	}
	var out []string
	if added := missing(after, before); added != nil {
		out = append(out, "added "+what+": "+strings.Join(added, ", "))
	}
	if removed := missing(before, after); removed != nil {
		out = append(out, "removed "+what+": "+strings.Join(removed, ", "))
	}
	return out
}

// clientIP is the address the login throttle and the audit log attribute r to.
func (s *Server) clientIP(r *http.Request) string {
	// Only the last hop was written by the trusted proxy; the client controls the ones before it.
	if v := r.Header.Values("X-Forwarded-For"); s.cfg.TrustedProxy && len(v) > 0 {
		last := v[len(v)-1]
		last = strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])
		if ip, err := netip.ParseAddr(last); err == nil {
			return ip.String()
		}
		if ap, err := netip.ParseAddrPort(last); err == nil {
			return ap.Addr().String()
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
