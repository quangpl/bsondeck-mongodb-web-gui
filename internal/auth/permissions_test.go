package auth

import (
	"errors"
	"testing"
)

func TestCan(t *testing.T) {
	user := func(gs ...Grant) *User { return &User{Role: RoleUser, Grants: gs} }
	g := func(db, coll string, r DBRole) Grant { return Grant{Conn: "c1", DB: db, Collection: coll, Role: r} }
	tests := []struct {
		name           string
		u              *User
		a              Action
		conn, db, coll string
		want           bool
	}{
		{"nil user", nil, ActFind, "c1", "app", "c", false},
		{"admin bypass without grants", &User{Role: RoleAdmin}, ActDropDatabase, "c1", "app", "", true},
		{"no grants", user(), ActFind, "c1", "app", "c", false},
		{"read can find", user(g("app", "", DBRoleRead)), ActFind, "c1", "app", "c", true},
		{"read cannot insert", user(g("app", "", DBRoleRead)), ActInsert, "c1", "app", "c", false},
		{"wrong conn denied", user(g("app", "", DBRoleDBOwner)), ActFind, "c2", "app", "c", false},
		{"star conn grant", user(Grant{Conn: "*", DB: "app", Role: DBRoleRead}), ActFind, "c2", "app", "c", true},
		{"star conn still checks db", user(Grant{Conn: "*", DB: "app", Role: DBRoleRead}), ActFind, "c2", "other", "c", false},
		{"wrong db denied", user(g("app", "", DBRoleDBOwner)), ActFind, "c1", "other", "c", false},
		{"star db grant", user(g("*", "", DBRoleReadWrite)), ActUpdate, "c1", "anything", "c", true},
		{"star db grant other conn", user(g("*", "", DBRoleReadWrite)), ActUpdate, "c2", "anything", "c", false},
		{"star db skips admin", user(g("*", "", DBRoleDBOwner)), ActFind, "c1", "admin", "c", false},
		{"star db skips local", user(g("*", "", DBRoleDBOwner)), ActFind, "c1", "local", "oplog.rs", false},
		{"star db skips config actions", user(g("*", "", DBRoleDBOwner)), ActDropDatabase, "c1", "config", "", false},
		{"explicit admin grant", user(g("admin", "", DBRoleRead)), ActFind, "c1", "admin", "c", true},
		{"db grant skips system collections", user(g("admin", "", DBRoleRead)), ActFind, "c1", "admin", "system.users", false},
		{"star db skips system collections", user(g("*", "", DBRoleRead)), ActFind, "c1", "app", "system.js", false},
		{"collection grant names a system collection", user(g("admin", "system.users", DBRoleRead)), ActFind, "c1", "admin", "system.users", true},
		{"collection grant matches its collection", user(g("app", "c", DBRoleReadWrite)), ActInsert, "c1", "app", "c", true},
		{"collection grant other collection", user(g("app", "c", DBRoleReadWrite)), ActInsert, "c1", "app", "d", false},
		{"collection grant cannot do db-level action", user(g("app", "c", DBRoleDBOwner)), ActCreateCollection, "c1", "app", "", false},
		{"whole-db grant can do db-level action", user(g("app", "", DBRoleReadWrite)), ActCreateCollection, "c1", "app", "", true},
		{"dbAdmin cannot find", user(g("app", "", DBRoleDBAdmin)), ActFind, "c1", "app", "c", false},
		{"dbAdmin cannot remove", user(g("app", "", DBRoleDBAdmin)), ActRemove, "c1", "app", "c", false},
		{"dbAdmin can collMod", user(g("app", "", DBRoleDBAdmin)), ActCollMod, "c1", "app", "c", true},
		{"dbAdmin cannot dropDatabase", user(g("app", "", DBRoleDBAdmin)), ActDropDatabase, "c1", "app", "", false},
		{"dbOwner can dropDatabase", user(g("app", "", DBRoleDBOwner)), ActDropDatabase, "c1", "app", "", true},
		{"dbOwner can find", user(g("app", "", DBRoleDBOwner)), ActFind, "c1", "app", "c", true},
		{"readWrite cannot collMod", user(g("app", "", DBRoleReadWrite)), ActCollMod, "c1", "app", "c", false},
		{"readWrite cannot dropDatabase", user(g("app", "", DBRoleReadWrite)), ActDropDatabase, "c1", "app", "", false},
		{"unknown role grants nothing", user(g("app", "", "root")), ActFind, "c1", "app", "c", false},
		{"grants combine", user(g("app", "", DBRoleRead), g("app", "c", DBRoleReadWrite)), ActRemove, "c1", "app", "c", true},
	}
	for _, tt := range tests {
		if got := tt.u.Can(tt.a, tt.conn, tt.db, tt.coll); got != tt.want {
			t.Errorf("%s: Can(%s, %q, %q, %q) = %v, want %v", tt.name, tt.a, tt.conn, tt.db, tt.coll, got, tt.want)
		}
	}
}

