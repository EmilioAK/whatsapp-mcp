package push

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// All references live in the per-device archive. No content or callback
// credentials are duplicated. The FK on target cancels a quoted-message
// watch when its target is removed. Re-pairing opens a different archive.
const schema = `
CREATE TABLE IF NOT EXISTS push_watch (
 token TEXT PRIMARY KEY, mode TEXT NOT NULL, chat TEXT NOT NULL,
 target INTEGER REFERENCES records(id) ON DELETE CASCADE,
 expires INTEGER NOT NULL, consumed INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS push_target ON push_watch(target);
CREATE TABLE IF NOT EXISTS push_batch (
 id TEXT PRIMARY KEY, token TEXT NOT NULL REFERENCES push_watch(token) ON DELETE CASCADE,
 sealed INTEGER NOT NULL, n INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
 attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL DEFAULT 0,
 accessed INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX IF NOT EXISTS push_pending ON push_batch(token) WHERE status='pending';
CREATE INDEX IF NOT EXISTS push_rate ON push_batch(token,sealed);
CREATE TABLE IF NOT EXISTS push_ref (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 token TEXT NOT NULL REFERENCES push_watch(token) ON DELETE CASCADE,
 record INTEGER NOT NULL REFERENCES records(id) ON DELETE CASCADE,
 arrived INTEGER NOT NULL, batch TEXT REFERENCES push_batch(id) ON DELETE CASCADE,
 UNIQUE(token,record));
CREATE INDEX IF NOT EXISTS push_remove ON push_ref(record);
CREATE INDEX IF NOT EXISTS push_ready ON push_ref(token,batch,seq);
CREATE INDEX IF NOT EXISTS push_members ON push_ref(batch);
CREATE TABLE IF NOT EXISTS push_counter (id INTEGER PRIMARY KEY, expired INTEGER NOT NULL);
INSERT OR IGNORE INTO push_counter VALUES(1,0);

CREATE VIEW IF NOT EXISTS push_allowed AS
 SELECT c.id,c.type,coalesce(s.muted_until,0) muted
 FROM chats c LEFT JOIN chat_state s ON c.id=s.chat
 WHERE c.deny=0 AND c.id<>'self' AND coalesce(s.archived,0)=0;
`

// Upgrade the original 0.6 schema in a single transaction. Existing
// subscriptions and batches keep their empty bucket and original policy.
// Inbox bursts use the opaque chat ID. Ordinary groups share one bucket.
const inboxMigration = `
ALTER TABLE push_ref ADD COLUMN bucket TEXT NOT NULL DEFAULT '';
ALTER TABLE push_ref ADD COLUMN mentioned INTEGER NOT NULL DEFAULT 0;
ALTER TABLE push_ref ADD COLUMN replied INTEGER NOT NULL DEFAULT 0;
ALTER TABLE push_batch ADD COLUMN bucket TEXT NOT NULL DEFAULT '';
DROP INDEX IF EXISTS push_pending;
CREATE UNIQUE INDEX push_pending ON push_batch(token,bucket) WHERE status='pending';
CREATE INDEX push_budget ON push_batch(token,bucket,sealed);
CREATE INDEX push_waiting ON push_ref(token,bucket,arrived) WHERE batch IS NULL;

DROP VIEW IF EXISTS push_visible;
CREATE VIEW push_visible AS
 SELECT f.seq,f.token,f.record,f.arrived,f.batch,f.bucket,f.mentioned,f.replied,
 CASE WHEN w.mode='inbox' THEN 0 ELSE coalesce(s.muted_until,0) END muted
 FROM push_ref f JOIN records r ON r.id=f.record
 JOIN chats c ON c.id=r.chat JOIN push_watch w ON w.token=f.token
 LEFT JOIN chat_state s ON s.chat=c.id
 WHERE r.mine=0 AND r.kind<>'reaction' AND c.deny=0 AND c.id<>'self'
 AND ((w.mode='inbox' AND c.type IN ('direct','group') AND
       (f.bucket=c.id OR (f.bucket='groups' AND c.type='group')))
   OR (f.bucket='' AND coalesce(s.archived,0)=0 AND
       (w.chat=r.chat OR (w.mode='hourly' AND c.type='direct'))));
DROP TRIGGER IF EXISTS push_hide;
CREATE TRIGGER push_hide AFTER UPDATE OF archived,muted_until ON chat_state
 WHEN (new.archived=1 OR new.muted_until>unixepoch())
 AND (old.archived<>new.archived OR old.muted_until<>new.muted_until)
 AND EXISTS(SELECT 1 FROM push_ref) BEGIN
 DELETE FROM push_ref WHERE bucket='' AND record IN (SELECT id FROM records WHERE chat=new.chat);
END;
DROP TRIGGER IF EXISTS push_locked;
CREATE TRIGGER push_locked AFTER UPDATE OF deny ON chats WHEN new.deny=1 BEGIN
 DELETE FROM push_watch WHERE chat=new.id;
 DELETE FROM push_ref WHERE record IN (SELECT id FROM records WHERE chat=new.id);
END;
`

