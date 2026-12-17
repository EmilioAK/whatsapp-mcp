package archive

import (
	"context"
	"database/sql"
	"net/url"
	"time"
)

// Snapshot pins all pages, searches and context windows in one execution to
// the same read-only WAL transaction. The index is bound to the paired device.
func Snapshot(ctx context.Context, path, owner string) (*Archive, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(1500)&_pragma=temp_store(memory)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, failed
	}
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		db.Close()
		return nil, failed
	}
	a := &Archive{db: db, tx: tx, clock: time.Now().UTC().Truncate(time.Second)}
	var key string
	if tx.QueryRowContext(ctx, "SELECT owner FROM metadata").Scan(&key) != nil || key != owner || owner == "" {
		a.Close()
		return nil, failed
	}
	return a, nil
}
func (a *Archive) Now() string {
	if a.clock.IsZero() {
		return AsOf
	}
	return a.clock.Format(time.RFC3339)
}
func (a *Archive) query(ctx context.Context, q string, params ...any) (*sql.Rows, error) {
	if a.tx != nil {
		return a.tx.QueryContext(ctx, q, params...)
	}
	return a.db.QueryContext(ctx, q, params...)
}