func TestVisibility(t *testing.T) {
	collOnly := &User{Role: RoleUser, Grants: []Grant{{Conn: "c1", DB: "app", Collection: "c", Role: DBRoleRead}}}
	star := &User{Role: RoleUser, Grants: []Grant{{Conn: "c1", DB: "*", Role: DBRoleRead}}}
	everywhere := &User{Role: RoleUser, Grants: []Grant{{Conn: "*", DB: "*", Role: DBRoleRead}}}
	badRole := &User{Role: RoleUser, Grants: []Grant{{Conn: "c1", DB: "app", Role: "root"}}}
	admin := &User{Role: RoleAdmin}
	tests := []struct {
		name                       string
		u                          *User
		conn, db, coll             string
		wantConn, wantDB, wantColl bool
	}{
		{"admin", admin, "any", "x", "y", true, true, true},
		{"collection grant sees conn and db", collOnly, "c1", "app", "c", true, true, true},
		{"collection grant hides sibling", collOnly, "c1", "app", "d", true, true, false},
		{"collection grant hides other db", collOnly, "c1", "other", "c", true, false, false},
		{"collection grant hides other conn", collOnly, "c2", "app", "c", false, false, false},
		{"star db sees all of its conn", star, "c1", "x", "y", true, true, true},
		{"star db hides admin", star, "c1", "admin", "system.users", true, false, false},
		{"star db hides system collections", star, "c1", "x", "system.profile", true, true, false},
		{"star db hides other conn", star, "c2", "x", "y", false, false, false},
		{"star conn sees everything", everywhere, "c9", "x", "y", true, true, true},
		{"unknown role sees nothing", badRole, "c1", "app", "c", false, false, false},
		{"nil user", nil, "c1", "app", "c", false, false, false},
	}
	for _, tt := range tests {
		if got := tt.u.CanSeeConn(tt.conn); got != tt.wantConn {
			t.Errorf("%s: CanSeeConn(%q) = %v, want %v", tt.name, tt.conn, got, tt.wantConn)
		}
		if got := tt.u.CanSeeDB(tt.conn, tt.db); got != tt.wantDB {
			t.Errorf("%s: CanSeeDB(%q, %q) = %v, want %v", tt.name, tt.conn, tt.db, got, tt.wantDB)
		}
		if got := tt.u.CanSeeCollection(tt.conn, tt.db, tt.coll); got != tt.wantColl {
			t.Errorf("%s: CanSeeCollection(%q, %q, %q) = %v, want %v", tt.name, tt.conn, tt.db, tt.coll, got, tt.wantColl)
		}
	}
}

func TestValidateGrant(t *testing.T) {
	tests := []struct {
		name string
		g    Grant
		ok   bool
	}{
		{"whole db", Grant{Conn: "c1", DB: "app", Role: DBRoleRead}, true},
		{"collection", Grant{Conn: "c1", DB: "app", Collection: "users", Role: DBRoleReadWrite}, true},
		{"star db", Grant{Conn: "c1", DB: "*", Role: DBRoleDBOwner}, true},
		{"star conn", Grant{Conn: "*", DB: "*", Role: DBRoleRead}, true},
		{"empty conn", Grant{DB: "app", Role: DBRoleRead}, true},
		{"empty db", Grant{Conn: "c1", Role: DBRoleRead}, true},
		{"star collection", Grant{Conn: "c1", DB: "app", Collection: "*", Role: DBRoleRead}, true},
		{"unknown role", Grant{Conn: "c1", DB: "app", Role: "root"}, false},
		{"empty role", Grant{Conn: "c1", DB: "app"}, true},
		{"all empty", Grant{}, true},
		{"invalid db name", Grant{Conn: "c1", DB: "a.b", Role: DBRoleRead}, false},
	}
	for _, tt := range tests {
		err := ValidateGrant(tt.g)
		if (err == nil) != tt.ok {
			t.Errorf("%s: ValidateGrant(%+v) = %v, want ok=%v", tt.name, tt.g, err, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrInvalidGrant) {
			t.Errorf("%s: error %v does not wrap ErrInvalidGrant", tt.name, err)
		}
	}
}

func TestNormalizeGrantsDedupes(t *testing.T) {
	got, err := normalizeGrants([]Grant{
		{Conn: " c1 ", DB: " app ", Role: DBRoleRead},
		{Conn: "c1", DB: "app", Role: DBRoleRead},
	})
	if err != nil || len(got) != 1 || got[0] != (Grant{Conn: "c1", DB: "app", Role: DBRoleRead}) {
		t.Fatalf("normalizeGrants = %+v, %v", got, err)
	}
}

func TestRoleTables(t *testing.T) {
	roles := DBRoles()
	want := []DBRole{DBRoleAll, DBRoleRead, DBRoleReadWrite, DBRoleDBAdmin, DBRoleDBOwner}
	if len(roles) != len(want) {
		t.Fatalf("DBRoles() has %d roles, want %d", len(roles), len(want))
	}
	all := map[Action]bool{}
	for _, a := range AllActions() {
		all[a] = true
	}
	for i, ri := range roles {
		if ri.Role != want[i] || ri.Label == "" || ri.Description == "" || len(ri.Actions) == 0 {
			t.Errorf("DBRoles()[%d] = %+v", i, ri)
		}
		for _, a := range ri.Actions {
			if !all[a] {
				t.Errorf("role %s action %s missing from AllActions", ri.Role, a)
			}
		}
	}
	if DBRole("root").Valid() || DBRole("root").Actions() != nil {
		t.Error("unknown role must be invalid with no actions")
	}
}
