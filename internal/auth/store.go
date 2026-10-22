package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

var usernameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{3,64}$`)

// Env labels how sensitive a connection is.
type Env string

const (
	EnvProduction  Env = "production"
	EnvStaging     Env = "staging"
	EnvDevelopment Env = "development"
	EnvLocal       Env = "local"
)

// Envs lists every environment, most sensitive first.
func Envs() []Env { return []Env{EnvProduction, EnvStaging, EnvDevelopment, EnvLocal} }

func (e Env) Valid() bool { return slices.Contains(Envs(), e) }

// Group is a named set of grants that users are assigned to.
type Group struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Grants      []Grant   `json:"grants"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Connection is a saved MongoDB connection string.
type Connection struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	URI         string    `json:"uri"`
	Env         Env       `json:"env"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// RedactedURI returns the connection string with the password replaced by "****".
func (c Connection) RedactedURI() string {
	scheme, userinfo, hosts, rest, ok := splitURI(c.URI)
	if !ok {
		return ""
	}
	if user, _, hasPass := strings.Cut(userinfo, ":"); hasPass {
		userinfo = user + ":****"
	}
	if userinfo != "" {
		userinfo += "@"
	}
	return scheme + "://" + userinfo + hosts + rest
}

// Store keeps users, groups, connections and sessions in a local SQLite database.
// Times are stored as UTC unix nanoseconds.
type Store struct {
	db        *sql.DB
	dummyHash []byte
}

// fieldError is a user-facing message that still matches its sentinel with errors.Is.
type fieldError struct {
	sentinel error
	msg      string
}

func (e *fieldError) Error() string { return e.msg }
func (e *fieldError) Unwrap() error { return e.sentinel }

// migrations[i] upgrades the schema from user_version i to i+1.
var migrations = [][]string{{
	`CREATE TABLE users (
		id TEXT PRIMARY KEY,
		username TEXT NOT NULL UNIQUE,
		password_hash TEXT NOT NULL,
		role TEXT NOT NULL,
		disabled INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		last_login_at INTEGER
	)`,
	`CREATE TABLE access_groups (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		description TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE group_grants (
		group_id TEXT NOT NULL REFERENCES access_groups(id) ON DELETE CASCADE,
		position INTEGER NOT NULL,
		conn TEXT NOT NULL,
		db TEXT NOT NULL,
		collection TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL,
		PRIMARY KEY (group_id, position)
	)`,
	`CREATE INDEX group_grants_conn ON group_grants(conn)`,
	`CREATE TABLE user_groups (
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		group_id TEXT NOT NULL REFERENCES access_groups(id) ON DELETE CASCADE,
		PRIMARY KEY (user_id, group_id)
	)`,
	`CREATE INDEX user_groups_group ON user_groups(group_id)`,
	`CREATE TABLE connections (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		uri TEXT NOT NULL,
		env TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE sessions (
		token_hash TEXT PRIMARY KEY,
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL,
		created_at INTEGER NOT NULL
	)`,
	`CREATE INDEX sessions_expires ON sessions(expires_at)`,
	`CREATE INDEX sessions_user ON sessions(user_id)`,
}}

// Open opens (creating if needed) the SQLite database at path and migrates its schema.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	// Create the file ourselves so it is never world-readable, even briefly; SQLite gives -wal/-shm the same mode.
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}
	// _txlock=immediate takes the write lock at BEGIN so check-then-write transactions are atomic across processes too.
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	// Compared against when the user is unknown or disabled so login timing does not reveal which usernames exist.
	h, err := bcrypt.GenerateFromPassword([]byte("mongoview-timing-equalizer"), bcrypt.DefaultCost)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, dummyHash: h}, nil
}

func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for v := version; v < len(migrations); v++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for _, stmt := range migrations[v] {
			if _, err := tx.Exec(stmt); err != nil {
				tx.Rollback()
				return err
			}
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// querier is satisfied by *sql.DB and *sql.Tx. With a single pool connection, code inside a
// transaction must only use the tx, and rows must be closed before the next query.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func (s *Store) inTx(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func queryAll[T any](q querier, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func exists(q querier, query string, args ...any) (bool, error) {
	var one int
	err := q.QueryRow(query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// affected turns "no row changed" into ErrNotFound.
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

// logErr records failures of methods whose contract has no error result.
func logErr(op string, err error) {
	if err != nil {
		slog.Error("auth store: "+op, "err", err)
	}
}

func scanString(r *sql.Rows) (v string, err error) { err = r.Scan(&v); return }

func scanGrant(r *sql.Rows) (g Grant, err error) {
	err = r.Scan(&g.Conn, &g.DB, &g.Collection, &g.Role)
	return
}

func scanUser(r *sql.Rows) (User, error) {
	var u User
	var created, updated int64
	var last sql.NullInt64
	if err := r.Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &created, &updated, &last); err != nil {
		return u, err
	}
	u.CreatedAt, u.UpdatedAt = fromNanos(created), fromNanos(updated)
	if last.Valid {
		t := fromNanos(last.Int64)
		u.LastLoginAt = &t
	}
	return u, nil
}

// queryUsers loads users matching where (without password hashes), with their groups and effective grants.
func queryUsers(q querier, where string, args ...any) ([]User, error) {
	users, err := queryAll(q, scanUser, `SELECT id, username, role, disabled, created_at, updated_at, last_login_at
		FROM users `+where+` ORDER BY username COLLATE NOCASE, username`, args...)
	if err != nil {
		return nil, err
	}
	for i := range users {
		u := &users[i]
		if u.Groups, err = queryAll(q, scanString, `SELECT group_id FROM user_groups WHERE user_id = ? ORDER BY rowid`, u.ID); err != nil {
			return nil, err
		}
		grants, err := queryAll(q, scanGrant, `SELECT gg.conn, gg.db, gg.collection, gg.role FROM group_grants gg
			JOIN user_groups ug ON ug.group_id = gg.group_id WHERE ug.user_id = ? ORDER BY ug.rowid, gg.position`, u.ID)
		if err != nil {
			return nil, err
		}
		u.Grants = make([]Grant, 0, len(grants))
		for _, g := range grants {
			if !slices.Contains(u.Grants, g) {
				u.Grants = append(u.Grants, g)
			}
		}
	}
	return users, nil
}

func getUser(q querier, id string) (*User, error) {
	users, err := queryUsers(q, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, ErrNotFound
	}
	return &users[0], nil
}

// checkGroupIDs trims and dedupes ids and requires every one to exist.
func checkGroupIDs(q querier, ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if slices.Contains(out, id) {
			continue
		}
		ok, err := exists(q, `SELECT 1 FROM access_groups WHERE id = ?`, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: unknown group %q", ErrInvalidGrant, id)
		}
		out = append(out, id)
	}
	return out, nil
}

func setUserGroups(tx *sql.Tx, userID string, groups []string) error {
	if _, err := tx.Exec(`DELETE FROM user_groups WHERE user_id = ?`, userID); err != nil {
		return err
	}
	for _, g := range groups {
		if _, err := tx.Exec(`INSERT INTO user_groups (user_id, group_id) VALUES (?, ?)`, userID, g); err != nil {
			return err
		}
	}
	return nil
}

// otherEnabledAdmin reports whether an enabled admin other than id exists.
func otherEnabledAdmin(q querier, id string) (bool, error) {
	return exists(q, `SELECT 1 FROM users WHERE id <> ? AND role = ? AND disabled = 0`, id, string(RoleAdmin))
}

// Bootstrap creates the first admin account when no users exist yet.
func (s *Store) Bootstrap(username, password string) (bool, error) {
	if s.CountUsers() > 0 {
		return false, nil
	}
	username, hash, err := checkNewUser(username, password, RoleAdmin)
	if err != nil {
		return false, err
	}
	created := false
	err = s.inTx(func(tx *sql.Tx) error {
		if has, err := exists(tx, `SELECT 1 FROM users`); err != nil || has {
			return err
		}
		created = true
		return insertUser(tx, newID(), username, hash, RoleAdmin, nil)
	})
	return created && err == nil, err
}

func (s *Store) CountUsers() int {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	logErr("count users", err)
	return n
}

func (s *Store) Authenticate(username, password string) (*User, error) {
	var id, hash string
	var disabled bool
	err := s.db.QueryRow(`SELECT id, password_hash, disabled FROM users WHERE username = ?`, strings.TrimSpace(username)).
		Scan(&id, &hash, &disabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err != nil || disabled {
		_ = bcrypt.CompareHashAndPassword(s.dummyHash, []byte(password))
		return nil, ErrInvalidCredentials
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return nil, ErrInvalidCredentials
	}
	err = affected(s.db.Exec(`UPDATE users SET last_login_at = ? WHERE id = ? AND disabled = 0`, time.Now().UnixNano(), id))
	if errors.Is(err, ErrNotFound) { // deleted or disabled while the password was being checked
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	return getUser(s.db, id)
}

// ListUsers returns every user sorted by username.
func (s *Store) ListUsers() []User {
	users, err := queryUsers(s.db, "")
	logErr("list users", err)
	return users
}

func (s *Store) GetUser(id string) (*User, error) { return getUser(s.db, id) }

// checkNewUser validates a new account and hashes its password.
func checkNewUser(username, password string, role Role) (string, string, error) {
	username = strings.TrimSpace(username)
	if !usernameRe.MatchString(username) {
		return "", "", ErrInvalidUsername
	}
	if !validRole(role) {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidRole, role)
	}
	hash, err := hashPassword(password)
	return username, hash, err
}

func insertUser(tx *sql.Tx, id, username, hash string, role Role, groups []string) error {
	now := time.Now().UnixNano()
	if _, err := tx.Exec(`INSERT INTO users (id, username, password_hash, role, disabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, 0, ?, ?)`, id, username, hash, string(role), now, now); err != nil {
		return err
	}
	return setUserGroups(tx, id, groups)
}

func (s *Store) CreateUser(username, password string, role Role, groups []string) (*User, error) {
	username, hash, err := checkNewUser(username, password, role)
	if err != nil {
		return nil, err
	}
	id := newID()
	err = s.inTx(func(tx *sql.Tx) error {
		if taken, err := exists(tx, `SELECT 1 FROM users WHERE username = ?`, username); err != nil || taken {
			return orSentinel(err, ErrUsernameTaken)
		}
		ids, err := checkGroupIDs(tx, groups)
		if err != nil {
			return err
		}
		return insertUser(tx, id, username, hash, role, ids)
	})
	if err != nil {
		return nil, err
	}
	return getUser(s.db, id)
}

// orSentinel returns err when set, otherwise the sentinel (used after an exists check that hit).
func orSentinel(err, sentinel error) error {
	if err != nil {
		return err
	}
	return sentinel
}

// guardLastAdmin returns ErrLastAdmin when removing admin rights from id would leave no enabled admin.
func guardLastAdmin(tx *sql.Tx, id string) error {
	var role Role
	var disabled bool
	err := tx.QueryRow(`SELECT role, disabled FROM users WHERE id = ?`, id).Scan(&role, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || role != RoleAdmin || disabled {
		return err
	}
	other, err := otherEnabledAdmin(tx, id)
	if err == nil && !other {
		return ErrLastAdmin
	}
	return err
}

func (s *Store) UpdateUser(id string, role Role, groups []string, disabled bool) error {
	if !validRole(role) {
		return fmt.Errorf("%w: %q", ErrInvalidRole, role)
	}
	return s.inTx(func(tx *sql.Tx) error {
		if role != RoleAdmin || disabled {
			if err := guardLastAdmin(tx, id); err != nil {
				return err
			}
		}
		ids, err := checkGroupIDs(tx, groups)
		if err != nil {
			return err
		}
		if err := affected(tx.Exec(`UPDATE users SET role = ?, disabled = ?, updated_at = ? WHERE id = ?`,
			string(role), disabled, time.Now().UnixNano(), id)); err != nil {
			return err
		}
		if err := setUserGroups(tx, id, ids); err != nil {
			return err
		}
		if disabled {
			_, err = tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id)
		}
		return err
	})
}

// SetPassword replaces the user's password and signs out all of their sessions.
func (s *Store) SetPassword(id, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	return s.inTx(func(tx *sql.Tx) error {
		if err := affected(tx.Exec(`UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`,
			hash, time.Now().UnixNano(), id)); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id)
		return err
	})
}

// DeleteUser removes the user; sessions and group memberships cascade.
func (s *Store) DeleteUser(id string) error {
	return s.inTx(func(tx *sql.Tx) error {
		if err := guardLastAdmin(tx, id); err != nil {
			return err
		}
		return affected(tx.Exec(`DELETE FROM users WHERE id = ?`, id))
	})
}

// checkName trims a group or connection name and enforces its length.
func checkName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 64 {
		return "", ErrInvalidName
	}
	return name, nil
}

func scanGroup(r *sql.Rows) (Group, error) {
	var g Group
	var created, updated int64
	err := r.Scan(&g.ID, &g.Name, &g.Description, &created, &updated)
	g.CreatedAt, g.UpdatedAt = fromNanos(created), fromNanos(updated)
	return g, err
}

func queryGroups(q querier, where string, args ...any) ([]Group, error) {
	groups, err := queryAll(q, scanGroup, `SELECT id, name, description, created_at, updated_at FROM access_groups `+
		where+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	for i := range groups {
		if groups[i].Grants, err = queryAll(q, scanGrant, `SELECT conn, db, collection, role FROM group_grants
			WHERE group_id = ? ORDER BY position`, groups[i].ID); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

// ListGroups returns every group sorted by name.
func (s *Store) ListGroups() []Group {
	groups, err := queryGroups(s.db, "")
	logErr("list groups", err)
	return groups
}

func (s *Store) GetGroup(id string) (*Group, error) {
	groups, err := queryGroups(s.db, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, ErrNotFound
	}
	return &groups[0], nil
}

// saveGroupGrants checks the grants' connections and replaces the group's grants.
func saveGroupGrants(tx *sql.Tx, groupID string, grants []Grant) error {
	for _, g := range grants {
		if g.Conn == "*" {
			continue
		}
		if ok, err := exists(tx, `SELECT 1 FROM connections WHERE id = ?`, g.Conn); err != nil || !ok {
			return orSentinel(err, fmt.Errorf("%w: unknown connection %q", ErrInvalidGrant, g.Conn))
		}
	}
	if _, err := tx.Exec(`DELETE FROM group_grants WHERE group_id = ?`, groupID); err != nil {
		return err
	}
	for i, g := range grants {
		if _, err := tx.Exec(`INSERT INTO group_grants (group_id, position, conn, db, collection, role) VALUES (?, ?, ?, ?, ?, ?)`,
			groupID, i, g.Conn, g.DB, g.Collection, string(g.Role)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CreateGroup(name, description string, grants []Grant) (*Group, error) {
	name, err := checkName(name)
	if err != nil {
		return nil, err
	}
	if grants, err = normalizeGrants(grants); err != nil {
		return nil, err
	}
	id := newID()
	err = s.inTx(func(tx *sql.Tx) error {
		if taken, err := exists(tx, `SELECT 1 FROM access_groups WHERE name = ?`, name); err != nil || taken {
			return orSentinel(err, ErrNameTaken)
		}
		now := time.Now().UnixNano()
		if _, err := tx.Exec(`INSERT INTO access_groups (id, name, description, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
			id, name, strings.TrimSpace(description), now, now); err != nil {
			return err
		}
		return saveGroupGrants(tx, id, grants)
	})
	if err != nil {
		return nil, err
	}
	return s.GetGroup(id)
}

