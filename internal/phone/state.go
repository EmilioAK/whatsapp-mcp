package phone

import (
	"context"
	"database/sql"
	"time"

	hs "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func unixSeconds(x int64) int64 {
	if x > 99999999999 {
		x /= 1000
	}
	return max(x, 0)
}

func (b *Batch) state(chat string) {
	b.exec("INSERT OR IGNORE INTO chat_state(chat) SELECT id FROM chats WHERE id=? AND deny=0", chat)
}

func (b *Batch) setting(chat, kind string, flag bool, until int64, changed int64) {
	b.state(chat)
	switch kind {
	case "pin":
		b.exec("UPDATE chat_state SET pinned=?,pin_updated=? WHERE chat=? AND pin_updated<=?", flag, changed, chat, changed)
	case "archive":
		b.exec("UPDATE chat_state SET archived=?,archive_updated=? WHERE chat=? AND archive_updated<=?", flag, changed, chat, changed)
	case "mute":
		if !flag {
			until = 0
		} else if until <= 0 {
			until = store.MutedForever.Unix()
		} else {
			until = unixSeconds(until)
		}
		b.exec("UPDATE chat_state SET muted_until=?,mute_updated=? WHERE chat=? AND mute_updated<=?", until, changed, chat, changed)
	}
}

func (b *Batch) mark(chat string, read bool, last, changed int64) {
	b.state(chat)
	last = unixSeconds(last)
	if last == 0 {
		last = unixSeconds(changed)
	}
	if read {
		b.exec(`DELETE FROM unread_messages WHERE chat=? AND record IN
   (SELECT id FROM records WHERE chat=? AND sent<=?)`, chat, chat, time.Unix(last, 0).UTC().Format(time.RFC3339))
	}
	b.exec(`UPDATE chat_state SET marked=CASE WHEN read_updated<=? THEN ? ELSE marked END,
  read_updated=max(read_updated,?),read_through=max(read_through,?),unread_known=max(unread_known,?)
  WHERE chat=?`, changed, !read, changed, map[bool]int64{true: last}[read], read, chat)
}

func (b *Batch) historyState(id string, c *hs.Conversation) {
	// ON_DEMAND is used to recover file metadata. It must not move read cursors
	// or reset current pin/archive/mute flags when replaying old history.
	t := unixSeconds(int64(max(c.GetLastMsgTimestamp(), c.GetConversationTimestamp())))
	if t == 0 {
		for _, h := range c.GetMessages() {
			t = max(t, unixSeconds(int64(h.GetMessage().GetMessageTimestamp())))
		}
	}
	if c.Pinned != nil {
		b.setting(id, "pin", c.GetPinned() != 0, 0, t*1000)
	}
	if c.Archived != nil {
		b.setting(id, "archive", c.GetArchived(), 0, t*1000)
	}
	if c.MuteEndTime != nil {
		b.setting(id, "mute", c.GetMuteEndTime() != 0, int64(c.GetMuteEndTime()), t*1000)
	}
	if c.UnreadCount == nil && c.MarkedAsUnread == nil {
		return
	}
	b.state(id)
	var prior int64
	if err := b.tx.QueryRow("SELECT read_updated FROM chat_state WHERE chat=?", id).Scan(&prior); err != nil || prior > t*1000 {
		return
	}
	last := time.Unix(t, 0).UTC().Format(time.RFC3339)
	b.exec(`DELETE FROM unread_messages WHERE chat=? AND record IN
  (SELECT id FROM records WHERE chat=? AND sent<=?)`, id, id, last)
	b.exec(`INSERT OR IGNORE INTO unread_messages(record,chat)
 SELECT id,chat FROM records WHERE chat=? AND sent<=? AND mine=0 AND kind!='reaction'
 ORDER BY sent DESC,id DESC LIMIT ?`, id, last, c.GetUnreadCount())
	b.exec(`UPDATE chat_state SET marked=?,read_updated=?,unread_known=
 ((SELECT count(*) FROM unread_messages WHERE chat=?)>=?) WHERE chat=?`,
		c.GetMarkedAsUnread(), t*1000, id, c.GetUnreadCount(), id)
}

func (b *Batch) incoming(r entry, mentions []string) {
	if r.mine || r.kind == "reaction" || r.revision != 0 {
		return
	}
	b.state(r.chat)
	if b.push != nil && b.liveSelf != nil && b.err == nil {
		mentioned := false
		for _, raw := range mentions {
			if b.liveSelf(jid(raw)) {
				mentioned = true
				break
			}
		}
		var added bool
		added, b.err = b.push.Enqueue(b.tx, r.chat, r.mid, mentioned)
		b.queued = b.queued || added
	}
	b.exec(`INSERT OR IGNORE INTO unread_messages(record,chat)
 SELECT r.id,r.chat FROM records r JOIN chat_state s ON s.chat=r.chat
 WHERE r.chat=? AND r.mid=? AND s.read_through<?`, r.chat, r.mid, r.sent.Unix())
}

