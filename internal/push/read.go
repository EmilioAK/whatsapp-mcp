package push

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
)

const pageSize = 6
const textLimit = 320

// Offset 0 means the next page after seq. A positive offset continues
// one long text at its original revision. Bind both kinds of cursor to the
// random, private lease token and this single immutable batch.
type cursor struct{ seq, offset, revision int64 }

func cursorMAC(token, batch string, buf []byte) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("whatsapp.batch.v1/" + batch))
	mac.Write(buf)
	return mac.Sum(nil)[:16]
}
func (c cursor) encode(token, batch string) string {
	buf := binary.BigEndian.AppendUint64(nil, uint64(c.seq))
	buf = binary.BigEndian.AppendUint64(buf, uint64(c.offset))
	buf = binary.BigEndian.AppendUint64(buf, uint64(c.revision))
	return base64.RawURLEncoding.EncodeToString(append(buf, cursorMAC(token, batch, buf)...))
}
func decode(token, batch, raw string) (cursor, error) {
	if raw == "" {
		return cursor{}, nil
	}
	if len(raw) != base64.RawURLEncoding.EncodedLen(40) {
		return cursor{}, ErrUnavailable
	}
	buf, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(buf) != 40 || !hmac.Equal(buf[24:], cursorMAC(token, batch, buf[:24])) {
		return cursor{}, ErrUnavailable
	}
	return cursor{int64(binary.BigEndian.Uint64(buf)), int64(binary.BigEndian.Uint64(buf[8:])), int64(binary.BigEndian.Uint64(buf[16:]))}, nil
}

// Read is non-destructive. Reading the same batch does not mark WhatsApp
// messages read, change their retention, or grant access to adjacent items.
func (s *Store) Read(ctx context.Context, in ReadInput) (Page, string, error) {
	empty := Page{Items: []Item{}}
	if !ValidBatch(in.BatchID) || s.paused.Load() {
		return empty, "", ErrUnavailable
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, "", err
	}
	defer tx.Rollback()
	now := s.now()
	var token string
	err = tx.QueryRowContext(ctx, `SELECT b.token FROM push_batch b JOIN push_watch w ON w.token=b.token
 WHERE b.id=? AND w.expires>? AND b.sealed>? AND b.status IN ('pending','accepted') AND b.attempts>0`,
		in.BatchID, now.UnixMilli(), now.Add(-Retention).UnixMilli()).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, "", ErrUnavailable
	}
	if err != nil {
		return empty, "", err
	}
	c, err := decode(token, in.BatchID, in.PageToken)
	if err != nil {
		return empty, "", err
	}
	// Scope first. Only the inbox mode gets chat context, captions, poll
	// questions and already available voice transcripts. This path never
	// requests media, runs transcription, or fetches adjacent messages.
	rows, err := tx.QueryContext(ctx, `WITH items AS (
 SELECT f.seq,r.id,r.chat,r.sent,r.kind,r.sender,f.bucket<>'' inbox,f.mentioned,f.replied,
 CASE WHEN v.state='done' THEN -v.updated-1 ELSE r.revision END revision,
 CASE WHEN r.kind='text' THEN 'text'
      WHEN f.bucket='' THEN ''
      WHEN r.kind='poll' THEN 'poll'
      WHEN r.kind IN ('image','video','document') AND r.body<>'['||r.kind||']' THEN 'caption'
      WHEN v.state='done' THEN 'machineTranscript' ELSE '' END source,
 CASE WHEN v.state='done' THEN v.transcript ELSE r.body END body
 FROM push_visible f JOIN records r ON r.id=f.record
 LEFT JOIN voice_notes v ON f.bucket<>'' AND r.kind='audio' AND v.record=r.id
 WHERE f.batch=? AND f.token=? AND f.muted<=?
 AND ((?=0 AND f.seq>?) OR (?>0 AND f.seq=?))
 ORDER BY f.seq LIMIT ?)
 SELECT i.seq,i.id,i.chat,i.sent,i.kind,i.revision,
 CASE WHEN i.source<>'' THEN substr(i.body,?,?) ELSE '' END,
 i.source<>'' AND length(i.body)>?, i.inbox,i.source,
 coalesce(a.type,''),substr(coalesce(a.name,''),1,96),substr(coalesce(n.value,''),1,96),
 coalesce(st.muted_until,0)>?,coalesce(st.archived,0),i.mentioned,i.replied,
 i.inbox AND EXISTS(SELECT 1 FROM records later WHERE later.chat=i.chat AND later.mine=1 AND later.kind<>'reaction'
   AND later.sent>=i.sent AND (later.sent>i.sent OR later.id>i.id))
 FROM items i
 LEFT JOIN chats a ON i.inbox AND a.id=i.chat
 LEFT JOIN chat_state st ON i.inbox AND st.chat=i.chat
 LEFT JOIN names n ON a.type='group' AND n.addr=i.sender
 WHERE ?=0 OR (i.source<>'' AND i.revision=?)
 ORDER BY i.seq`,
		in.BatchID, token, now.Unix(), c.offset, c.seq, c.offset, c.seq, pageSize+1,
		c.offset+1, textLimit, c.offset+textLimit, now.Unix(), c.offset, c.revision)
	if err != nil {
		return empty, "", err
	}
	defer rows.Close()
	page := Page{Items: make([]Item, 0, pageSize)}
	var last int64
	for rows.Next() {
		if len(page.Items) == pageSize {
			page.Next = cursor{seq: last}.encode(token, in.BatchID)
			break
		}
		var item Item
		var revision int64
		var clipped, inbox bool
		var details InboxContext
		if err = rows.Scan(&last, &item.ID, &item.Chat, &item.At, &item.Kind, &revision, &item.Text, &clipped, &inbox,
			&details.TextSource, &details.ChatType, &details.ChatName, &details.Sender, &details.Muted, &details.Archived,
			&details.MentionsYou, &details.RepliesToYou, &details.YouSentSince); err != nil {
			return empty, "", err
		}
		if inbox {
			item.Context = &details
		}
		if clipped {
			item.MoreText = cursor{last, c.offset + textLimit, revision}.encode(token, in.BatchID)
		}
		page.Items = append(page.Items, item)
	}
	if err = rows.Close(); err != nil {
		return empty, "", err
	}
	if err = rows.Err(); err != nil {
		return empty, "", err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE push_batch SET accessed=1 WHERE id=? AND accessed=0", in.BatchID); err != nil {
		return empty, "", err
	}
	if err = tx.Commit(); err != nil {
		return empty, "", err
	}
	return page, token, nil
}
