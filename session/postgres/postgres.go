// Package postgres wires github.com/jackc/pgx/v5/stdlib into session/sqlstore
// so packages that only need session domain types or session.MemoryStore never
// pull in the PostgreSQL driver.
package postgres

import (
	"database/sql"

	"github.com/curu-labs/agent-core/cluster"
	"github.com/curu-labs/agent-core/session/sqlstore"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Open opens a PostgreSQL-backed session store at pgDSN with an optional hot event bus.
func Open(pgDSN string, hotBus cluster.EventBus) (*sqlstore.Store, error) {
	db, err := sql.Open("pgx", pgDSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(8)
	st, err := sqlstore.New(db, sqlstore.DialectPostgres, hotBus)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}