func (a *Bridge) seedSettings(ctx context.Context) error {
	if a.Client.Store.ChatSettings == nil {
		return nil
	}
	rows, err := a.DB.QueryContext(ctx, `SELECT a.chat,a.addr FROM aliases a JOIN chats c ON c.id=a.chat AND c.deny=0
 LEFT JOIN chat_state s ON s.chat=c.id WHERE s.chat IS NULL OR min(s.pin_updated,s.archive_updated,s.mute_updated)=0
 ORDER BY a.chat,(c.addr=a.addr)`)
	if err != nil {
		return err
	}
	type item struct{ chat, addr string }
	var list []item
	for rows.Next() {
		var v item
		if err = rows.Scan(&v.chat, &v.addr); err != nil {
			rows.Close()
			return err
		}
		list = append(list, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	values := make(map[string]types.LocalChatSettings)
	for _, v := range list {
		s, err := a.Client.Store.ChatSettings.GetChatSettings(ctx, jid(v.addr))
		if err != nil {
			return err
		}
		if s.Found {
			values[v.chat] = s
		}
	}
	if len(values) == 0 {
		return nil
	}
	return a.Write(ctx, func(b *Batch) {
		for id, v := range values {
			b.setting(id, "pin", v.Pinned, 0, 0)
			b.setting(id, "archive", v.Archived, 0, 0)
			b.setting(id, "mute", !v.MutedUntil.IsZero(), v.MutedUntil.Unix(), 0)
		}
	})
}

func (b *Batch) status(id int64, rank int) {
	if id == 0 || rank < 2 || rank > 5 {
		return
	}
	b.exec(`INSERT INTO receipt_status(record,status) VALUES(?,?)
 ON CONFLICT(record) DO UPDATE SET status=max(status,excluded.status)`, id, rank)
}

func (b *Batch) receipt(id int64, user types.JID, d, r, p int64) {
	if id == 0 || !valid(user) || user.Server == types.GroupServer {
		return
	}
	d, r, p = unixSeconds(d), unixSeconds(r), unixSeconds(p)
	switch {
	case p > 0:
		b.status(id, 5)
	case r > 0:
		b.status(id, 4)
	case d > 0:
		b.status(id, 3)
	default:
		return
	}
	// Record only observed timestamps. A read implies delivery, but does not
	// tell us the time of delivery. Preserve the earliest actual observation.
	b.exec(`INSERT INTO receipts(record,participant,delivered,read_at,played) VALUES(?,?,?,?,?)
 ON CONFLICT(record,participant) DO UPDATE SET
 delivered=coalesce(min(nullif(delivered,0),nullif(excluded.delivered,0)),max(delivered,excluded.delivered)),
 read_at=coalesce(min(nullif(read_at,0),nullif(excluded.read_at,0)),max(read_at,excluded.read_at)),
 played=coalesce(min(nullif(played,0),nullif(excluded.played,0)),max(played,excluded.played))`,
		id, user.ToNonAD().String(), d, r, p)
}

func (a *Bridge) handleReceipts(ctx context.Context, b *Batch, e *events.Receipt) {
	if !valid(e.Chat) || e.Timestamp.IsZero() || len(e.MessageIDs) == 0 {
		return
	}
	id := a.channel(ctx, b, e.Chat, types.EmptyJID, "")
	if id == "" {
		return
	}
	var d, r, p int64
	switch e.Type {
	case types.ReceiptTypeDelivered:
		d = e.Timestamp.Unix()
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf:
		r = e.Timestamp.Unix()
	case types.ReceiptTypePlayed, types.ReceiptTypePlayedSelf:
		p = e.Timestamp.Unix()
	default:
		return
	}
	mine := e.IsFromMe || a.isSelf(e.Sender) || e.Type == types.ReceiptTypeReadSelf || e.Type == types.ReceiptTypePlayedSelf
	var last int64
	for _, mid := range e.MessageIDs {
		var rec, ts int64
		err := b.tx.QueryRow("SELECT id,unixepoch(sent) FROM records WHERE chat=? AND mid=? AND mine=?", id, mid, !mine).Scan(&rec, &ts)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			b.err = err
			return
		}
		if mine {
			if r > 0 || p > 0 {
				last = max(last, ts)
			}
		} else {
			who := e.Sender
			if e.Chat.Server != types.GroupServer {
				who = e.Chat
			}
			b.receipt(rec, who, d, r, p)
		}
	}
	if last > 0 {
		b.mark(id, true, last, e.Timestamp.UnixMilli())
	}
}

func (b *Batch) applied(chat, action string, last time.Time) {
	now := time.Now().UnixMilli()
	switch action {
	case "archive", "unarchive":
		b.setting(chat, "archive", action == "archive", 0, now)
	case "pin", "unpin":
		b.setting(chat, "pin", action == "pin", 0, now)
	case "mute", "unmute":
		b.setting(chat, "mute", action == "mute", 0, now)
	case "mark_read", "mark_unread":
		b.mark(chat, action == "mark_read", last.Unix(), now)
	}
}