func (s *Store) UpdateGroup(id, name, description string, grants []Grant) error {
	name, err := checkName(name)
	if err != nil {
		return err
	}
	if grants, err = normalizeGrants(grants); err != nil {
		return err
	}
	return s.inTx(func(tx *sql.Tx) error {
		if taken, err := exists(tx, `SELECT 1 FROM access_groups WHERE name = ? AND id <> ?`, name, id); err != nil || taken {
			return orSentinel(err, ErrNameTaken)
		}
		if err := affected(tx.Exec(`UPDATE access_groups SET name = ?, description = ?, updated_at = ? WHERE id = ?`,
			name, strings.TrimSpace(description), time.Now().UnixNano(), id)); err != nil {
			return err
		}
		return saveGroupGrants(tx, id, grants)
	})
}

// DeleteGroup removes the group; memberships and grants cascade.
func (s *Store) DeleteGroup(id string) error {
	return affected(s.db.Exec(`DELETE FROM access_groups WHERE id = ?`, id))
}

// GroupMembers returns the users assigned to the group, sorted by username.
func (s *Store) GroupMembers(id string) []User {
	users, err := queryUsers(s.db, `WHERE id IN (SELECT user_id FROM user_groups WHERE group_id = ?)`, id)
	logErr("group members", err)
	return users
}

