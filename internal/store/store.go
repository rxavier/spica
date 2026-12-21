// Package store holds the SQL statements for Spica's SQLite stores.
//
// The package mirrors the Python query modules under spica/queries: schema
// creation and migrations, the rebuild's bulk writes, and the typed reads over
// index.db, analysis.db and the jobs/enrichment side tables. Callers pass a
// *sql.DB and get values or small result structs back; no caller composes SQL.
package store

import (
	"database/sql"
)

// withTx runs fn in a transaction, rolling back on error.
func withTx(conn *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// txValue runs fn in a transaction and returns its value, or the zero value on
// error.
func txValue[T any](conn *sql.DB, fn func(*sql.Tx) (T, error)) (T, error) {
	var out T
	err := withTx(conn, func(tx *sql.Tx) error {
		var err error
		out, err = fn(tx)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

// nullableFloat converts an optional Go value to a driver argument.
func nullableFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func textValue(v sql.NullString) string { return v.String }

func intValue(v sql.NullInt64) int { return int(v.Int64) }

func floatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	out := v.Float64
	return &out
}
