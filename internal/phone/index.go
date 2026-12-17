// Package phone owns WhatsApp credentials and the only writable archive handle.
package phone

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"example.local/whatsapp-mcp/internal/outbox"
	"example.local/whatsapp-mcp/internal/push"
	"go.mau.fi/whatsmeow/types"
	_ "modernc.org/sqlite"
)

// Keep the WhatsApp device database outside this directory. The reader can
// only open a projection of this account's messages through the archive API.
type Index struct {
	DB     *sql.DB
	Owner  string
	media  *mediaStore
	Outbox *outbox.Store
	Push   *push.Store
}

const schema = `
CREATE TABLE IF NOT EXISTS metadata (owner TEXT PRIMARY KEY, updated TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS chats (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, addr TEXT UNIQUE NOT NULL,
 deny INTEGER NOT NULL DEFAULT 0, cleared INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS aliases (addr TEXT PRIMARY KEY, chat TEXT NOT NULL REFERENCES chats(id));
CREATE INDEX IF NOT EXISTS by_alias_chat ON aliases(chat);
CREATE TABLE IF NOT EXISTS names (addr TEXT PRIMARY KEY, value TEXT NOT NULL, priority INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS tombstones(chat TEXT NOT NULL, mid TEXT NOT NULL, PRIMARY KEY(chat,mid));
CREATE TABLE IF NOT EXISTS records(
 id INTEGER PRIMARY KEY AUTOINCREMENT, chat TEXT NOT NULL REFERENCES chats(id), sent TEXT NOT NULL,
 mine INTEGER NOT NULL, kind TEXT NOT NULL, body TEXT NOT NULL, mid TEXT NOT NULL,
 sender TEXT NOT NULL, ref TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 0, UNIQUE(chat,mid));
CREATE TABLE IF NOT EXISTS attachments(
 record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,
 sealed BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS by_chat ON records(chat,sent DESC,id DESC);
CREATE INDEX IF NOT EXISTS by_date ON records(sent DESC,id DESC);
CREATE INDEX IF NOT EXISTS by_ref ON records(chat,ref);
CREATE VIRTUAL TABLE IF NOT EXISTS idx USING fts5(body,content='records',content_rowid='id');
CREATE TRIGGER IF NOT EXISTS insert_fts AFTER INSERT ON records BEGIN
 INSERT INTO idx(rowid,body) VALUES(new.id,new.body); END;
CREATE TRIGGER IF NOT EXISTS remove_fts AFTER DELETE ON records BEGIN
 INSERT INTO idx(idx,rowid,body) VALUES('delete',old.id,old.body); END;
CREATE TRIGGER IF NOT EXISTS update_fts AFTER UPDATE OF body ON records BEGIN
 INSERT INTO idx(idx,rowid,body) VALUES('delete',old.id,old.body);
 INSERT INTO idx(rowid,body) VALUES(new.id,new.body); END;
CREATE VIEW IF NOT EXISTS messages AS
 SELECT r.id,r.chat,r.sent,r.mine,r.kind,r.body,
 CASE WHEN r.mine THEN 'Me' ELSE COALESCE(n.value,CASE WHEN c.type='direct' THEN c.name ELSE 'Group member' END) END AS sender,
 COALESCE(p.id,0) AS reply FROM records r JOIN chats c ON c.id=r.chat
 LEFT JOIN names n ON n.addr=r.sender LEFT JOIN records p ON p.chat=r.chat AND p.mid=r.ref
 WHERE c.deny=0;
`

func Open(ctx context.Context, dir, owner string) (*Index, error) {
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, owner+".db"), RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=temp_store(memory)&_pragma=secure_delete(1)&_pragma=synchronous(NORMAL)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, schema+voiceSchema+enrichmentSchema); err == nil {
		_, err = db.ExecContext(ctx, "INSERT OR IGNORE INTO metadata(owner) VALUES(?)", owner)
	}
	var ok bool
	if err == nil {
		err = db.QueryRowContext(ctx, "SELECT COUNT(*)=1 AND MIN(owner)=? FROM metadata", owner).Scan(&ok)
	}
	if err != nil || !ok {
		db.Close()
		return nil, fmt.Errorf("open account archive: %w", err)
	}
	return &Index{DB: db, Owner: owner}, nil
}

type Batch struct {
	tx       *sql.Tx
	err      error
	owner    string
	chat     map[string]string
	media    *mediaStore
	push     *push.Store
	liveSelf func(types.JID) bool
	queued   bool
}

