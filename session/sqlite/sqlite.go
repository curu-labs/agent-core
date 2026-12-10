// Package sqlite wires modernc.org/sqlite into session/sqlstore so packages
// that only need session domain types or session.MemoryStore never pull in the
// SQLite driver.
package sqlite

import (
	"database/sql"

	"github.com/curu-labs/agent-core/cluster"
	"github.com/curu-labs/agent-core/session/sqlstore"
	_ "modernc.org/sqlite"
)

// Open opens a SQLite-backed session store at dsn with an optional hot event bus.
func Open(dsn string, hotBus cluster.EventBus) (*sqlstore.Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	st, err := sqlstore.New(db, sqlstore.DialectSQLite, hotBus)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}
