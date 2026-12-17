package outbox

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"example.local/whatsapp-mcp/internal/link"
)

type Delivery struct {
	ID, Destination string
	Due             int64
	Action          link.Action
}

func (s *Store) Problems(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE state IN ('uncertain','missed','failed') OR (state='sending' AND changed<unixepoch()-120)").Scan(&n)
	return
}
func (s *Store) Due(ctx context.Context, now time.Time) (due bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM jobs WHERE state='pending' AND due<=?)", now.Unix()).Scan(&due)
	return
}

// Claim persists a non-replayable state *before* handing out any work. No
// transaction covers a network call. Stale schedules remain for review.
func (s *Store) Claim(ctx context.Context, now time.Time) (*Delivery, bool, error) {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, false, e
	}
	defer tx.Rollback()
	r, e := tx.ExecContext(ctx, "UPDATE jobs SET state='missed',reason='outside_grace',changed=? WHERE state='pending' AND due<?", now.Unix(), now.Add(-Grace).Unix())
	if e != nil {
		return nil, false, e
	}
	n, _ := r.RowsAffected()
	j, e := s.read(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE state='pending' AND due<=? ORDER BY due,id LIMIT 1", now.Unix()))
	if errors.Is(e, sql.ErrNoRows) {
		return nil, n > 0, tx.Commit()
	}
	if e != nil {
		return nil, false, e
	}
	if _, e = tx.ExecContext(ctx, "UPDATE jobs SET state='sending',changed=? WHERE id=?", now.Unix(), j.id); e != nil {
		return nil, false, e
	}
	if e = tx.Commit(); e != nil {
		return nil, false, e
	}
	x := link.Action{Action: "send", Chat: j.Chat, Text: j.Text}
	if j.File != "" {
		x.Action = "send_attachment"
		x.File = j.File
		x.Kind = j.Kind
	}
	return &Delivery{ID: j.id, Destination: j.Destination, Due: j.due, Action: x}, n > 0, nil
}

// Complete is conditional on both ID and occurrence. A late outcome can
// never overwrite a later occurrence in a recurring schedule.
func (s *Store) Complete(ctx context.Context, d *Delivery, now time.Time, status, reason string) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	j, e := s.read(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=? AND state='sending' AND due=?", d.ID, d.Due))
	if e != nil {
		return e
	}
	switch status {
	case "sent":
		j.last = now.Unix()
		j.count++
		if next := j.next(max(j.due, now.Unix())); next != 0 {
			status = "pending"
			j.due = next
		}
	case "uncertain", "failed", "missed":
	default:
		return errState
	}
	if _, e = tx.ExecContext(ctx, `UPDATE jobs SET state=?,reason=?,changed=?,due=?,last_sent=?,occurrences=?,
 file=CASE WHEN ?='sent' THEN NULL ELSE file END WHERE id=?`, status, reason, now.Unix(), j.due, j.last, j.count, status, j.id); e != nil {
		return e
	}
	return tx.Commit()
}
