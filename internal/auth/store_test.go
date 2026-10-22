package auth

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
	c, err := s.CreateConnection(name, "mongodb://user:secret@localhost:27017/?authSource=admin", EnvLocal, "")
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
	g, err := s.CreateGroup("Readers", "read only", []Grant{{Conn: c.ID, DB: "app", Role: DBRoleRead}})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	u, err := s.CreateUser("alice", testPassword, RoleUser, []string{g.ID})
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
	if got.ID != u.ID || got.PasswordHash != "" || got.LastLoginAt == nil || !got.Can(ActFind, c.ID, "app", "x") {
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
	g1, err := s.CreateGroup("Readers", "", []Grant{shared})
	if err != nil {
		t.Fatal(err)
	}
	g2, err := s.CreateGroup("Writers", "", []Grant{shared, {Conn: "*", DB: "logs", Collection: "events", Role: DBRoleReadWrite}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("bob", testPassword, RoleUser, []string{g1.ID, g2.ID, g1.ID})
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

	if err := s.UpdateGroup(g1.ID, "Readers", "", []Grant{{Conn: c.ID, DB: "app", Role: DBRoleReadWrite}}); err != nil {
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

	if _, err := s.CreateUser("carol", testPassword, RoleUser, []string{"missing"}); !errors.Is(err, ErrInvalidGrant) {
		t.Errorf("unknown group: err = %v, want ErrInvalidGrant", err)
	}
	if _, err := s.CreateGroup("Bad", "", []Grant{{Conn: "missing", DB: "app", Role: DBRoleRead}}); !errors.Is(err, ErrInvalidGrant) {
		t.Errorf("unknown connection in grant: err = %v, want ErrInvalidGrant", err)
	}
}

func TestDeleteCascades(t *testing.T) {
	s, _ := openTemp(t)
	c1 := mustConn(t, s, "One")
	c2 := mustConn(t, s, "Two")
	g, err := s.CreateGroup("Team", "", []Grant{
		{Conn: c1.ID, DB: "app", Role: DBRoleRead},
		{Conn: c2.ID, DB: "app", Role: DBRoleRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("dave", testPassword, RoleUser, []string{g.ID})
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

func TestLastAdminGuard(t *testing.T) {
	s, _ := openTemp(t)
	if _, err := s.Bootstrap("admin", testPassword); err != nil {
		t.Fatal(err)
	}
	admin := s.ListUsers()[0]
	if err := s.UpdateUser(admin.ID, RoleUser, nil, false); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("demote last admin: %v", err)
	}
	if err := s.UpdateUser(admin.ID, RoleAdmin, nil, true); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("disable last admin: %v", err)
	}
	if err := s.DeleteUser(admin.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("delete last admin: %v", err)
	}
	second, err := s.CreateUser("admin2", testPassword, RoleAdmin, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(admin.ID, RoleUser, nil, false); err != nil {
		t.Errorf("demote with another admin: %v", err)
	}
	if err := s.DeleteUser(second.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("delete the remaining admin: %v", err)
	}
}

func TestLastAdminGuardIsAtomic(t *testing.T) {
	s, _ := openTemp(t)
	a, err := s.CreateUser("admin1", testPassword, RoleAdmin, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateUser("admin2", testPassword, RoleAdmin, nil)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, id := range []string{a.ID, b.ID} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.UpdateUser(id, RoleUser, nil, false)
		}()
	}
	wg.Wait()
	close(errs)
	var ok, guarded int
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrLastAdmin):
			guarded++
		default:
			t.Errorf("UpdateUser: %v", err)
		}
	}
	if ok != 1 || guarded != 1 {
		t.Errorf("concurrent demotions: %d succeeded, %d guarded; want 1 and 1", ok, guarded)
	}
}

func TestSessions(t *testing.T) {
	s, _ := openTemp(t)
	u, err := s.CreateUser("erin", testPassword, RoleUser, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.CreateSession(u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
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

	expired, err := s.CreateSession(u.ID, -time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(expired); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session: %v", err)
	}
	if _, err := s.SessionUser("unknown"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown session: %v", err)
	}

	if err := s.SetPassword(u.ID, "another-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived SetPassword: %v", err)
	}
	if _, err := s.Authenticate("erin", testPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("old password still works: %v", err)
	}

	tok, _ = s.CreateSession(u.ID, time.Hour)
	if err := s.UpdateUser(u.ID, RoleUser, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived disable: %v", err)
	}
	if _, err := s.Authenticate("erin", "another-secret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("disabled user authenticated: %v", err)
	}

	if err := s.UpdateUser(u.ID, RoleUser, nil, false); err != nil {
		t.Fatal(err)
	}
	tok, _ = s.CreateSession(u.ID, time.Hour)
	if err := s.DeleteSession(tok); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived DeleteSession: %v", err)
	}
	if _, err := s.CreateSession("missing", time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("session for unknown user: %v", err)
	}
}

func TestValidation(t *testing.T) {
	s, _ := openTemp(t)
	if _, err := s.CreateUser("frank", testPassword, RoleUser, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("frank", testPassword, RoleUser, nil); !errors.Is(err, ErrUsernameTaken) {
		t.Errorf("duplicate username: %v", err)
	}
	if _, err := s.CreateUser("a b", testPassword, RoleUser, nil); !errors.Is(err, ErrInvalidUsername) {
		t.Errorf("invalid username: %v", err)
	}
	if _, err := s.CreateUser("short", "1234567", RoleUser, nil); !errors.Is(err, ErrWeakPassword) {
		t.Errorf("short password: %v", err)
	}
	if _, err := s.CreateUser("long", strings.Repeat("x", 73), RoleUser, nil); !errors.Is(err, ErrWeakPassword) {
		t.Errorf("73-byte password: %v", err)
	}
	if _, err := s.CreateUser("rooty", testPassword, "root", nil); !errors.Is(err, ErrInvalidRole) {
		t.Errorf("invalid role: %v", err)
	}

	c := mustConn(t, s, "Primary")
	if _, err := s.CreateConnection("primary", "mongodb://localhost", EnvLocal, ""); !errors.Is(err, ErrNameTaken) {
		t.Errorf("case-insensitive duplicate connection name: %v", err)
	}
	if _, err := s.CreateConnection("  ", "mongodb://localhost", EnvLocal, ""); !errors.Is(err, ErrInvalidName) {
		t.Errorf("blank connection name: %v", err)
	}
	if _, err := s.CreateConnection("Env", "mongodb://localhost", "prod", ""); !errors.Is(err, ErrInvalidName) {
		t.Errorf("invalid env: %v", err)
	}
	if _, err := s.CreateGroup("Ops", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateGroup("OPS", "", nil); !errors.Is(err, ErrNameTaken) {
		t.Errorf("case-insensitive duplicate group name: %v", err)
	}
	if _, err := s.CreateGroup(strings.Repeat("g", 65), "", nil); !errors.Is(err, ErrInvalidName) {
		t.Errorf("65-character group name: %v", err)
	}

	for _, uri := range []string{
		"", "localhost:27017", "http://localhost", "mongodb://", "mongodb:///db", "mongodb://h1,,h2",
		"mongodb+srv://cluster.example.com:27017", "mongodb://us er@localhost", "mongodb://u:%zz@localhost",
	} {
		if _, err := s.CreateConnection("Bad", uri, EnvLocal, ""); !errors.Is(err, ErrInvalidURI) {
			t.Errorf("CreateConnection(uri %q) err = %v, want ErrInvalidURI", uri, err)
		}
	}
	for _, uri := range []string{
		"mongodb://localhost", "mongodb://h1:27017,h2,h3:27019/app?replicaSet=rs0",
		"mongodb+srv://cluster0.example.com/?retryWrites=true", "mongodb://[::1]:27017",
	} {
		if _, err := checkURI(uri); err != nil {
			t.Errorf("checkURI(%q) = %v, want ok", uri, err)
		}
	}

	if err := s.UpdateConnection(c.ID, "Renamed", "", EnvProduction, "main cluster"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetConnection(c.ID)
	if got.URI != c.URI || got.Name != "Renamed" || got.Env != EnvProduction || got.Description != "main cluster" {
		t.Errorf("UpdateConnection with empty uri: %+v", got)
	}
	if err := s.UpdateConnection(c.ID, "Renamed", "nope", EnvProduction, ""); !errors.Is(err, ErrInvalidURI) {
		t.Errorf("UpdateConnection invalid uri: %v", err)
	}
	if err := s.UpdateConnection(c.ID, "Renamed", " mongodb://db.internal ", EnvProduction, ""); err != nil {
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
		if _, err := s.CreateGroup(n, "", nil); err != nil {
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
