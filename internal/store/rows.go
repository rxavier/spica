package store

import "database/sql"

// querier is the Query half shared by *sql.DB and *sql.Tx.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// queryRows runs query and scans every row with scan, closing rows before
// returning. It always returns a non-nil slice on success, matching the store's
// list readers.
func queryRows[T any](q querier, query string, scan func(*sql.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]T, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func queryStrings(q querier, query string, args ...any) ([]string, error) {
	return queryRows(q, query, func(rows *sql.Rows) (string, error) {
		var v sql.NullString
		err := rows.Scan(&v)
		return textValue(v), err
	}, args...)
}

func stringSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		out[v] = struct{}{}
	}
	return out
}