type Store struct {
	db           *sql.DB
	now          func() time.Time
	mu           sync.Mutex
	changed      chan struct{}
	paused       atomic.Bool
	offlineUntil atomic.Int64
	catchThrough atomic.Int64
}

func Open(ctx context.Context, db *sql.DB, now func() time.Time) (*Store, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	var migrated bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('push_ref') WHERE name='bucket')").Scan(&migrated); err != nil {
		return nil, err
	}
	if !migrated {
		if _, err = tx.ExecContext(ctx, inboxMigration); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Store{db: db, now: now, changed: make(chan struct{})}, nil
}

// A broadcast (never a blocking queue) wakes all in-process waiters. Durable
// state and timers, not the signal, determine whether anything is delivered.
func (s *Store) Wake() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}
func (s *Store) Pause(v bool) {
	if !v && s.paused.Load() {
		s.catchThrough.Store(s.now().UnixMilli())
	}
	s.paused.Store(v)
	s.Wake()
}
func (s *Store) OfflineSync(active bool) {
	var until int64
	if active {
		until = s.now().Add(2 * time.Minute).UnixMilli()
	} else {
		s.catchThrough.Store(s.now().UnixMilli())
	}
	s.offlineUntil.Store(until)
	s.Wake()
}

// Enqueue runs inside the ingest transaction after privacy, live-source,
// first-insert, reaction and sender checks. Re-read the parent in this chat
// instead of trusting a quoted name, message body or caller-supplied author.
func (s *Store) Enqueue(tx *sql.Tx, chat, mid string, mentioned bool) (bool, error) {
	if s.paused.Load() {
		return false, nil
	}
	now := s.now()
	// Most incoming messages have no matching watch. Skip the routing
	// queries in the common idle case.
	var scoped, inbox bool
	if err := tx.QueryRow(`SELECT
 EXISTS(SELECT 1 FROM push_watch WHERE consumed=0 AND expires>? AND (chat=? OR mode='hourly')),
 EXISTS(SELECT 1 FROM push_watch WHERE expires>? AND mode='inbox')`, now.UnixMilli(), chat, now.UnixMilli()).Scan(&scoped, &inbox); err != nil {
		return false, err
	}
	// Each explicit subscription is independent. A more focused watch must
	// never steal a DM or a group reply from the whole-inbox task.
	var added bool
	if scoped {
		var err error
		if added, err = enqueueScoped(tx, chat, mid, mentioned, now); err != nil {
			return false, err
		}
	}
	if !inbox {
		return added, nil
	}
	res, err := tx.Exec(`INSERT INTO push_ref(token,record,arrived,bucket,mentioned,replied)
 SELECT w.token,r.id,?,
 CASE WHEN c.type='direct' OR ? OR parent.id IS NOT NULL THEN r.chat ELSE 'groups' END,
 ?,parent.id IS NOT NULL
 FROM records r JOIN chats c ON c.id=r.chat JOIN push_watch w ON w.mode='inbox'
 LEFT JOIN records parent ON parent.chat=r.chat AND parent.mid=r.ref AND parent.mine=1 AND parent.kind<>'reaction'
 WHERE r.chat=? AND r.mid=? AND r.mine=0 AND r.revision=0 AND r.kind<>'reaction'
 AND c.deny=0 AND c.id<>'self' AND c.type IN ('direct','group') AND w.expires>?
 ON CONFLICT(token,record) DO NOTHING`, now.UnixMilli(), mentioned, mentioned, chat, mid, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return added || n > 0, err
}

func enqueueScoped(tx *sql.Tx, chat, mid string, mentioned bool, now time.Time) (bool, error) {
	res, err := tx.Exec(`INSERT INTO push_ref(token,record,arrived)
 SELECT w.token,r.id,? FROM records r JOIN push_allowed a ON a.id=r.chat
 JOIN push_watch w ON w.chat=r.chat
 LEFT JOIN records parent ON parent.chat=r.chat AND parent.mid=r.ref AND parent.mine=1
 WHERE r.chat=? AND r.mid=? AND r.mine=0 AND r.revision=0 AND r.kind<>'reaction'
 AND w.expires>? AND a.muted<=? AND w.consumed=0 AND (
 (a.type='direct' AND w.mode IN ('burst','next')) OR
 (a.type='group' AND w.mode='group' AND (? OR parent.id IS NOT NULL)) OR
 (w.mode='reply' AND parent.id=w.target))
 ON CONFLICT(token,record) DO NOTHING`, now.UnixMilli(), chat, mid, now.UnixMilli(), now.Unix(), mentioned)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		_, err = tx.Exec(`UPDATE push_watch SET consumed=1 WHERE mode IN ('next','reply') AND consumed=0
   AND token IN (SELECT f.token FROM push_ref f JOIN records r ON r.id=f.record WHERE r.chat=? AND r.mid=?)`, chat, mid)
		return true, err
	}
	// The hourly inbox excludes items that were already routed to a faster watch.
	res, err = tx.Exec(`INSERT INTO push_ref(token,record,arrived)
 SELECT w.token,r.id,? FROM records r JOIN push_allowed a ON a.id=r.chat
 JOIN push_watch w ON w.mode='hourly'
 WHERE r.chat=? AND r.mid=? AND a.type='direct' AND r.mine=0 AND r.revision=0
 AND r.kind<>'reaction' AND w.expires>? AND a.muted<=?
 AND NOT EXISTS(SELECT 1 FROM push_ref WHERE record=r.id)
 ON CONFLICT(token,record) DO NOTHING`, now.UnixMilli(), chat, mid, now.UnixMilli(), now.Unix())
	if err != nil {
		return false, err
	}
	n, err = res.RowsAffected()
	return n > 0, err
}

