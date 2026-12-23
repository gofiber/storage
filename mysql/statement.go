package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"
)

const (
	errUnknown            = 1105 // ER_UNKNOWN_ERROR
	errUnknownStmtHandler = 1243 // ER_UNKNOWN_STMT_HANDLER
	errNeedReprepare      = 1615 // ER_NEED_REPREPARE
)

// maxStmtArg is the longest argument sent through a statement that is kept, the size a BLOB column holds. The driver
// sends much longer ones ahead of the call, and when the server refuses one there, as it does over its
// max_allowed_packet, that statement fails on every later call too (see isStatementLost).
const maxStmtArg = 1<<16 - 1

// statement is a query with parameters. Running it through db makes database/sql prepare it, execute it and
// close it again on every call, so it is kept prepared unless the connections put the parameters in themselves.
type statement struct {
	db    *sql.DB
	stmt  *sql.Stmt // nil when query goes through db
	query string
}

// fitsStatement reports whether no argument is longer than maxStmtArg.
func fitsStatement(args []any) bool {
	for _, arg := range args {
		switch v := arg.(type) {
		case []byte:
			if len(v) > maxStmtArg {
				return false
			}
		case string:
			if len(v) > maxStmtArg {
				return false
			}
		}
	}
	return true
}

// exec runs the statement.
func (q *statement) exec(ctx context.Context, args ...any) error {
	if q.stmt != nil && fitsStatement(args) {
		if _, err := q.stmt.ExecContext(ctx, args...); !isStatementLost(err) {
			return err
		}
	}
	_, err := q.db.ExecContext(ctx, q.query, args...)
	return err
}

// scanRow runs the statement for key and copies the first row into dest.
func (q *statement) scanRow(ctx context.Context, key string, dest ...any) error {
	if q.stmt != nil && len(key) <= maxStmtArg {
		if err := q.stmt.QueryRowContext(ctx, key).Scan(dest...); !isStatementLost(err) {
			return err
		}
	}
	return q.db.QueryRowContext(ctx, q.query, key).Scan(dest...)
}

// isStatementLost reports whether the server refused to run a prepared statement: one it no longer knows, as after
// a failover behind a proxy, one it could not prepare again, or one it refused an argument for, now or on an earlier
// call. Nothing ran, so the query can be sent once more.
func isStatementLost(err error) bool {
	if err == nil {
		return false
	}
	var myErr *mysqldriver.MySQLError
	if !errors.As(err, &myErr) {
		return false
	}
	switch myErr.Number {
	case errUnknownStmtHandler, errNeedReprepare:
		return true
	case errUnknown:
		// The number stands for many errors, so the text has to tell a refused argument apart.
		return strings.Contains(myErr.Message, "mysql_send_long_data")
	default:
		return false
	}
}

// prepare prepares the statements Get, Set and Delete run. One that cannot be prepared keeps going through db.
func (s *Storage) prepare() {
	if interpolates(s.db) {
		return
	}
	for _, q := range []*statement{&s.selectStmt, &s.insertStmt, &s.deleteStmt} {
		if stmt, err := s.db.Prepare(q.query); err == nil {
			q.stmt = stmt
		}
	}
}

// beginCall reports whether the storage is open, and if so keeps its statements open until s.calls.RUnlock.
func (s *Storage) beginCall() bool {
	// Fails only once closeStatements waits for the lock.
	if !s.calls.TryRLock() {
		return false
	}
	if s.isClosed() {
		s.calls.RUnlock()
		return false
	}
	return true
}

// closeStatements releases the prepared statements on every connection of the pool, after the calls that use them:
// before Go 1.27 a statement waiting to be closed holds up the calls that reach it, whatever their context says.
func (s *Storage) closeStatements() {
	s.calls.Lock()
	defer s.calls.Unlock()
	for _, q := range []*statement{&s.selectStmt, &s.insertStmt, &s.deleteStmt} {
		if q.stmt != nil {
			_ = q.stmt.Close()
		}
	}
}

// interpolates reports whether the connections put parameters into the query text (interpolateParams=true in the DSN).
// Such a call is one round trip already, and the option may be set because a proxy cannot prepare statements.
func interpolates(db *sql.DB) bool {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close() //nolint:errcheck // returns the connection to the pool

	var direct bool
	_ = conn.Raw(func(driverConn any) error {
		execer, ok := driverConn.(driver.ExecerContext)
		if !ok {
			return nil
		}
		// A connection that does not interpolate answers ErrSkip without contacting the server.
		_, err := execer.ExecContext(ctx, "DO ?", []driver.NamedValue{{Ordinal: 1, Value: int64(1)}})
		direct = err == nil
		return nil
	})
	return direct
}
