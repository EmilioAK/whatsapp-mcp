package push

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	randv2 "math/rand/v2"
	"time"
)

// Ordinary bursts close on silence or on the hard deadline. A sustained
// conversation is capped separately. When the dispatcher falls behind, one
// event covers outstanding work instead of replaying every missed timer.
func window(mode string, first, last, now, limitedUntil int64) (due, through int64) {
	through = now
	switch mode {
	case "next", "reply":
		due = first
	case "hourly", "groups":
		// Emit only complete non-empty intervals. Local time in Amsterdam
		// has a whole-hour offset from UTC even across DST transitions.
		span := time.Hour.Milliseconds()
		if mode == "groups" {
			span = GroupInterval.Milliseconds()
		}
		due = first - first%span + span
		through = now - now%span - 1
	default:
		due = min(last+Quiet.Milliseconds(), first+MaxWait.Milliseconds())
		due = max(due, limitedUntil)
	}
	return
}

// A committed insert may win the race with a timer. Find the first gap
// even in that case, so an arrival exactly on a deadline starts a new
// burst. Collapse a reconnect, long outage or rate-limited backlog once.
func (s *Store) burstWindow(ctx context.Context, tx *sql.Tx, token, bucket string, first, last, now, limited int64) (int64, int64, error) {
	due, through := window("burst", first, last, now, limited)
	if last < first+Quiet.Milliseconds() || limited >= first+Quiet.Milliseconds() ||
		now-first > 2*MaxWait.Milliseconds() || first <= s.catchThrough.Load() {
		return due, through, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT arrived FROM push_visible
 WHERE token=? AND bucket=? AND batch IS NULL AND arrived>=? AND arrived<=? AND muted<=?
 ORDER BY seq`, token, bucket, first, now, now/1000)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	due = first + Quiet.Milliseconds()
	for rows.Next() {
		var at int64
		if err = rows.Scan(&at); err != nil {
			return 0, 0, err
		}
		if at >= due {
			return due, due - 1, nil
		}
		due = min(at+Quiet.Milliseconds(), first+MaxWait.Milliseconds())
	}
	return due, through, rows.Err()
}

type candidate struct {
	bucket                             string
	first, last, limited, due, through int64
}

// Each fast chat has its own timer, rolling budget and retry lease. The
// combined group digest cannot reset a DM timer or be held behind a DM
// retry. Use a single local wait per subscription for the earliest deadline.
func (s *Store) earliest(ctx context.Context, tx *sql.Tx, token, mode string, now time.Time) (candidate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.bucket,min(f.arrived),max(f.arrived),
 coalesce((SELECT b.sealed FROM push_batch b WHERE b.token=? AND b.bucket=f.bucket
 ORDER BY b.sealed DESC LIMIT 1 OFFSET ?),0)
 FROM push_visible f
 WHERE f.token=? AND f.batch IS NULL AND f.arrived>? AND f.muted<=?
 AND NOT EXISTS(SELECT 1 FROM push_batch b WHERE b.token=f.token AND b.bucket=f.bucket AND b.status='pending')
 GROUP BY f.bucket ORDER BY min(f.seq)`, token, Budget-1, token, now.Add(-Retention).UnixMilli(), now.Unix())
	if err != nil {
		return candidate{}, err
	}
	var buckets []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.bucket, &c.first, &c.last, &c.limited); err != nil {
			rows.Close()
			return candidate{}, err
		}
		buckets = append(buckets, c)
	}
	if err = rows.Close(); err != nil {
		return candidate{}, err
	}
	if err = rows.Err(); err != nil {
		return candidate{}, err
	}
	var best candidate
	ms := now.UnixMilli()
	for _, c := range buckets {
		switch {
		case mode == "inbox" && c.bucket == "groups":
			c.due, c.through = window("groups", c.first, c.last, ms, 0)
		case mode == "inbox" || mode == "burst" || mode == "group":
			if c.limited > 0 {
				c.limited += BudgetWindow.Milliseconds()
			}
			c.due, c.through, err = s.burstWindow(ctx, tx, token, c.bucket, c.first, c.last, ms, c.limited)
			if err != nil {
				return candidate{}, err
			}
		default:
			c.due, c.through = window(mode, c.first, c.last, ms, 0)
		}
		if best.due == 0 || c.due < best.due {
			best = c
		}
	}
	return best, nil
}

