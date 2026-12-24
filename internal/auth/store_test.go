package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const testPassword = "correct-horse"

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "mongoview.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func mustConn(t *testing.T, s *Store, name string) *Connection {
	t.Helper()
	c, err := s.CreateConnection(name, "mongodb://user:secret@localhost:27017/?authSource=admin")
	if err != nil {
		t.Fatalf("CreateConnection(%q): %v", name, err)
	}
	return c
}

func TestPersistenceAndFileMode(t *testing.T) {
	s, path := openTemp(t)
	if created, err := s.Bootstrap("admin", testPassword); err != nil || !created {
		t.Fatalf("Bootstrap = %v, %v", created, err)
	}
	if created, err := s.Bootstrap("other", testPassword); err != nil || created {
		t.Fatalf("second Bootstrap = %v, %v; want false, nil", created, err)
	}
	c := mustConn(t, s, "Primary")
	g, err := s.CreateGroup("Readers", []Grant{{Conn: c.ID, DB: "app", Role: DBRoleRead}})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	u, err := s.CreateUser("alice", testPassword, []string{g.ID})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, want 0600", fi.Mode().Perm())
	}
	if di, err := os.Stat(filepath.Dir(path)); err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v (%v), want 0700", di.Mode().Perm(), err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if s2.CountUsers() != 2 || len(s2.ListGroups()) != 1 || len(s2.ListConnections()) != 1 {
		t.Fatalf("reopened store lost data: %d users, %d groups, %d connections",
			s2.CountUsers(), len(s2.ListGroups()), len(s2.ListConnections()))
	}
	got, err := s2.Authenticate("alice", testPassword)
	if err != nil {
		t.Fatalf("Authenticate after reopen: %v", err)
	}
	if got.ID != u.ID || got.LastLoginAt == nil || !got.Can(ActFind, c.ID, "app", "x") {
		t.Errorf("Authenticate returned %+v", got)
	}
}

func TestOpenRejectsNonDatabaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mongoview.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("Open of a non-database file must fail")
	}
}

