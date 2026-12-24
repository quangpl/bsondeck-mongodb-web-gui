package auth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Role is the application account role.
type Role string

const (
	RoleAdmin Role = "admin"
	RoleUser  Role = "user"
)

// DBRole is a MongoDB built-in database role name, or DBRoleAll.
type DBRole string

const (
	// DBRoleAll is every action in allActions.
	DBRoleAll       DBRole = "*"
	DBRoleRead      DBRole = "read"
	DBRoleReadWrite DBRole = "readWrite"
	DBRoleDBAdmin   DBRole = "dbAdmin"
	DBRoleDBOwner   DBRole = "dbOwner"
)

// Action is a MongoDB privilege action name.
type Action string

const (
	ActFind             Action = "find"
	ActInsert           Action = "insert"
	ActUpdate           Action = "update"
	ActRemove           Action = "remove"
	ActListCollections  Action = "listCollections"
	ActCollStats        Action = "collStats"
	ActDBStats          Action = "dbStats"
	ActListIndexes      Action = "listIndexes"
	ActCreateCollection Action = "createCollection"
	ActDropCollection   Action = "dropCollection"
	ActRenameCollection Action = "renameCollectionSameDB"
	ActCreateIndex      Action = "createIndex"
	ActDropIndex        Action = "dropIndex"
	ActCollMod          Action = "collMod"
	ActDropDatabase     Action = "dropDatabase"
)

var (
	ErrNotFound           = errors.New("Not found")
	ErrInvalidCredentials = errors.New("Invalid username or password")
	ErrUsernameTaken      = errors.New("That username is already taken")
	ErrAdminProtected     = errors.New("The administrator account cannot be disabled or deleted")
	ErrWeakPassword       = errors.New("Password must be at least 8 characters (and at most 72 bytes)")
	ErrInvalidUsername    = errors.New("Username must be 3–64 characters: letters, digits, dot, underscore or hyphen")
	// ErrInvalidGrant is wrapped with a detail; err.Error() is user-facing.
	ErrInvalidGrant = errors.New("Invalid permission")
	ErrNameTaken    = errors.New("That name is already in use")
	ErrInvalidName  = errors.New("Name must be 1–64 characters")
	// ErrInvalidURI is wrapped with a detail; err.Error() is user-facing.
	ErrInvalidURI = errors.New("Invalid connection string")
)

var (
	actionsRead = []Action{ActFind, ActListCollections, ActCollStats, ActDBStats, ActListIndexes}
	actionsDDL  = []Action{ActCreateCollection, ActDropCollection, ActRenameCollection, ActCreateIndex, ActDropIndex}

	roleActions = map[DBRole][]Action{
		DBRoleAll:  allActions,
		DBRoleRead: actionsRead,
		DBRoleReadWrite: slices.Concat(actionsRead,
			[]Action{ActInsert, ActUpdate, ActRemove}, actionsDDL),
		DBRoleDBAdmin: slices.Concat(
			[]Action{ActListCollections, ActCollStats, ActDBStats, ActListIndexes}, actionsDDL, []Action{ActCollMod}),
		DBRoleDBOwner: slices.Concat(actionsRead,
			[]Action{ActInsert, ActUpdate, ActRemove}, actionsDDL, []Action{ActCollMod, ActDropDatabase}),
	}

	roleInfos = []RoleInfo{
		{Role: DBRoleAll, Label: "All roles", Description: "Every action, including dropping the database"},
		{Role: DBRoleRead, Label: "Read", Description: "View documents, indexes and stats"},
		{Role: DBRoleReadWrite, Label: "Read & write", Description: "Read, plus insert, update and delete documents and manage collections and indexes"},
		{Role: DBRoleDBAdmin, Label: "Database admin", Description: "Manage collections, indexes and validation rules; cannot read or change documents"},
		{Role: DBRoleDBOwner, Label: "Database owner", Description: "Full control of the database, including dropping it"},
	}

	allActions = []Action{
		ActFind, ActInsert, ActUpdate, ActRemove,
		ActListCollections, ActListIndexes, ActCollStats, ActDBStats,
		ActCreateCollection, ActDropCollection, ActRenameCollection,
		ActCreateIndex, ActDropIndex, ActCollMod, ActDropDatabase,
	}
)

// Grant gives a DBRole on a database ("*" = every database but admin, local and config) or a single collection
// of it ("" = whole database, without system collections) of one connection ("*" = every connection).
type Grant struct {
	Conn       string `json:"conn"`
	DB         string `json:"db"`
	Collection string `json:"collection,omitempty"`
	Role       DBRole `json:"role"`
}