func (s *Store) claim(ctx context.Context, token string) (*Notice, int64, error) {
	if !ValidToken(token) {
		return nil, 0, ErrScope
	}
	now := s.now()
	ms := now.UnixMilli()
	if s.paused.Load() {
		return nil, 0, ErrUnavailable
	}
	if until := s.offlineUntil.Load(); until > ms {
		return nil, until, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	var mode string
	var expires int64
	var consumed bool
	err = tx.QueryRowContext(ctx, "SELECT mode,expires,consumed FROM push_watch WHERE token=? AND expires>?", token, ms).Scan(&mode, &expires, &consumed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrScope
	}
	if err != nil {
		return nil, 0, err
	}
	var n Notice
	var due int64
	var usable bool
	err = tx.QueryRowContext(ctx, `SELECT b.id,b.n,b.sealed,b.attempts,b.due,
 EXISTS(SELECT 1 FROM push_visible f WHERE f.batch=b.id AND f.token=b.token AND f.muted<=?)
 FROM push_batch b WHERE b.token=? AND b.status='pending' ORDER BY b.due,b.sealed LIMIT 1`, now.Unix(), token).Scan(&n.ID, &n.Count, &n.Sealed, &n.Attempt, &due, &usable)
	switch {
	case err == nil && due <= ms:
		if !usable || n.Attempt >= MaxAttempts || n.Sealed <= now.Add(-Retention).UnixMilli() {
			status := "failed"
			if !usable {
				status = "canceled"
			}
			if _, err = tx.ExecContext(ctx, "UPDATE push_batch SET status=? WHERE id=?", status, n.ID); err != nil {
				return nil, 0, err
			}
			if err = tx.Commit(); err != nil {
				return nil, 0, err
			}
			return nil, ms, nil
		}
	case err == nil || errors.Is(err, sql.ErrNoRows):
		pending := err == nil
		wake := expires
		if pending {
			wake = min(wake, due)
			if mode != "inbox" {
				return nil, wake, nil
			}
			n = Notice{}
		}
		cutoff := now.Add(-Retention).UnixMilli()
		c, err := s.earliest(ctx, tx, token, mode, now)
		if err != nil {
			return nil, 0, err
		}
		if c.due == 0 {
			if consumed {
				return nil, 0, ErrSettled
			}
			return nil, wake, nil
		}
		if ms < c.due {
			return nil, min(c.due, wake), nil
		}
		// Fix membership and the count in one transaction. Only references to
		// currently eligible records can enter the batch.
		var id [20]byte
		rand.Read(id[:])
		n.ID = "evt_" + hex.EncodeToString(id[:])
		n.Sealed = ms
		_, err = tx.ExecContext(ctx, "INSERT INTO push_batch(id,token,sealed,n,bucket) VALUES(?,?,?,0,?)", n.ID, token, ms, c.bucket)
		if err != nil {
			return nil, 0, err
		}
		res, err := tx.ExecContext(ctx, `UPDATE push_ref SET batch=? WHERE seq IN
   (SELECT seq FROM push_visible WHERE token=? AND bucket=? AND batch IS NULL AND arrived>? AND arrived<=? AND muted<=?)`, n.ID, token, c.bucket, cutoff, c.through, now.Unix())
		if err != nil {
			return nil, 0, err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return nil, 0, err
		}
		if count == 0 {
			return nil, expires, nil
		}
		n.Count = int(count)
	default:
		return nil, 0, err
	}
	n.Attempt++
	// Lease the attempt across process crashes or a lost IPC response. The
	// webhook HTTP timeout is 8s. A stale completion cannot ack a newer lease.
	_, err = tx.ExecContext(ctx, "UPDATE push_batch SET n=?,attempts=?,due=? WHERE id=?", n.Count, n.Attempt, now.Add(25*time.Second).UnixMilli(), n.ID)
	if err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return &n, 0, nil
}

func (s *Store) Next(ctx context.Context, token string) (*Notice, error) {
	for {
		s.mu.Lock()
		changed := s.changed
		s.mu.Unlock()
		n, due, err := s.claim(ctx, token)
		if err != nil || n != nil {
			return n, err
		}
		timer := time.NewTimer(time.UnixMilli(due).Sub(s.now()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Revalidate after the private wait, immediately before sending. A delayed
// response or a lost lease must never turn into a second free-standing event.
func (s *Store) CanSend(ctx context.Context, r Request) (bool, error) {
	now := s.now()
	if !ValidToken(r.Token) || !ValidBatch(r.Batch) || s.paused.Load() || s.offlineUntil.Load() > now.UnixMilli() {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM push_batch b JOIN push_watch w ON w.token=b.token
 WHERE b.token=? AND b.id=? AND b.status='pending' AND b.attempts=? AND b.due>? AND w.expires>?
 AND b.sealed>? AND EXISTS(SELECT 1 FROM push_visible f WHERE f.batch=b.id AND f.token=w.token AND f.muted<=?))`, r.Token, r.Batch, r.Attempt, now.UnixMilli(), now.UnixMilli(), now.Add(-Retention).UnixMilli(), now.Unix()).Scan(&ok)
	return ok, err
}

func (s *Store) Finish(ctx context.Context, r Request) error {
	if !ValidToken(r.Token) || !ValidBatch(r.Batch) || r.Attempt < 1 || r.Attempt > MaxAttempts {
		return ErrScope
	}
	status := "failed"
	var due int64
	switch code := r.Code; {
	case code >= 200 && code < 300:
		status = "accepted"
	case code == 401 || code == 403 || code == 410:
		return s.Forget(ctx, r.Token)
	case (code == 0 || code == 408 || code == 429 || code >= 500) && r.Attempt < MaxAttempts:
		status = "pending"
		delay := 5 * time.Second << (r.Attempt - 1)
		due = s.now().Add(delay + randv2.N(delay/4)).UnixMilli()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE push_batch SET status=?,due=? WHERE id=? AND token=? AND status='pending' AND attempts=?`, status, due, r.Batch, r.Token, r.Attempt)
	if err == nil {
		s.Wake()
	}
	return err
}
