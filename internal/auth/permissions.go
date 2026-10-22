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

func validRole(r Role) bool { return r == RoleAdmin || r == RoleUser }

// DBRole is a MongoDB built-in database role name.
type DBRole string

const (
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
	ErrLastAdmin          = errors.New("At least one enabled admin account must remain")
	ErrWeakPassword       = errors.New("Password must be at least 8 characters (and at most 72 bytes)")
	ErrInvalidUsername    = errors.New("Username must be 3–64 characters: letters, digits, dot, underscore or hyphen")
	// ErrInvalidGrant and ErrInvalidRole are wrapped with a detail; err.Error() is user-facing.
	ErrInvalidGrant = errors.New("Invalid permission")
	ErrInvalidRole  = errors.New("Invalid account role")
	ErrNameTaken    = errors.New("That name is already in use")
	ErrInvalidName  = errors.New("Name must be 1–64 characters")
	// ErrInvalidURI is wrapped with a detail; err.Error() is user-facing.
	ErrInvalidURI = errors.New("Invalid connection string")
)

var (
	actionsRead = []Action{ActFind, ActListCollections, ActCollStats, ActDBStats, ActListIndexes}
	actionsDDL  = []Action{ActCreateCollection, ActDropCollection, ActRenameCollection, ActCreateIndex, ActDropIndex}

	roleActions = map[DBRole][]Action{
		DBRoleRead: actionsRead,
		DBRoleReadWrite: slices.Concat(actionsRead,
			[]Action{ActInsert, ActUpdate, ActRemove}, actionsDDL),
		DBRoleDBAdmin: slices.Concat(
			[]Action{ActListCollections, ActCollStats, ActDBStats, ActListIndexes}, actionsDDL, []Action{ActCollMod}),
		DBRoleDBOwner: slices.Concat(actionsRead,
			[]Action{ActInsert, ActUpdate, ActRemove}, actionsDDL, []Action{ActCollMod, ActDropDatabase}),
	}

	roleInfos = []RoleInfo{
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

// Grant gives a DBRole on a database ("*" = every database) or a single collection of it ("" = whole database)
// of one connection ("*" = every connection).
type Grant struct {
	Conn       string `json:"conn"`
	DB         string `json:"db"`
	Collection string `json:"collection,omitempty"`
	Role       DBRole `json:"role"`
}

// covers reports whether g applies to db on conn, ignoring its collection scope.
func (g Grant) covers(conn, db string) bool {
	return g.Role.Valid() && (g.Conn == conn || g.Conn == "*") && (g.DB == db || g.DB == "*")
}

// User is an application account.
type User struct {
	ID           string     `json:"id"`
	Username     string     `json:"username"`
	PasswordHash string     `json:"passwordHash"`
	Role         Role       `json:"role"`
	Groups       []string   `json:"groups"`
	Disabled     bool       `json:"disabled"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	LastLoginAt  *time.Time `json:"lastLoginAt,omitempty"`
	// Grants are the effective grants (union of the user's groups), filled in by the Store and never persisted.
	Grants []Grant `json:"-"`
}

func (u *User) IsAdmin() bool { return u != nil && u.Role == RoleAdmin }

// Can reports whether u may perform a on db/coll of connection conn. coll == "" denotes a
// database-level action, which only whole-database grants satisfy.
func (u *User) Can(a Action, conn, db, coll string) bool {
	return u.IsAdmin() || u != nil && slices.ContainsFunc(u.Grants, func(g Grant) bool {
		return g.covers(conn, db) && (g.Collection == "" || g.Collection == coll) && slices.Contains(roleActions[g.Role], a)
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
		return g.covers(conn, db) && (g.Collection == "" || g.Collection == coll)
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

// DBRoles lists the built-in roles ordered read, readWrite, dbAdmin, dbOwner.
func DBRoles() []RoleInfo {
	out := slices.Clone(roleInfos)
	for i := range out {
		out[i].Actions = out[i].Role.Actions()
	}
	return out
}

// AllActions lists every action in a stable order.
func AllActions() []Action { return slices.Clone(allActions) }

// ValidateGrant checks a (normalized) grant; errors wrap ErrInvalidGrant and are user-facing.
func ValidateGrant(g Grant) error {
	switch {
	case g.Conn == "":
		return fmt.Errorf("%w: connection is required (use * for all connections)", ErrInvalidGrant)
	case g.DB == "":
		return fmt.Errorf("%w: database name is required (use * for all databases)", ErrInvalidGrant)
	case g.DB != "*" && (len(g.DB) > 64 || strings.ContainsAny(g.DB, "/\\. \"$\x00")):
		return fmt.Errorf("%w: %q is not a valid database name", ErrInvalidGrant, g.DB)
	case g.Collection == "*":
		return fmt.Errorf("%w: leave the collection empty to cover the whole database", ErrInvalidGrant)
	case strings.ContainsRune(g.Collection, 0):
		return fmt.Errorf("%w: %q is not a valid collection name", ErrInvalidGrant, g.Collection)
	case !g.Role.Valid():
		return fmt.Errorf("%w: unknown role %q", ErrInvalidGrant, g.Role)
	}
	return nil
}

// normalizeGrants trims names, turns nil into an empty slice, validates every grant and drops duplicates.
func normalizeGrants(grants []Grant) ([]Grant, error) {
	out := make([]Grant, 0, len(grants))
	for _, g := range grants {
		g.Conn = strings.TrimSpace(g.Conn)
		g.DB = strings.TrimSpace(g.DB)
		g.Collection = strings.TrimSpace(g.Collection)
		if err := ValidateGrant(g); err != nil {
			return nil, err
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out, nil
}