func TestGroupGrantsBecomeEffectiveGrants(t *testing.T) {
	s, _ := openTemp(t)
	c := mustConn(t, s, "Primary")
	shared := Grant{Conn: c.ID, DB: "app", Role: DBRoleRead}
	g1, err := s.CreateGroup("Readers", []Grant{shared})
	if err != nil {
		t.Fatal(err)
	}
	g2, err := s.CreateGroup("Writers", []Grant{shared, {Conn: "*", DB: "logs", Collection: "events", Role: DBRoleReadWrite}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("bob", testPassword, []string{g1.ID, g2.ID, g1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Groups) != 2 {
		t.Errorf("groups not deduped: %v", u.Groups)
	}
	if len(u.Grants) != 2 {
		t.Errorf("effective grants not deduped: %+v", u.Grants)
	}
	if !u.Can(ActInsert, "other", "logs", "events") || u.Can(ActInsert, c.ID, "app", "x") {
		t.Errorf("unexpected effective permissions: %+v", u.Grants)
	}

	if err := s.UpdateGroup(g1.ID, "Readers", []Grant{{Conn: c.ID, DB: "app", Role: DBRoleReadWrite}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetUser(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Can(ActInsert, c.ID, "app", "x") {
		t.Errorf("group update not reflected in effective grants: %+v", got.Grants)
	}

	// Returned values are copies.
	got.Grants[0].Role = DBRoleDBOwner
	got.Groups[0] = "tampered"
	if again, _ := s.GetUser(u.ID); again.Groups[0] == "tampered" || again.Can(ActDropDatabase, c.ID, "app", "") {
		t.Error("mutating a returned user changed store state")
	}

	if _, err := s.CreateUser("carol", testPassword, []string{"missing"}); !errors.Is(err, ErrInvalidGrant) {
		t.Errorf("unknown group: err = %v, want ErrInvalidGrant", err)
	}
	if _, err := s.CreateGroup("Bad", []Grant{{Conn: "missing", DB: "app", Role: DBRoleRead}}); !errors.Is(err, ErrInvalidGrant) {
		t.Errorf("unknown connection in grant: err = %v, want ErrInvalidGrant", err)
	}
}

func TestDeleteCascades(t *testing.T) {
	s, _ := openTemp(t)
	c1 := mustConn(t, s, "One")
	c2 := mustConn(t, s, "Two")
	g, err := s.CreateGroup("Team", []Grant{
		{Conn: c1.ID, DB: "app", Role: DBRoleRead},
		{Conn: c2.ID, DB: "app", Role: DBRoleRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("dave", testPassword, []string{g.ID})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteConnection(c1.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetGroup(g.ID)
	if len(got.Grants) != 1 || got.Grants[0].Conn != c2.ID {
		t.Errorf("DeleteConnection left grants %+v", got.Grants)
	}
	if _, err := s.GetConnection(c1.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetConnection after delete: %v", err)
	}
	if members := s.GroupMembers(g.ID); len(members) != 1 || members[0].ID != u.ID {
		t.Errorf("GroupMembers = %+v", members)
	}

	if err := s.DeleteGroup(g.ID); err != nil {
		t.Fatal(err)
	}
	gu, _ := s.GetUser(u.ID)
	if len(gu.Groups) != 0 || len(gu.Grants) != 0 {
		t.Errorf("DeleteGroup left user groups %v grants %+v", gu.Groups, gu.Grants)
	}
	if err := s.DeleteGroup(g.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteGroup: %v", err)
	}
}

func TestOnlyOneAdmin(t *testing.T) {
	s, _ := openTemp(t)
	if _, err := s.Bootstrap("admin", testPassword); err != nil {
		t.Fatal(err)
	}
	admin := s.ListUsers()[0]
	if err := s.UpdateUser(admin.ID, nil, true); !errors.Is(err, ErrAdminProtected) {
		t.Errorf("disable admin: %v", err)
	}
	if err := s.DeleteUser(admin.ID); !errors.Is(err, ErrAdminProtected) {
		t.Errorf("delete admin: %v", err)
	}
	g, err := s.CreateGroup("Team", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(admin.ID, []string{g.ID}, false); err != nil {
		t.Errorf("edit admin groups: %v", err)
	}
	u, err := s.CreateUser("alice", testPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u.Role != RoleUser {
		t.Errorf("CreateUser role = %q", u.Role)
	}
	if _, err := s.db.Exec(`UPDATE users SET role = 'admin' WHERE id = ?`, u.ID); err == nil {
		t.Error("database accepted a second admin")
	}
	if got, err := s.GetUser(admin.ID); err != nil || got.Role != RoleAdmin || got.Disabled {
		t.Errorf("admin after attempts = %+v, %v", got, err)
	}
}

// openV1 writes a version 1 database holding the given statements' data and returns its path.
func openV1(t *testing.T, data ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v1.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range slices.Concat(migrations[0], data, []string{`PRAGMA user_version = 1`}) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return path
}

func TestMigrateV1(t *testing.T) {
	user := func(id, role string, disabled, created int) string {
		return fmt.Sprintf(`INSERT INTO users (id, username, password_hash, role, disabled, created_at, updated_at)
			VALUES ('%s', '%s', 'x', '%s', %d, %d, %d)`, id, id, role, disabled, created, created)
	}
	session := func(user string) string {
		return fmt.Sprintf(`INSERT INTO sessions VALUES ('%s', '%s', 9000000000000000000, 1)`, user, user)
	}
	tests := []struct {
		name     string
		data     []string
		keep     string
		sessions []string
	}{
		{"oldest enabled admin wins",
			[]string{user("old-off", "admin", 1, 1), user("first", "admin", 0, 2), user("second", "admin", 0, 3),
				user("plain", "user", 0, 0), session("first"), session("second"), session("plain")},
			"first", []string{"first", "plain"}},
		{"no enabled admin: oldest is enabled",
			[]string{user("younger", "admin", 1, 5), user("older", "admin", 1, 4)},
			"older", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := openV1(t, append(tt.data,
				`INSERT INTO connections VALUES ('c1', 'Primary', 'mongodb://localhost', 'production', 'main', 1, 1)`,
				`INSERT INTO access_groups VALUES ('g1', 'Readers', 'read only', 1, 1)`,
				`INSERT INTO group_grants VALUES ('g1', 0, 'c1', '*', '', 'read')`)...)
			s, err := Open(path)
			if err != nil {
				t.Fatalf("Open v1: %v", err)
			}
			defer s.Close()
			for _, u := range s.ListUsers() {
				if (u.Role == RoleAdmin) != (u.ID == tt.keep) || u.ID == tt.keep && u.Disabled {
					t.Errorf("user %s: role %s disabled %v", u.ID, u.Role, u.Disabled)
				}
			}
			sessions, err := queryAll(s.db, scanString, `SELECT user_id FROM sessions ORDER BY user_id`)
			if err != nil || !slices.Equal(sessions, tt.sessions) {
				t.Errorf("sessions = %v (%v), want %v", sessions, err, tt.sessions)
			}
			if c, err := s.GetConnection("c1"); err != nil || c.URI != "mongodb://localhost" {
				t.Errorf("connection = %+v, %v", c, err)
			}
			if g, err := s.GetGroup("g1"); err != nil || g.Name != "Readers" || len(g.Grants) != 1 {
				t.Errorf("group = %+v, %v", g, err)
			}
			// The dropped NOT NULL columns must not block new rows.
			mustConn(t, s, "After")
			if err := s.AppendAudit(AuditEntry{Action: "auth.login", OK: true}); err != nil {
				t.Errorf("AppendAudit after migration: %v", err)
			}
		})
	}
}

func TestEmptyGrantMeansEverything(t *testing.T) {
	s, _ := openTemp(t)
	g, err := s.CreateGroup("All", []Grant{{}, {Conn: "*", DB: "*", Collection: "*", Role: DBRoleAll}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("alice", testPassword, []string{g.ID})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Grant{{Conn: "*", DB: "*", Role: DBRoleAll}}; !slices.Equal(u.Grants, want) {
		t.Fatalf("grants = %+v, want %+v", u.Grants, want)
	}
	for _, a := range AllActions() {
		if !u.Can(a, "any", "db", "coll") || !u.Can(a, "any", "db", "") {
			t.Errorf("all grant denies %s", a)
		}
	}
}

func TestAudit(t *testing.T) {
	s, _ := openTemp(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	long := strings.Repeat("é", maxAuditDoc) // 2 bytes a rune
	for i, e := range []AuditEntry{
		{UserID: "u1", Username: "alice", Action: "auth.login", OK: true},
		{UserID: "u1", Username: "alice", Action: "document.update", ConnID: "c1", DB: "shop", Summary: "100% done", OK: true,
			Before: "a" + long, After: long, Error: "x" + long, IP: strings.Repeat("1", 200)},
		{UserID: "u2", Username: "bob", Action: "document.update", Collection: "a_b", Summary: `back\slash`},
		{UserID: "u1", Username: "alice", Action: "document.update", Collection: "axb", Summary: "1000", OK: true},
	} {
		e.At = t0.Add(time.Duration(i) * time.Hour)
		if err := s.AppendAudit(e); err != nil {
			t.Fatal(err)
		}
	}

	ids := func(f AuditFilter) []int64 {
		t.Helper()
		entries, total, err := s.ListAudit(f)
		if err != nil {
			t.Fatalf("ListAudit(%+v): %v", f, err)
		}
		if f.PerPage == 0 && total != len(entries) {
			t.Errorf("ListAudit(%+v) total = %d for %d entries", f, total, len(entries))
		}
		out := []int64{}
		for _, e := range entries {
			if e.Before != "" || e.After != "" {
				t.Errorf("list entry %d carries documents", e.ID)
			}
			out = append(out, e.ID)
		}
		return out
	}
	for _, tt := range []struct {
		name string
		f    AuditFilter
		want []int64
	}{
		{"all newest first", AuditFilter{}, []int64{4, 3, 2, 1}},
		{"user and action", AuditFilter{UserID: "u1", Action: "document.update"}, []int64{4, 2}},
		{"conn", AuditFilter{ConnID: "c1"}, []int64{2}},
		{"failed", AuditFilter{FailedOnly: true}, []int64{3}},
		{"from inclusive, to exclusive", AuditFilter{From: t0.Add(time.Hour), To: t0.Add(3 * time.Hour)}, []int64{3, 2}},
		{"case-insensitive", AuditFilter{Query: "SHOP"}, []int64{2}},
		{"percent is literal", AuditFilter{Query: "0%"}, []int64{2}},
		{"underscore is literal", AuditFilter{Query: "a_b"}, []int64{3}},
		{"backslash is literal", AuditFilter{Query: `k\s`}, []int64{3}},
		{"second page", AuditFilter{Page: 2, PerPage: 3}, []int64{1}},
		{"past the end", AuditFilter{Page: 1 << 62, PerPage: 3}, []int64{}},
	} {
		if got := ids(tt.f); !slices.Equal(got, tt.want) {
			t.Errorf("%s: ids = %v, want %v", tt.name, got, tt.want)
		}
	}

	e, err := s.GetAudit(2)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		name, got string
		max       int
	}{{"Before", e.Before, maxAuditDoc}, {"After", e.After, maxAuditDoc}, {"Error", e.Error, maxAuditText}, {"IP", e.IP, maxAuditName}} {
		if len(f.got) > f.max || len(f.got) < f.max-1 || !utf8.ValidString(f.got) {
			t.Errorf("%s: %d bytes (max %d), valid UTF-8 %v", f.name, len(f.got), f.max, utf8.ValidString(f.got))
		}
	}
	if _, err := s.GetAudit(99); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetAudit(99): %v", err)
	}

	for _, stmt := range []string{`UPDATE audit_log SET username = 'eve'`, `DELETE FROM audit_log`} {
		if _, err := s.db.Exec(stmt); err == nil {
			t.Errorf("%q was allowed on the append-only log", stmt)
		}
	}

	if actions, err := s.AuditActions(); err != nil || !slices.Equal(actions, []string{"auth.login", "document.update"}) {
		t.Errorf("AuditActions = %v, %v", actions, err)
	}
	a, err := s.UserActivity("u1")
	if err != nil {
		t.Fatal(err)
	}
	if a.Total != 3 || a.Failed != 0 || !a.FirstAt.Equal(t0) || !a.LastAt.Equal(t0.Add(3*time.Hour)) ||
		!slices.Equal(a.ByAction, []ActionCount{{"document.update", 2}, {"auth.login", 1}}) {
		t.Errorf("UserActivity(u1) = %+v", a)
	}
	if a, err := s.UserActivity("u2"); err != nil || a.Total != 1 || a.Failed != 1 {
		t.Errorf("UserActivity(u2) = %+v, %v", a, err)
	}
	if a, err := s.UserActivity("nobody"); err != nil || a.Total != 0 || a.FirstAt != nil || a.LastAt != nil {
		t.Errorf("UserActivity(nobody) = %+v, %v", a, err)
	}
}

func TestSavedQueries(t *testing.T) {
	s, _ := openTemp(t)
	c := mustConn(t, s, "Primary")
	alice, err := s.CreateUser("alice", testPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.CreateUser("bob", testPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := SavedQuery{UserID: alice.ID, ConnID: c.ID, DB: "app", Collection: "users", Kind: SavedFind}
	history := func(payload string) {
		t.Helper()
		h := q
		h.Payload = payload
		if err := s.AddHistory(h); err != nil {
			t.Fatal(err)
		}
	}
	list := func(userID string) (fav, hist []SavedQuery) {
		t.Helper()
		fav, hist, err := s.ListSaved(userID, c.ID, "app", "users", SavedFind)
		if err != nil {
			t.Fatal(err)
		}
		return fav, hist
	}

	for i := range maxHistory + 5 {
		history(fmt.Sprint(i))
	}
	history("10") // already present: moves to the top
	_, hist := list(alice.ID)
	if len(hist) != maxHistory || hist[0].Payload != "10" || hist[1].Payload != "24" || hist[len(hist)-1].Payload != "5" {
		t.Fatalf("history = %d entries, %+v", len(hist), hist)
	}

	q.Name, q.Payload = "zed", "1"
	first, err := s.SaveFavorite(q)
	if err != nil {
		t.Fatal(err)
	}
	q.Payload = "2"
	second, err := s.SaveFavorite(q)
	if err != nil {
		t.Fatal(err)
	}
	q.Name = "Alpha"
	if _, err := s.SaveFavorite(q); err != nil {
		t.Fatal(err)
	}
	fav, hist := list(alice.ID)
	if second.ID != first.ID || len(fav) != 2 || fav[0].Name != "Alpha" || fav[1].Payload != "2" || len(hist) != maxHistory {
		t.Errorf("favorites = %+v (%d history)", fav, len(hist))
	}

	if fav, hist := list(bob.ID); len(fav)+len(hist) != 0 {
		t.Errorf("bob sees alice's queries: %v %v", fav, hist)
	}
	if _, err := s.GetSaved(bob.ID, first.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetSaved by another user: %v", err)
	}
	if err := s.DeleteSaved(bob.ID, first.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteSaved by another user: %v", err)
	}
	if got, err := s.GetSaved(alice.ID, first.ID); err != nil || got.Payload != "2" {
		t.Errorf("GetSaved by owner = %+v, %v", got, err)
	}
	if err := s.DeleteSaved(alice.ID, first.ID); err != nil {
		t.Errorf("DeleteSaved by owner: %v", err)
	}

	q.Name = "  "
	if _, err := s.SaveFavorite(q); !errors.Is(err, ErrInvalidName) {
		t.Errorf("blank favorite name: %v", err)
	}

	if err := s.DeleteConnection(c.ID); err != nil {
		t.Fatal(err)
	}
	if fav, hist := list(alice.ID); len(fav)+len(hist) != 0 {
		t.Errorf("saved queries survived their connection: %v %v", fav, hist)
	}
}

func TestSavedQueriesPerUserCap(t *testing.T) {
	s, _ := openTemp(t)
	c := mustConn(t, s, "Primary")
	u, err := s.CreateUser("alice", testPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := SavedQuery{UserID: u.ID, ConnID: c.ID, DB: "app", Kind: SavedFind, Payload: "{}"}
	// One history entry and one favorite in each of many collections, up to the per-user totals.
	if err := s.inTx(func(tx *sql.Tx) error {
		for i := range maxUserHistory {
			q.Collection, q.Name = fmt.Sprint(i), ""
			if err := insertSaved(tx, newID(), q, int64(i+1)); err != nil {
				return err
			}
			q.Name = "f"
			if err := insertSaved(tx, newID(), q, int64(i+1)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	q.Collection, q.Name = "new", ""
	if err := s.AddHistory(q); err != nil {
		t.Fatal(err)
	}
	var history, oldest int
	if err := s.db.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE collection = '0')
		FROM saved_queries WHERE user_id = ? AND name = ''`, u.ID).Scan(&history, &oldest); err != nil {
		t.Fatal(err)
	}
	if history != maxUserHistory || oldest != 0 {
		t.Errorf("history = %d rows, oldest kept %d; want %d rows without the oldest", history, oldest, maxUserHistory)
	}

	q.Name = "g"
	if _, err := s.SaveFavorite(q); !errors.Is(err, ErrTooManyFavorites) {
		t.Errorf("favorite over the total: %v", err)
	}
	q.Collection, q.Name = "0", "f"
	if _, err := s.SaveFavorite(q); err != nil {
		t.Errorf("overwriting a favorite at the total: %v", err)
	}
	q.Collection = strings.Repeat("c", maxCollName+1)
	if err := s.AddHistory(q); !errors.Is(err, ErrPayloadTooLarge) {
		t.Errorf("over-long collection name: %v", err)
	}
}

func TestSessions(t *testing.T) {
	s, _ := openTemp(t)
	u, err := s.CreateUser("erin", testPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(password string) *User {
		t.Helper()
		v, err := s.Authenticate("erin", password)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	signIn := func(password string) string {
		t.Helper()
		tok, err := s.CreateSession(verify(password), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	tok := signIn(testPassword)
	if got, err := s.SessionUser(tok); err != nil || got.ID != u.ID {
		t.Fatalf("SessionUser = %+v, %v", got, err)
	}
	var raw, hashed int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, tok).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, hashToken(tok)).Scan(&hashed); err != nil {
		t.Fatal(err)
	}
	if raw != 0 || hashed != 1 {
		t.Errorf("sessions stored raw=%d hashed=%d, want only the hash", raw, hashed)
	}

	expired, err := s.CreateSession(verify(testPassword), -time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(expired); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session: %v", err)
	}
	if _, err := s.SessionUser("unknown"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown session: %v", err)
	}

	stale := verify(testPassword) // a login or password change in flight during the reset
	if err := s.SetPassword(u.ID, "another-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived SetPassword: %v", err)
	}
	if _, err := s.CreateSession(stale, time.Hour); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("session from a replaced password: %v", err)
	}
	if _, err := s.ChangePassword(stale, "attacker-secret", time.Hour); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("password change from a replaced password: %v", err)
	}
	if _, err := s.Authenticate("erin", testPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("old password still works: %v", err)
	}

	old := signIn("another-secret")
	tok, err = s.ChangePassword(verify("another-secret"), "third-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(old); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived ChangePassword: %v", err)
	}
	if got, err := s.SessionUser(tok); err != nil || got.ID != u.ID {
		t.Errorf("session from ChangePassword = %+v, %v", got, err)
	}

	stale = verify("third-secret")
	if err := s.UpdateUser(u.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived disable: %v", err)
	}
	if _, err := s.Authenticate("erin", "third-secret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("disabled user authenticated: %v", err)
	}
	if _, err := s.CreateSession(stale, time.Hour); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("session for a user disabled meanwhile: %v", err)
	}
	if _, err := s.ChangePassword(stale, "attacker-secret", time.Hour); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("password change by a user disabled meanwhile: %v", err)
	}

	if err := s.UpdateUser(u.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	tok = signIn("third-secret")
	if err := s.DeleteSession(tok); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived DeleteSession: %v", err)
	}
}

func TestValidation(t *testing.T) {
	s, _ := openTemp(t)
	if _, err := s.CreateUser("frank", testPassword, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("frank", testPassword, nil); !errors.Is(err, ErrUsernameTaken) {
		t.Errorf("duplicate username: %v", err)
	}
	if _, err := s.CreateUser("a b", testPassword, nil); !errors.Is(err, ErrInvalidUsername) {
		t.Errorf("invalid username: %v", err)
	}
	if _, err := s.CreateUser("short", "1234567", nil); !errors.Is(err, ErrWeakPassword) {
		t.Errorf("short password: %v", err)
	}
	if _, err := s.CreateUser("long", strings.Repeat("x", 73), nil); !errors.Is(err, ErrWeakPassword) {
		t.Errorf("73-byte password: %v", err)
	}

	c := mustConn(t, s, "Primary")
	if _, err := s.CreateConnection("primary", "mongodb://localhost"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("case-insensitive duplicate connection name: %v", err)
	}
	if _, err := s.CreateConnection("  ", "mongodb://localhost"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("blank connection name: %v", err)
	}
	if _, err := s.CreateGroup("Ops", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateGroup("OPS", nil); !errors.Is(err, ErrNameTaken) {
		t.Errorf("case-insensitive duplicate group name: %v", err)
	}
	if _, err := s.CreateGroup(strings.Repeat("g", 65), nil); !errors.Is(err, ErrInvalidName) {
		t.Errorf("65-character group name: %v", err)
	}

	for _, uri := range []string{
		"", "localhost:27017", "http://localhost", "mongodb://", "mongodb:///db", "mongodb://h1,,h2",
		"mongodb+srv://cluster.example.com:27017", "mongodb://us er@localhost", "mongodb://u:%zz@localhost",
		"mongodb://user:pa/ss@localhost", "mongodb://user:pa?ss@localhost", "mongodb+srv://user:pa/ss@cluster.example.com",
		"mongodb://user:p@ss/word@localhost", "mongodb://localhost/?appName=a@b", "mongodb://u:p@localhost/db@x",
	} {
		if _, err := s.CreateConnection("Bad", uri); !errors.Is(err, ErrInvalidURI) {
			t.Errorf("CreateConnection(uri %q) err = %v, want ErrInvalidURI", uri, err)
		}
	}
	for _, uri := range []string{
		"mongodb://localhost", "mongodb://h1:27017,h2,h3:27019/app?replicaSet=rs0",
		"mongodb+srv://cluster0.example.com/?retryWrites=true", "mongodb://[::1]:27017",
		"mongodb://user:p%2Fs%3Fs@localhost/?appName=a%40b",
	} {
		if _, err := checkURI(uri); err != nil {
			t.Errorf("checkURI(%q) = %v, want ok", uri, err)
		}
	}

	if err := s.UpdateConnection(c.ID, "Renamed", ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetConnection(c.ID)
	if got.URI != c.URI || got.Name != "Renamed" {
		t.Errorf("UpdateConnection with empty uri: %+v", got)
	}
	if err := s.UpdateConnection(c.ID, "Renamed", "nope"); !errors.Is(err, ErrInvalidURI) {
		t.Errorf("UpdateConnection invalid uri: %v", err)
	}
	if err := s.UpdateConnection(c.ID, "Renamed", " mongodb://db.internal "); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetConnection(c.ID); got.URI != "mongodb://db.internal" {
		t.Errorf("UpdateConnection did not replace uri: %q", got.URI)
	}
}

func TestRedactedURI(t *testing.T) {
	tests := []struct{ uri, want string }{
		{"mongodb://user:secret@localhost:27017/?authSource=admin", "mongodb://user:****@localhost:27017/?authSource=admin"},
		{"mongodb+srv://user:p%40ss@cluster0.example.com/app", "mongodb+srv://user:****@cluster0.example.com/app"},
		{"mongodb://user@h1,h2/?replicaSet=rs0", "mongodb://user@h1,h2/?replicaSet=rs0"},
		{"mongodb://localhost", "mongodb://localhost"},
		{"mongodb://u@h/db?tls=true&tlsCertificateKeyFilePassword=secret&proxyPassword=secret",
			"mongodb://u@h/db?tls=true&tlsCertificateKeyFilePassword=****&proxyPassword=****"},
		{"mongodb://h/?authMechanism=MONGODB-AWS&authMechanism%50roperties=AWS_SESSION_TOKEN:secret",
			"mongodb://h/?authMechanism=MONGODB-AWS&authMechanism%50roperties=****"},
		// Stored before such URIs were refused.
		{"mongodb://user:secret/x@localhost/app", "mongodb://****"},
		{"mongodb://user:pa?secret@localhost", "mongodb://****"},
		{"mongodb+srv://user:p@secret/x@cluster0.example.com", "mongodb+srv://****"},
		{"garbage", ""},
	}
	for _, tt := range tests {
		got := Connection{URI: tt.uri}.RedactedURI()
		if got != tt.want {
			t.Errorf("RedactedURI(%q) = %q, want %q", tt.uri, got, tt.want)
		}
		if strings.Contains(got, "secret") || strings.Contains(got, "p%40ss") {
			t.Errorf("RedactedURI(%q) leaks the password: %q", tt.uri, got)
		}
	}
}

func TestListsSorted(t *testing.T) {
	s, _ := openTemp(t)
	for _, n := range []string{"zeta", "Alpha", "mid"} {
		mustConn(t, s, n)
		if _, err := s.CreateGroup(n, nil); err != nil {
			t.Fatal(err)
		}
	}
	var conns, groups []string
	for _, c := range s.ListConnections() {
		conns = append(conns, c.Name)
	}
	for _, g := range s.ListGroups() {
		groups = append(groups, g.Name)
	}
	want := []string{"Alpha", "mid", "zeta"}
	if !slices.Equal(conns, want) || !slices.Equal(groups, want) {
		t.Errorf("connections %v, groups %v, want %v", conns, groups, want)
	}
}
