package store

import (
	"context"
	"database/sql"
	"sync"
)

// Stmt is a statement prepared on first use and kept for the life of the
// database handle. The SQLite driver parses SQL text again on every
// db.Exec/db.QueryRow, which costs more than the statement itself for the
// small per-request writes and lookups on the request path.
//
// If preparing fails (for example the database is closed), each call falls
// back to the unprepared db method and preparing is tried again next time,
// so a Stmt behaves exactly like calling db directly.
type Stmt struct {
	db    *sql.DB
	query string

	mu sync.Mutex
	st *sql.Stmt
}

// NewStmt returns a lazily prepared statement for query on db.
func NewStmt(db *sql.DB, query string) *Stmt {
	return &Stmt{db: db, query: query}
}

func (s *Stmt) prepared() *sql.Stmt {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st == nil {
		st, err := s.db.Prepare(s.query)
		if err != nil {
			return nil
		}
		s.st = st
	}
	return s.st
}

// Exec runs the statement.
func (s *Stmt) Exec(args ...any) (sql.Result, error) {
	if st := s.prepared(); st != nil {
		return st.Exec(args...)
	}
	return s.db.Exec(s.query, args...)
}

// QueryRow runs the statement as a single-row query.
func (s *Stmt) QueryRow(args ...any) *sql.Row {
	return s.QueryRowContext(context.Background(), args...)
}

// QueryRowContext runs the statement as a single-row query.
func (s *Stmt) QueryRowContext(ctx context.Context, args ...any) *sql.Row {
	if st := s.prepared(); st != nil {
		return st.QueryRowContext(ctx, args...)
	}
	return s.db.QueryRowContext(ctx, s.query, args...)
}
