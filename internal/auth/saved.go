package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Kinds of saved query.
const (
	SavedFind      = "find"
	SavedAggregate = "aggregate"
)

const (
	maxSavedPayload = 64 << 10
	maxHistory      = 20  // per user, namespace and kind
	maxFavorites    = 100 // per user and namespace
	// Totals per user across all namespaces: collection names are free text, so the limits above add up without end.
	maxUserHistory   = 500
	maxUserFavorites = 500
)

var (
	ErrPayloadTooLarge  = errors.New("The query is too large to save (64 KiB at most)")
	ErrTooManyFavorites = errors.New("Favorites limit reached (100 per collection, 500 in total); delete one first")
)

// SavedQuery is a history entry or favorite of one user on one collection.
type SavedQuery struct {
	ID, UserID, ConnID, DB, Collection, Kind string

	Name      string // "" = history entry, non-empty = favorite
	Payload   string // opaque JSON produced by the web layer, at most 64 KiB
	CreatedAt time.Time
	UpdatedAt time.Time
}

const savedCols = `SELECT id, user_id, conn_id, db, collection, kind, name, payload, created_at, updated_at FROM saved_queries `

// savedNS matches one user's entries of one kind on one collection.
const savedNS = `user_id = ? AND conn_id = ? AND db = ? AND collection = ? AND kind = ?`

func scanSaved(r *sql.Rows) (SavedQuery, error) {
	var q SavedQuery
	var created, updated int64
	err := r.Scan(&q.ID, &q.UserID, &q.ConnID, &q.DB, &q.Collection, &q.Kind, &q.Name, &q.Payload, &created, &updated)
	q.CreatedAt, q.UpdatedAt = fromNanos(created), fromNanos(updated)
	return q, err
}

func checkSaved(q SavedQuery) error {
	if q.Kind != SavedFind && q.Kind != SavedAggregate {
		return fmt.Errorf("unknown saved query kind %q", q.Kind)
	}
	if len(q.Payload) > maxSavedPayload || len(q.DB) > maxDBName || len(q.Collection) > maxCollName {
		return ErrPayloadTooLarge
	}
	return nil
}

func insertSaved(tx *sql.Tx, id string, q SavedQuery, now int64) error {
	_, err := tx.Exec(`INSERT INTO saved_queries (id, user_id, conn_id, db, collection, kind, name, payload, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, q.UserID, q.ConnID, q.DB, q.Collection, q.Kind, q.Name, q.Payload, now, now)
	return err
}

// AddHistory records a run query. q.ID and q.Name are ignored. A payload already in the history
// just moves to the top; only the newest 20 entries per collection and kind, and 500 per user, are kept.
func (s *Store) AddHistory(q SavedQuery) error {
	if err := checkSaved(q); err != nil {
		return err
	}
	q.Name = ""
	ns := []any{q.UserID, q.ConnID, q.DB, q.Collection, q.Kind}
	return s.inTx(func(tx *sql.Tx) error {
		now := time.Now().UnixNano()
		err := affected(tx.Exec(`UPDATE saved_queries SET updated_at = ? WHERE `+savedNS+` AND name = '' AND payload = ?`,
			append(append([]any{now}, ns...), q.Payload)...))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := insertSaved(tx, newID(), q, now); err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM saved_queries WHERE id IN (SELECT id FROM saved_queries WHERE `+savedNS+
			` AND name = '' ORDER BY updated_at DESC, rowid DESC LIMIT -1 OFFSET ?)`, append(ns, maxHistory)...); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM saved_queries WHERE id IN (SELECT id FROM saved_queries
			WHERE user_id = ? AND name = '' ORDER BY updated_at DESC, rowid DESC LIMIT -1 OFFSET ?)`, q.UserID, maxUserHistory)
		return err
	})
}

// SaveFavorite stores q under q.Name, overwriting the favorite of that name, and returns the stored row.
// q.ID is ignored.
func (s *Store) SaveFavorite(q SavedQuery) (SavedQuery, error) {
	name, err := checkName(q.Name)
	if err != nil {
		return SavedQuery{}, err
	}
	q.Name = name
	if err := checkSaved(q); err != nil {
		return SavedQuery{}, err
	}
	err = s.inTx(func(tx *sql.Tx) error {
		now := time.Now().UnixNano()
		var created int64
		err := tx.QueryRow(`UPDATE saved_queries SET payload = ?, updated_at = ? WHERE `+savedNS+` AND name = ?
			RETURNING id, created_at`, q.Payload, now, q.UserID, q.ConnID, q.DB, q.Collection, q.Kind, q.Name).
			Scan(&q.ID, &created)
		if errors.Is(err, sql.ErrNoRows) {
			var total, here int
			if err := tx.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE conn_id = ? AND db = ? AND collection = ?)
				FROM saved_queries WHERE user_id = ? AND name <> ''`,
				q.ConnID, q.DB, q.Collection, q.UserID).Scan(&total, &here); err != nil {
				return err
			}
			if here >= maxFavorites || total >= maxUserFavorites {
				return ErrTooManyFavorites
			}
			q.ID, created = newID(), now
			err = insertSaved(tx, q.ID, q, now)
		}
		q.CreatedAt, q.UpdatedAt = fromNanos(created), fromNanos(now)
		return err
	})
	if err != nil {
		return SavedQuery{}, err
	}
	return q, nil
}

// ListSaved returns the user's favorites (by name) and history (newest first) for one collection.
func (s *Store) ListSaved(userID, connID, db, coll, kind string) (favorites, history []SavedQuery, err error) {
	all, err := queryAll(s.db, scanSaved, savedCols+`WHERE `+savedNS+
		` ORDER BY CASE WHEN name = '' THEN -updated_at END, name COLLATE NOCASE, name, rowid DESC`,
		userID, connID, db, coll, kind)
	if err != nil {
		return nil, nil, err
	}
	// Favorites have a NULL first sort key, so they come first.
	i := 0
	for i < len(all) && all[i].Name != "" {
		i++
	}
	return all[:i:i], all[i:], nil
}

// GetSaved returns the user's own saved query; ErrNotFound otherwise.
func (s *Store) GetSaved(userID, id string) (*SavedQuery, error) {
	found, err := queryAll(s.db, scanSaved, savedCols+`WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return &found[0], nil
}

// DeleteSaved removes the user's own saved query; ErrNotFound otherwise.
func (s *Store) DeleteSaved(userID, id string) error {
	return affected(s.db.Exec(`DELETE FROM saved_queries WHERE id = ? AND user_id = ?`, id, userID))
}
