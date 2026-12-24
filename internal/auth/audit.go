package auth

import (
	"database/sql"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxAuditDoc  = 64 << 10 // Before, After
	maxAuditText = 2 << 10  // Summary, Target, Error
	maxAuditName = 128      // Username, IP, ConnID
	maxDBName    = 64       // also the limit of saved queries
	maxCollName  = 255      // also the limit of saved queries

	defaultAuditPerPage = 50
	maxAuditPerPage     = 200
)

// AuditEntry is one row of the append-only audit log.
type AuditEntry struct {
	ID       int64
	At       time.Time
	UserID   string
	Username string // snapshot; rows survive user deletion
	IP       string
	Action   string // dotted, e.g. "document.update", "auth.login"
	ConnID   string
	ConnName string

	DB, Collection, Target string
	Summary, Before, After string
	Error                  string
	OK                     bool
}

// AuditFilter selects audit entries; zero fields do not filter.
type AuditFilter struct {
	UserID, Action, ConnID string
	Query                  string // case-insensitive (ASCII) substring of username, db, collection, target or summary
	From, To               time.Time
	FailedOnly             bool
	Page, PerPage          int // Page is 1-based; PerPage defaults to 50, at most 200
}

// ActionCount is how often one action appears.
type ActionCount struct {
	Action string
	Count  int
}

// UserActivity summarizes one user's audit entries.
type UserActivity struct {
	Total, Failed   int
	FirstAt, LastAt *time.Time
	ByAction        []ActionCount // by count, descending
}

// truncate cuts s to at most n bytes without splitting a rune.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// AppendAudit adds an entry, stamping it with the current time when At is zero. e.ID is ignored.
func (s *Store) AppendAudit(e AuditEntry) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	_, err := s.db.Exec(`INSERT INTO audit_log (at, user_id, username, ip, action, conn_id, conn_name,
		db, collection, target, summary, before_doc, after_doc, error, ok)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At.UnixNano(), e.UserID, truncate(e.Username, maxAuditName), truncate(e.IP, maxAuditName),
		e.Action, truncate(e.ConnID, maxAuditName), e.ConnName, truncate(e.DB, maxDBName),
		truncate(e.Collection, maxCollName), truncate(e.Target, maxAuditText),
		truncate(e.Summary, maxAuditText), truncate(e.Before, maxAuditDoc), truncate(e.After, maxAuditDoc),
		truncate(e.Error, maxAuditText), e.OK)
	return err
}

const auditCols = `id, at, user_id, username, ip, action, conn_id, conn_name, db, collection, target, summary, error, ok`

func scanAudit(r *sql.Rows) (AuditEntry, error) {
	var e AuditEntry
	var at int64
	err := r.Scan(&e.ID, &at, &e.UserID, &e.Username, &e.IP, &e.Action, &e.ConnID, &e.ConnName,
		&e.DB, &e.Collection, &e.Target, &e.Summary, &e.Error, &e.OK, &e.Before, &e.After)
	e.At = fromNanos(at)
	return e, err
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// where builds the filter's WHERE clause (empty when nothing filters) and its arguments.
func (f AuditFilter) where() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v ...any) {
		conds = append(conds, cond)
		args = append(args, v...)
	}
	if f.UserID != "" {
		add(`user_id = ?`, f.UserID)
	}
	if f.Action != "" {
		add(`action = ?`, f.Action)
	}
	if f.ConnID != "" {
		add(`conn_id = ?`, f.ConnID)
	}
	if f.Query != "" {
		p := "%" + likeEscaper.Replace(f.Query) + "%"
		add(`(username LIKE ? ESCAPE '\' OR db LIKE ? ESCAPE '\' OR collection LIKE ? ESCAPE '\'
			OR target LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\')`, p, p, p, p, p)
	}
	if !f.From.IsZero() {
		add(`at >= ?`, f.From.UnixNano())
	}
	if !f.To.IsZero() {
		add(`at < ?`, f.To.UnixNano())
	}
	if f.FailedOnly {
		add(`ok = 0`)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// ListAudit returns one page of matching entries, newest first and without Before/After,
// plus the number of matches across all pages.
func (s *Store) ListAudit(f AuditFilter) (entries []AuditEntry, total int, err error) {
	page, perPage := max(f.Page, 1), f.PerPage
	if perPage <= 0 {
		perPage = defaultAuditPerPage
	}
	perPage = min(perPage, maxAuditPerPage)
	where, args := f.where()
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_log`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if page-1 > total/perPage { // past the end; also keeps the offset from overflowing
		return []AuditEntry{}, total, nil
	}
	entries, err = queryAll(s.db, scanAudit, `SELECT `+auditCols+`, '', '' FROM audit_log`+where+
		` ORDER BY id DESC LIMIT ? OFFSET ?`, append(args, perPage, (page-1)*perPage)...)
	if err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

// GetAudit returns one entry including Before/After.
func (s *Store) GetAudit(id int64) (*AuditEntry, error) {
	entries, err := queryAll(s.db, scanAudit,
		`SELECT `+auditCols+`, before_doc, after_doc FROM audit_log WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, ErrNotFound
	}
	return &entries[0], nil
}

// AuditActions returns every distinct action in the log, sorted.
func (s *Store) AuditActions() ([]string, error) {
	return queryAll(s.db, scanString, `SELECT DISTINCT action FROM audit_log ORDER BY action`)
}

// UserActivity summarizes the audit entries of one user.
func (s *Store) UserActivity(userID string) (UserActivity, error) {
	var a UserActivity
	var first, last int64
	counts, err := queryAll(s.db, func(r *sql.Rows) (ActionCount, error) {
		var c ActionCount
		var failed int
		var lo, hi int64
		if err := r.Scan(&c.Action, &c.Count, &failed, &lo, &hi); err != nil {
			return c, err
		}
		if a.Total == 0 || lo < first {
			first = lo
		}
		if a.Total == 0 || hi > last {
			last = hi
		}
		a.Total += c.Count
		a.Failed += failed
		return c, nil
	}, `SELECT action, COUNT(*), SUM(ok = 0), MIN(at), MAX(at) FROM audit_log
		WHERE user_id = ? GROUP BY action ORDER BY COUNT(*) DESC, action`, userID)
	if err != nil {
		return UserActivity{}, err
	}
	a.ByAction = counts
	if a.Total > 0 {
		f, l := fromNanos(first), fromNanos(last)
		a.FirstAt, a.LastAt = &f, &l
	}
	return a, nil
}
