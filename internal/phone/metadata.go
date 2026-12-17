package phone

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// Public-to-the-account projections. Do not copy media keys, upload URLs,
// message secrets, vCard blobs, or file contents here. Existing attachment
// descriptors stay encrypted, separate from the searchable labels.
const enrichmentSchema = `
CREATE TABLE IF NOT EXISTS media_renewal (record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,requested INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS recovery_attempts (record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,attempted INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS file_info (
 record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,
 filename TEXT NOT NULL, title TEXT NOT NULL, mime TEXT NOT NULL, bytes INTEGER NOT NULL,
 folded TEXT NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS file_idx USING fts5(filename,title,content='file_info',content_rowid='record');
CREATE TRIGGER IF NOT EXISTS file_add AFTER INSERT ON file_info BEGIN
 INSERT INTO file_idx(rowid,filename,title) VALUES(new.record,new.filename,new.title); END;
CREATE TRIGGER IF NOT EXISTS file_remove AFTER DELETE ON file_info BEGIN
 INSERT INTO file_idx(file_idx,rowid,filename,title) VALUES('delete',old.record,old.filename,old.title); END;
CREATE TRIGGER IF NOT EXISTS file_update AFTER UPDATE OF filename,title ON file_info BEGIN
 INSERT INTO file_idx(file_idx,rowid,filename,title) VALUES('delete',old.record,old.filename,old.title);
 INSERT INTO file_idx(rowid,filename,title) VALUES(new.record,new.filename,new.title); END;

CREATE TABLE IF NOT EXISTS chat_state (
 chat TEXT PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE,
 pinned INTEGER NOT NULL DEFAULT 0, archived INTEGER NOT NULL DEFAULT 0,
 muted_until INTEGER NOT NULL DEFAULT 0, marked INTEGER NOT NULL DEFAULT 0,
 read_through INTEGER NOT NULL DEFAULT 0, unread_known INTEGER NOT NULL DEFAULT 0,
 read_updated INTEGER NOT NULL DEFAULT 0, pin_updated INTEGER NOT NULL DEFAULT 0,
 archive_updated INTEGER NOT NULL DEFAULT 0, mute_updated INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS unread_messages (
 record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,
 chat TEXT NOT NULL REFERENCES chats(id));
CREATE INDEX IF NOT EXISTS unread_by_chat ON unread_messages(chat);
CREATE TABLE IF NOT EXISTS receipt_status (
 record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE, status INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS receipts (
 record INTEGER NOT NULL REFERENCES records(id) ON DELETE CASCADE, participant TEXT NOT NULL,
 delivered INTEGER NOT NULL DEFAULT 0, read_at INTEGER NOT NULL DEFAULT 0, played INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(record,participant));
CREATE TABLE IF NOT EXISTS group_info (
 chat TEXT PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE, description TEXT NOT NULL,
 restricted INTEGER NOT NULL, announcements INTEGER NOT NULL, approval INTEGER NOT NULL,
 admin_add INTEGER NOT NULL, refreshed INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS group_members (
 chat TEXT NOT NULL REFERENCES group_info(chat) ON DELETE CASCADE,
 member TEXT NOT NULL, address TEXT NOT NULL, phone TEXT NOT NULL, lid TEXT NOT NULL,
 label TEXT NOT NULL, role TEXT NOT NULL, self INTEGER NOT NULL,
 PRIMARY KEY(chat,member), UNIQUE(chat,address));
CREATE TABLE IF NOT EXISTS record_details (
 record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE, info TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS poll_ballots (
 record INTEGER NOT NULL REFERENCES records(id) ON DELETE CASCADE, voter TEXT NOT NULL, hash_list TEXT NOT NULL,
 updated INTEGER NOT NULL, PRIMARY KEY(record,voter));

CREATE VIEW IF NOT EXISTS rich_messages AS
 SELECT m.*,COALESCE(f.filename,'') filename,COALESCE(f.title,'') title,COALESCE(f.mime,'') mime,
 COALESCE(f.bytes,0) bytes, COALESCE(s.status,0) receipt,COALESCE(d.info,'') extra, COALESCE(v.state,'') voice_state,
 COALESCE(substr(v.transcript,1,1600),'') transcript, COALESCE(length(v.transcript)>1600,0) voice_truncated
 FROM messages m LEFT JOIN file_info f ON f.record=m.id
 LEFT JOIN receipt_status s ON s.record=m.id LEFT JOIN record_details d ON d.record=m.id LEFT JOIN voice_notes v ON v.record=m.id;`

func (b *Batch) fileInfo(r entry, d descriptor, title string) {
	if b.err != nil || r.chat == "" || r.mid == "" || d.Size > 1<<42 {
		return
	}
	title = cleanLabel(title)
	b.exec(`INSERT INTO file_info(record,filename,title,mime,bytes,folded)
 SELECT id,?,?,?,?,? FROM records WHERE chat=? AND mid=? AND kind=? AND mine=? AND revision<=?
 AND (mine=1 OR sender=? OR EXISTS (SELECT 1 FROM chats c WHERE c.id=records.chat AND c.type='direct'))
 ON CONFLICT(record) DO UPDATE SET filename=excluded.filename,
 title=CASE WHEN excluded.title='' THEN file_info.title ELSE excluded.title END,
 mime=excluded.mime,bytes=excluded.bytes,folded=excluded.folded`,
		d.Name, title, d.MIME, d.Size, strings.ToLower(d.Name), r.chat, r.mid, r.kind, r.mine, r.revision, r.sender)
}

// One-time projection for older installations. Decrypt only descriptors
// that have no projection yet. The decrypted payload never leaves wa-sync.
func (a *Index) ProjectExisting(ctx context.Context) error {
	return a.Write(ctx, func(b *Batch) {
		rows, err := b.tx.QueryContext(ctx, `SELECT r.chat,r.mid,r.kind,r.mine,r.revision,r.sender,a.sealed
   FROM attachments a JOIN records r ON r.id=a.record JOIN chats c ON c.id=r.chat
   LEFT JOIN file_info f ON f.record=r.id WHERE c.deny=0 AND f.record IS NULL`)
		if err != nil {
			b.err = err
			return
		}
		defer rows.Close()
		for rows.Next() {
			var r entry
			var sealed []byte
			if err = rows.Scan(&r.chat, &r.mid, &r.kind, &r.mine, &r.revision, &r.sender, &sealed); err != nil {
				b.err = err
				return
			}
			data, err := a.media.box.Open(nil, nil, sealed, binding(a.Owner, r.chat, r.mid, r.kind))
			var d descriptor
			if err != nil || json.Unmarshal(data, &d) != nil || !d.valid() {
				continue
			}
			b.fileInfo(r, d, "")
			if b.err != nil {
				return
			}
		}
		b.err = rows.Err()
	})
}

func (b *Batch) recordID(r entry) int64 {
	if b.err != nil || r.chat == "" || r.mid == "" {
		return 0
	}
	var id int64
	err := b.tx.QueryRow(`SELECT id FROM records WHERE chat=? AND mid=? AND kind=? AND mine=? AND revision<=?
 AND (mine=1 OR sender=? OR EXISTS (SELECT 1 FROM chats c WHERE c.id=records.chat AND c.type='direct'))`,
		r.chat, r.mid, r.kind, r.mine, r.revision, r.sender).Scan(&id)
	if err != nil && err != sql.ErrNoRows {
		b.err = fmt.Errorf("read record: %w", err)
	}
	return id
}