func (s *Store) Register(ctx context.Context, r Request, validateOnly bool) error {
	now := s.now()
	if !r.Filter.Valid() || !ValidToken(r.Token) || r.Expires <= now.UnixMilli() || r.Expires > now.Add(Lifetime).UnixMilli() || s.paused.Load() {
		return ErrScope
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	f := r.Filter
	if !f.accountWide() {
		var kind string
		err = tx.QueryRowContext(ctx, `SELECT type FROM push_allowed WHERE id=? AND muted<=?`, f.Chat, now.Unix()).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrScope
		}
		if err != nil {
			return err
		}
		if f.Mode == "group" && kind != "group" || (f.Mode == "next" || f.Mode == "burst") && kind != "direct" {
			return ErrScope
		}
		if f.Mode == "reply" {
			var ok bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM records WHERE chat=? AND id=? AND mine=1 AND kind<>'reaction')`, f.Chat, f.Message).Scan(&ok)
			if err != nil {
				return err
			}
			if !ok {
				return ErrScope
			}
		}
	}
	if r.Refresh {
		var ok bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM push_watch WHERE token=? AND mode=? AND chat=? AND coalesce(target,0)=? AND expires>?)`, r.Token, f.Mode, f.Chat, f.Message, now.UnixMilli()).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return ErrScope
		}
	}
	if validateOnly {
		return nil
	}
	if r.Refresh {
		_, err = tx.ExecContext(ctx, "UPDATE push_watch SET expires=? WHERE token=?", r.Expires, r.Token)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO push_watch(token,mode,chat,target,expires) VALUES(?,?,?,nullif(?,0),?)`, r.Token, f.Mode, f.Chat, f.Message, r.Expires)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.Wake()
	}
	return err
}
func (s *Store) Forget(ctx context.Context, token string) error {
	if !ValidToken(token) {
		return ErrScope
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM push_watch WHERE token=?", token)
	if err == nil {
		s.Wake()
	}
	return err
}

// The credential service supplies its complete registry under the same lock
// as subscribe/unsubscribe. Lost registration responses cannot resurrect a
// canceled subscription. A missing device-side token is never re-created.
func (s *Store) Reconcile(ctx context.Context, tokens []string) ([]string, error) {
	if len(tokens) > MaxWatches {
		return nil, ErrScope
	}
	now := s.now().UnixMilli()
	args := []any{now}
	for _, t := range tokens {
		if !ValidToken(t) {
			return nil, ErrScope
		}
		args = append(args, t)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := "DELETE FROM push_watch WHERE expires<=?"
	if len(tokens) > 0 {
		q += " OR token NOT IN (?" + strings.Repeat(",?", len(tokens)-1) + ")"
	} else {
		q = "DELETE FROM push_watch"
		args = nil
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, token := range tokens {
		var ok bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM push_watch WHERE token=?)", token).Scan(&ok); err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, token)
		}
	}
	if err = tx.Commit(); err == nil && n > 0 {
		s.Wake()
	}
	return missing, err
}

func (s *Store) Cleanup(ctx context.Context) error {
	now := s.now()
	cutoff := now.Add(-Retention).UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A batch remains readable for at most 24 hours from sealing. Unsent
	// references older than a day cannot cause a flood after downtime.
	res, err := tx.ExecContext(ctx, `DELETE FROM push_ref WHERE batch IS NULL AND arrived<=? OR batch IN
 (SELECT id FROM push_batch WHERE sealed<=? AND status='pending')`, cutoff, cutoff)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if _, err = tx.ExecContext(ctx, "UPDATE push_counter SET expired=expired+? WHERE id=1", n); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM push_batch WHERE sealed<=?", cutoff); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM push_watch WHERE expires<=?", now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	now := s.now().UnixMilli()
	var v Stats
	err := s.db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM push_watch WHERE expires>?),
 (SELECT count(*) FROM push_watch WHERE mode='inbox' AND expires>?),
 (SELECT count(*) FROM push_watch WHERE consumed=1 AND expires>?),
 (SELECT count(*) FROM push_ref f LEFT JOIN push_batch b ON f.batch=b.id WHERE f.batch IS NULL OR b.status='pending'),
 count(*) FILTER(WHERE status='accepted'),
 count(*) FILTER(WHERE status='accepted' AND accessed=0),
 count(*) FILTER(WHERE status='pending' AND attempts>1),
 count(*) FILTER(WHERE status='failed'),
 (SELECT max(0,(?-coalesce(min(f.arrived),?))/1000) FROM push_ref f LEFT JOIN push_batch b ON b.id=f.batch WHERE f.batch IS NULL OR b.status='pending'),
 (SELECT expired FROM push_counter WHERE id=1) FROM push_batch`, now, now, now, now, now).
		Scan(&v.Watches, &v.InboxWatches, &v.Settled, &v.Pending, &v.Accepted, &v.Unread, &v.Retrying, &v.Failed, &v.Oldest, &v.Expired)
	return v, err
}