func scanConn(r *sql.Rows) (Connection, error) {
	var c Connection
	var created, updated int64
	err := r.Scan(&c.ID, &c.Name, &c.URI, &c.Env, &c.Description, &created, &updated)
	c.CreatedAt, c.UpdatedAt = fromNanos(created), fromNanos(updated)
	return c, err
}

const connCols = `SELECT id, name, uri, env, description, created_at, updated_at FROM connections `

// ListConnections returns every connection sorted by name.
func (s *Store) ListConnections() []Connection {
	conns, err := queryAll(s.db, scanConn, connCols+`ORDER BY name`)
	logErr("list connections", err)
	return conns
}

func (s *Store) GetConnection(id string) (*Connection, error) {
	conns, err := queryAll(s.db, scanConn, connCols+`WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(conns) == 0 {
		return nil, ErrNotFound
	}
	return &conns[0], nil
}

func checkConnFields(name string, env Env) (string, error) {
	name, err := checkName(name)
	if err != nil {
		return "", err
	}
	if !env.Valid() {
		return "", &fieldError{ErrInvalidName, "Choose an environment: production, staging, development or local"}
	}
	return name, nil
}

func (s *Store) CreateConnection(name, uri string, env Env, description string) (*Connection, error) {
	name, err := checkConnFields(name, env)
	if err != nil {
		return nil, err
	}
	if uri, err = checkURI(uri); err != nil {
		return nil, err
	}
	id := newID()
	err = s.inTx(func(tx *sql.Tx) error {
		if taken, err := exists(tx, `SELECT 1 FROM connections WHERE name = ?`, name); err != nil || taken {
			return orSentinel(err, ErrNameTaken)
		}
		now := time.Now().UnixNano()
		_, err := tx.Exec(`INSERT INTO connections (id, name, uri, env, description, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, id, name, uri, string(env), strings.TrimSpace(description), now, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetConnection(id)
}

// UpdateConnection edits a connection; an empty uri keeps the stored one.
func (s *Store) UpdateConnection(id, name, uri string, env Env, description string) error {
	name, err := checkConnFields(name, env)
	if err != nil {
		return err
	}
	if uri = strings.TrimSpace(uri); uri != "" {
		if uri, err = checkURI(uri); err != nil {
			return err
		}
	}
	return s.inTx(func(tx *sql.Tx) error {
		if taken, err := exists(tx, `SELECT 1 FROM connections WHERE name = ? AND id <> ?`, name, id); err != nil || taken {
			return orSentinel(err, ErrNameTaken)
		}
		return affected(tx.Exec(`UPDATE connections SET name = ?, uri = CASE WHEN ? = '' THEN uri ELSE ? END,
			env = ?, description = ?, updated_at = ? WHERE id = ?`,
			name, uri, uri, string(env), strings.TrimSpace(description), time.Now().UnixNano(), id))
	})
}

// DeleteConnection removes the connection and every group grant that targets it.
func (s *Store) DeleteConnection(id string) error {
	return s.inTx(func(tx *sql.Tx) error {
		if err := affected(tx.Exec(`DELETE FROM connections WHERE id = ?`, id)); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM group_grants WHERE conn = ?`, id)
		return err
	})
}

// splitURI splits a MongoDB connection string into its parts. url.Parse is not used because
// multi-host seed lists such as "h1:27017,h2" are not valid URL hosts.
func splitURI(uri string) (scheme, userinfo, hosts, rest string, ok bool) {
	scheme, authority, ok := strings.Cut(uri, "://")
	if !ok {
		return "", "", "", "", false
	}
	if i := strings.IndexAny(authority, "/?"); i >= 0 {
		authority, rest = authority[:i], authority[i:]
	}
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		userinfo, authority = authority[:i], authority[i+1:]
	}
	return scheme, userinfo, authority, rest, true
}

// checkURI trims and validates a mongodb:// or mongodb+srv:// connection string.
func checkURI(uri string) (string, error) {
	uri = strings.TrimSpace(uri)
	scheme, userinfo, hosts, rest, ok := splitURI(uri)
	_, query, _ := strings.Cut(rest, "?")
	switch {
	case !ok || (scheme != "mongodb" && scheme != "mongodb+srv"):
		return "", fmt.Errorf("%w: it must start with mongodb:// or mongodb+srv://", ErrInvalidURI)
	case strings.ContainsAny(uri, " \t\r\n"):
		return "", fmt.Errorf("%w: it must not contain spaces (percent-encode them in the password)", ErrInvalidURI)
	case hosts == "" || slices.Contains(strings.Split(hosts, ","), ""):
		return "", fmt.Errorf("%w: it must include a host", ErrInvalidURI)
	case scheme == "mongodb+srv" && strings.ContainsAny(hosts, ",:"):
		return "", fmt.Errorf("%w: mongodb+srv:// takes a single host name without a port", ErrInvalidURI)
	}
	if _, err := url.PathUnescape(userinfo); err != nil {
		return "", fmt.Errorf("%w: percent-encode special characters in the user name and password", ErrInvalidURI)
	}
	if _, err := url.ParseQuery(query); err != nil {
		return "", fmt.Errorf("%w: the options after ? are malformed", ErrInvalidURI)
	}
	return uri, nil
}

// CreateSession starts a session for the user and returns its token; only the token's hash is stored.
func (s *Store) CreateSession(userID string, ttl time.Duration) (string, error) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error (it crashes instead).
	token := base64.RawURLEncoding.EncodeToString(b)
	err := s.inTx(func(tx *sql.Tx) error {
		now := time.Now()
		if _, err := tx.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now.UnixNano()); err != nil {
			return err
		}
		if ok, err := exists(tx, `SELECT 1 FROM users WHERE id = ?`, userID); err != nil || !ok {
			return orSentinel(err, ErrNotFound)
		}
		_, err := tx.Exec(`INSERT INTO sessions (token_hash, user_id, expires_at, created_at) VALUES (?, ?, ?, ?)`,
			hashToken(token), userID, now.Add(ttl).UnixNano(), now.UnixNano())
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// SessionUser returns the user of a live session; ErrNotFound for unknown, expired or disabled sessions.
func (s *Store) SessionUser(token string) (*User, error) {
	if token == "" {
		return nil, ErrNotFound
	}
	h := hashToken(token)
	var userID string
	var expires int64
	err := s.db.QueryRow(`SELECT user_id, expires_at FROM sessions WHERE token_hash = ?`, h).Scan(&userID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if expires <= time.Now().UnixNano() {
		if _, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, h); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	u, err := getUser(s.db, userID)
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, ErrNotFound
	}
	return u, nil
}

func (s *Store) DeleteSession(token string) error {
	if token == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hashToken(token))
	return err
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error (it crashes instead).
	return hex.EncodeToString(b)
}

func hashPassword(password string) (string, error) {
	// bcrypt only uses the first 72 bytes; reject longer input instead of silently truncating.
	if utf8.RuneCountInString(password) < 8 || len(password) > 72 {
		return "", ErrWeakPassword
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
