package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
)

func TestConnectionErrorsHideAddresses(t *testing.T) {
	// The driver reports a lost connection as a CommandError, which also counts as a server reply.
	err := mongo.CommandError{Message: "connection(10.1.2.3:27017[-4]) incomplete read", Labels: []string{"NetworkError"}}
	docsMsg, _ := docsUserErr(err)
	for _, msg := range []string{userMessage(err), docsMsg} {
		if strings.Contains(msg, "10.1.2.3") || msg == "" {
			t.Errorf("message = %q", msg)
		}
	}
	c := auth.Connection{Name: "c", URI: "mongodb://db.internal"}
	cause := errors.New("lookup db.internal on 10.0.0.2:53: no such host")
	if msg := connErrFor(&auth.User{}, cause, c); strings.Contains(msg, "10.0.0.2") {
		t.Errorf("non-admin message = %q", msg)
	}
}

func TestConnHostsHidesCredentials(t *testing.T) {
	for uri, want := range map[string]string{
		"mongodb://user:pa?ss@host:27017/db?x=1": "",
		"mongodb://user:pa/ss@host":              "",
		"mongodb://user:p@ss/word@host":          "",
		"mongodb://user:p%40ss@host/db":          "host",
		"mongodb://user:p@ss@h1,h2/?tls=true":    "h1,h2",
		"mongodb+srv://cluster.example.net?w=1":  "cluster.example.net",
		"http://user:pw@host":                    "",
	} {
		if got := connHosts(uri); got != want {
			t.Errorf("connHosts(%q) = %q, want %q", uri, got, want)
		}
	}
}

func TestRenameGains(t *testing.T) {
	u := &auth.User{Role: auth.RoleUser, Grants: []auth.Grant{
		{Conn: "c", DB: "d", Role: auth.DBRoleDBAdmin},
		{Conn: "c", DB: "d", Collection: "scratch", Role: auth.DBRoleRead},
		{Conn: "c", DB: "d", Collection: "other", Role: auth.DBRoleRead},
	}}
	if act, gains := renameGains(u, "c", "d", "secret", "scratch"); !gains || act != auth.ActFind {
		t.Errorf("renaming onto a readable name: got %q, %v", act, gains)
	}
	for _, to := range []string{"archive", "other"} {
		if act, gains := renameGains(u, "c", "d", "scratch", to); gains {
			t.Errorf("renaming scratch to %s gains %q", to, act)
		}
	}
}

func TestPostBodyLimit(t *testing.T) {
	store, err := auth.Open(filepath.Join(t.TempDir(), "bsondeck.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s, err := New(Config{}, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := &auth.User{ID: "r", Role: auth.RoleUser, Grants: []auth.Grant{{Conn: "c", DB: "d", Role: auth.DBRoleRead}}}
	writer := &auth.User{ID: "w", Role: auth.RoleUser, Grants: []auth.Grant{{Conn: "c", DB: "d", Role: auth.DBRoleReadWrite}}}
	large := url.Values{"doc": {strings.Repeat("a", maxFormBytes)}}.Encode()

	const docs = "POST /conn/{conn}/db/{db}/c/{coll}/docs"
	for _, tc := range []struct {
		name, pattern string
		user          *auth.User
		want          int
	}{
		{"document insert", docs, writer, http.StatusOK},
		{"insert without the privilege", docs, reader, http.StatusRequestEntityTooLarge},
		{"ordinary form", "POST /conn/{conn}/db/{db}/c/{coll}/saved", writer, http.StatusRequestEntityTooLarge},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(large))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Pattern = tc.pattern
		r.SetPathValue("conn", "c")
		r.SetPathValue("db", "d")
		r.SetPathValue("coll", "x")
		w := httptest.NewRecorder()
		h := s.audit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, tc.user)))
		if w.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}

func TestLargeRequestSlots(t *testing.T) {
	var l largeRequests
	for _, u := range []string{"a", "b", "c"} {
		if !l.take(u) {
			t.Fatalf("%s refused", u)
		}
	}
	if l.take("d") {
		t.Error("more than maxLargeRequests at once")
	}
	l.release("a")
	if l.take("b") || !l.take("d") {
		t.Error("want one per user, and a released slot free again")
	}
}

func TestUnparsableSignInNotAudited(t *testing.T) {
	store, err := auth.Open(filepath.Join(t.TempDir(), "bsondeck.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s, err := New(Config{}, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/login", "/logout"} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("a=%zz"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", path, w.Code)
		}
	}
	if _, n, err := store.ListAudit(auth.AuditFilter{}); err != nil || n != 0 {
		t.Errorf("%d audit entries, err %v", n, err)
	}
}

func TestClientIP(t *testing.T) {
	for _, tc := range []struct {
		trusted   bool
		forwarded []string
		want      string
	}{
		{false, []string{"203.0.113.7"}, "10.0.0.1"},
		{true, nil, "10.0.0.1"},
		{true, []string{"1.2.3.4, 203.0.113.7"}, "203.0.113.7"},
		{true, []string{"1.2.3.4", "5.6.7.8, 2001:db8::1"}, "2001:db8::1"},
		{true, []string{"203.0.113.7:5555"}, "203.0.113.7"},
		{true, []string{"1.2.3.4, unknown"}, "10.0.0.1"},
	} {
		s := &Server{cfg: Config{TrustedProxy: tc.trusted}}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "10.0.0.1:40000"
		for _, v := range tc.forwarded {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := s.clientIP(r); got != tc.want {
			t.Errorf("trusted=%v %q: clientIP = %q, want %q", tc.trusted, tc.forwarded, got, tc.want)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		site, referer string
		want          bool
	}{
		{"same-origin", "", true},
		{"none", "", true},
		{"cross-site", "http://db.lan:8080/", false},
		{"same-site", "", false},
		{"", "http://db.lan:8080/conn/x", true},
		{"", "", false},
		{"", "http://evil.example/", false},
		{"", "http://db.lan/", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://db.lan:8080/", nil)
		r.Header.Set("Sec-Fetch-Site", tc.site)
		r.Header.Set("Referer", tc.referer)
		if got := sameOrigin(r); got != tc.want {
			t.Errorf("site %q referer %q: sameOrigin = %v, want %v", tc.site, tc.referer, got, tc.want)
		}
	}
}
