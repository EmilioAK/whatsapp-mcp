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
	rows, err := tx.QueryContext(ctx, `SELECT f.seq,r.id,r.chat,r.sent,r.kind,r.revision,
 CASE WHEN r.kind='text' THEN substr(r.body,?,?) ELSE '' END,
 r.kind='text' AND length(r.body)>?
 FROM push_visible f JOIN records r ON r.id=f.record
 WHERE f.batch=? AND f.token=? AND f.muted<=?
 AND ((?=0 AND f.seq>?) OR (?>0 AND f.seq=? AND r.kind='text' AND r.revision=?))
 ORDER BY f.seq LIMIT ?`,
		c.offset+1, textLimit, c.offset+textLimit, in.BatchID, token, now.Unix(), c.offset, c.seq, c.offset, c.seq, c.revision, pageSize+1)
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
		var clipped bool
		if err = rows.Scan(&last, &item.ID, &item.Chat, &item.At, &item.Kind, &revision, &item.Text, &clipped); err != nil {
			return empty, "", err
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