func (a *Index) Write(ctx context.Context, f func(*Batch)) error {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b := &Batch{tx: tx, owner: a.Owner, media: a.media, chat: map[string]string{}, push: a.Push}
	f(b)
	b.exec("UPDATE metadata SET updated=?", time.Now().UTC().Format(time.RFC3339))
	if b.err != nil {
		return b.err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if b.queued {
		b.push.Wake()
	}
	return nil
}
func (b *Batch) exec(q string, args ...any) {
	if b.err == nil {
		_, b.err = b.tx.Exec(q, args...)
	}
}
func digest(raw string) string { h := sha256.Sum256([]byte(raw)); return hex.EncodeToString(h[:16]) }
func trim(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", ""))
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}
func first(names ...string) string {
	for _, n := range names {
		if v := trim(n, 160); v != "" {
			return v
		}
	}
	return ""
}
func valid(j types.JID) bool {
	return j.User != "" && (j.Server == types.GroupServer || j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer)
}
func same(j, k types.JID) bool { return valid(j) && j.ToNonAD() == k.ToNonAD() }
func (b *Batch) name(j types.JID, label string, rank int) {
	if !valid(j) || first(label) == "" {
		return
	}
	label = first(label)
	addr := j.ToNonAD().String()
	b.exec(`INSERT INTO names VALUES(?,?,?) ON CONFLICT(addr) DO UPDATE SET value=excluded.value, priority=excluded.priority WHERE excluded.priority>=priority AND (value!=excluded.value OR priority<excluded.priority)`, addr, label, rank)
	b.exec(`UPDATE chats SET name=(SELECT n.value FROM names n JOIN aliases a ON a.addr=n.addr
 WHERE a.chat=chats.id ORDER BY n.priority DESC,n.addr LIMIT 1)
 WHERE id=(SELECT chat FROM aliases WHERE addr=?) AND id!='self'`, addr)
}
func (b *Batch) channel(j, alt types.JID, label string, self bool) string {
	if !valid(j) || b.err != nil {
		return ""
	}
	j = j.ToNonAD()
	alt = alt.ToNonAD()
	addr := j.String()
	if v := b.chat[addr]; v != "" {
		return v
	}
	kind := "direct"
	if j.Server == types.GroupServer {
		kind = "group"
		alt = types.EmptyJID
	}
	if !valid(alt) || alt.Server == j.Server || alt.Server == types.GroupServer {
		alt = types.EmptyJID
	}
	id := ""
	for _, x := range []types.JID{j, alt} {
		if !valid(x) {
			continue
		}
		err := b.tx.QueryRow("SELECT chat FROM aliases WHERE addr=?", x.String()).Scan(&id)
		if err == nil {
			break
		}
		if err != sql.ErrNoRows {
			b.err = err
			return ""
		}
	}
	if self || id == "self" {
		id = "self"
		label = "Message yourself"
	}
	if id == "" {
		id = "w" + digest(b.owner + "/" + addr)[:20]
	}
	if label == "" {
		label = "Contact " + id[1:min(7, len(id))]
		if kind == "group" {
			label = "Group " + id[1:7]
		}
	}
	b.exec(`INSERT OR IGNORE INTO chats(id,name,type,addr) VALUES(?,COALESCE((SELECT value FROM names WHERE addr=?),(SELECT value FROM names WHERE addr=?),?),?,?)`, id, addr, alt.String(), first(label), kind, addr)
	for _, x := range []types.JID{j, alt} {
		if !valid(x) {
			continue
		}
		b.exec("INSERT OR IGNORE INTO aliases VALUES(?,?)", x.String(), id)
		b.chat[x.String()] = id
	}
	return id
}
func (b *Batch) block(id string) {
	b.exec("UPDATE chats SET deny=1 WHERE id=?", id)
	b.exec("DELETE FROM group_info WHERE chat=?", id)
	b.exec("DELETE FROM chat_state WHERE chat=?", id)
	b.exec("DELETE FROM records WHERE chat=?", id)
}
func (b *Batch) clear(id string, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	b.exec("UPDATE chats SET cleared=max(cleared,?) WHERE id=?", at.Unix(), id)
	b.exec("DELETE FROM records WHERE chat=? AND sent<=?", id, at.UTC().Truncate(time.Second).Format(time.RFC3339))
}
func (b *Batch) remove(id, mid string) {
	if id == "" || mid == "" {
		return
	}
	b.exec("INSERT OR IGNORE INTO tombstones VALUES(?,?)", id, mid)
	b.exec("DELETE FROM records WHERE chat=? AND (mid=? OR (kind='reaction' AND ref=?))", id, mid, mid)
}

type entry struct {
	chat, mid, sender, kind, text, ref string
	sent                               time.Time
	mine                               bool
	revision                           int64
}

func (b *Batch) put(r entry) bool {
	if r.chat == "" || r.mid == "" || r.sent.Unix() <= 0 || r.sent.After(time.Now().Add(24*time.Hour)) || r.sender == "" {
		return false
	}
	if r.kind == "reaction" && r.text == "" {
		b.exec("DELETE FROM records WHERE chat=? AND mid=?", r.chat, r.mid)
		return false
	}
	// Edits can shorten a message, so keep its original chronological position.
	if r.text == "" {
		return false
	}
	if b.err != nil {
		return false
	}
	res, err := b.tx.Exec(`INSERT INTO records(chat,sent,mine,kind,body,mid,sender,ref,revision)
 SELECT id,?,?,?,?,?,?,?,? FROM chats WHERE id=? AND deny=0 AND cleared<?
 AND NOT EXISTS(SELECT 1 FROM tombstones WHERE chat=? AND mid=?)
 ON CONFLICT(chat,mid) DO UPDATE SET body=excluded.body,kind=excluded.kind,revision=excluded.revision,
 sent=CASE WHEN records.kind='reaction' THEN excluded.sent ELSE min(records.sent,excluded.sent) END
 WHERE excluded.revision>records.revision AND records.mine=excluded.mine AND (records.mine=1 OR records.sender=excluded.sender)`,
		r.sent.UTC().Truncate(time.Second).Format(time.RFC3339), r.mine, r.kind, trim(r.text, 16384), r.mid, r.sender, r.ref, r.revision, r.chat, r.sent.Unix(), r.chat, r.mid)
	if err != nil {
		b.err = err
		return false
	}
	n, err := res.RowsAffected()
	if err != nil {
		b.err = err
		return false
	}
	return n > 0
}
func (a *Index) Summary(ctx context.Context) (int64, int64, string, error) {
	var chats, count int64
	var last string
	err := a.DB.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM chats WHERE deny=0 AND EXISTS(SELECT 1 FROM records WHERE chat=chats.id)),(SELECT count(*) FROM records),updated FROM metadata").Scan(&chats, &count, &last)
	return chats, count, last, err
}