// covers reports whether g applies to db on conn, ignoring its collection scope. "*" leaves out MongoDB's
// own databases (credentials, oplog, cluster metadata): those need a grant that names them.
func (g Grant) covers(conn, db string) bool {
	return g.Role.Valid() && (g.Conn == conn || g.Conn == "*") &&
		(g.DB == db || g.DB == "*" && db != "admin" && db != "local" && db != "config")
}

// coversColl reports whether g's collection scope includes coll ("" = the database itself).
// A system collection is reached only by a grant that names it.
func (g Grant) coversColl(coll string) bool {
	return g.Collection == coll || g.Collection == "" && !strings.HasPrefix(coll, "system.")
}

// User is an application account.
type User struct {
	ID          string     `json:"id"`
	Username    string     `json:"username"`
	Role        Role       `json:"role"`
	Groups      []string   `json:"groups"`
	Disabled    bool       `json:"disabled"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	LastLoginAt *time.Time `json:"lastLoginAt,omitempty"`
	// Grants are the effective grants (union of the user's groups), filled in by the Store and never persisted.
	Grants []Grant `json:"-"`
	// verifiedHash is the password hash Authenticate checked; CreateSession and ChangePassword require it to be current.
	verifiedHash string
}

func (u *User) IsAdmin() bool { return u != nil && u.Role == RoleAdmin }

// Can reports whether u may perform a on db/coll of connection conn. coll == "" denotes a
// database-level action, which only whole-database grants satisfy.
func (u *User) Can(a Action, conn, db, coll string) bool {
	return u.IsAdmin() || u != nil && slices.ContainsFunc(u.Grants, func(g Grant) bool {
		return g.covers(conn, db) && g.coversColl(coll) && slices.Contains(roleActions[g.Role], a)
	})
}

func (u *User) CanSeeConn(conn string) bool {
	return u.IsAdmin() || u != nil && slices.ContainsFunc(u.Grants, func(g Grant) bool {
		return g.Role.Valid() && (g.Conn == conn || g.Conn == "*")
	})
}

func (u *User) CanSeeDB(conn, db string) bool {
	return u.IsAdmin() || u != nil && slices.ContainsFunc(u.Grants, func(g Grant) bool { return g.covers(conn, db) })
}

func (u *User) CanSeeCollection(conn, db, coll string) bool {
	return u.IsAdmin() || u != nil && slices.ContainsFunc(u.Grants, func(g Grant) bool {
		return g.covers(conn, db) && g.coversColl(coll)
	})
}

func (r DBRole) Valid() bool { _, ok := roleActions[r]; return ok }

// Actions returns the actions the role grants (nil for unknown roles).
func (r DBRole) Actions() []Action { return slices.Clone(roleActions[r]) }

// RoleInfo describes a DBRole for the UI.
type RoleInfo struct {
	Role               DBRole
	Label, Description string
	Actions            []Action
}

// DBRoles lists the roles ordered all, read, readWrite, dbAdmin, dbOwner.
func DBRoles() []RoleInfo {
	out := slices.Clone(roleInfos)
	for i := range out {
		out[i].Actions = out[i].Role.Actions()
	}
	return out
}

// AllActions lists every action in a stable order.
func AllActions() []Action { return slices.Clone(allActions) }

// normalizeGrant trims names and spells "all" one way: "*" for the connection, database and role,
// "" for the collection. Empty and "*" both mean all.
func normalizeGrant(g Grant) Grant {
	g.Conn = strings.TrimSpace(g.Conn)
	g.DB = strings.TrimSpace(g.DB)
	g.Collection = strings.TrimSpace(g.Collection)
	if g.Conn == "" {
		g.Conn = "*"
	}
	if g.DB == "" {
		g.DB = "*"
	}
	if g.Role == "" {
		g.Role = DBRoleAll
	}
	if g.Collection == "*" {
		g.Collection = ""
	}
	return g
}

// ValidateGrant checks a grant after normalizing it; errors wrap ErrInvalidGrant and are user-facing.
func ValidateGrant(g Grant) error {
	g = normalizeGrant(g)
	switch {
	case g.DB != "*" && (len(g.DB) > 64 || strings.ContainsAny(g.DB, "/\\. \"$\x00")):
		return fmt.Errorf("%w: %q is not a valid database name", ErrInvalidGrant, g.DB)
	case strings.ContainsRune(g.Collection, 0):
		return fmt.Errorf("%w: %q is not a valid collection name", ErrInvalidGrant, g.Collection)
	case !g.Role.Valid():
		return fmt.Errorf("%w: unknown role %q", ErrInvalidGrant, g.Role)
	}
	return nil
}

// normalizeGrants normalizes and validates every grant, turns nil into an empty slice and drops duplicates.
func normalizeGrants(grants []Grant) ([]Grant, error) {
	out := make([]Grant, 0, len(grants))
	for _, g := range grants {
		g = normalizeGrant(g)
		if err := ValidateGrant(g); err != nil {
			return nil, err
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out, nil
}
