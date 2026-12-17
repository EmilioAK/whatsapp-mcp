package phone

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var mediaExpired = errors.New("The original media link expired. A verified copy may still be available from the linked phone.")

// The media-retry receipt goes exclusively to our own primary device. A row
// binds the reply to a specific eligible source and limits repeat requests.
func (a *Bridge) requestReupload(ctx context.Context, in link.AttachmentInput, t target, d descriptor) bool {
	chat := jid(t.addr)
	if !valid(chat) || !d.valid() {
		return false
	}
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: jid(t.sender), IsFromMe: t.mine, IsGroup: chat.Server == types.GroupServer}, ID: t.mid}
	info.Timestamp, _ = time.Parse(time.RFC3339, t.sent)
	if info.IsGroup && !valid(info.Sender) {
		return false
	}
	r, e := a.DB.ExecContext(ctx, `INSERT INTO media_renewal(record,requested)
 SELECT r.id,unixepoch() FROM records r JOIN chats c ON c.id=r.chat JOIN attachments a ON a.record=r.id
 WHERE r.chat=? AND r.id=? AND c.deny=0 AND a.sealed=?
 ON CONFLICT(record) DO UPDATE SET requested=excluded.requested WHERE media_renewal.requested<unixepoch()-180`, in.Chat, in.Message, t.sealed)
	if e != nil {
		return false
	}
	n, e := r.RowsAffected()
	if e != nil || n != 1 {
		return false
	}
	c, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return a.Client.SendMediaRetryReceipt(c, &info, d.Key) == nil
}
func (a *Bridge) renewed(ctx context.Context, ev *events.MediaRetry) error {
	if a.media == nil || ev.MessageID == "" || !valid(ev.ChatID) {
		return nil
	}
	var chat, kind string
	var id int64
	var sealed []byte
	err := a.DB.QueryRowContext(ctx, `SELECT r.id,r.chat,r.kind,a.sealed FROM records r JOIN aliases al ON al.chat=r.chat
 JOIN chats c ON c.id=r.chat JOIN media_renewal p ON p.record=r.id JOIN attachments a ON a.record=r.id
 WHERE al.addr=? AND r.mid=? AND r.mine=? AND c.deny=0 AND p.requested>=unixepoch()-600`,
		ev.ChatID.ToNonAD().String(), ev.MessageID, ev.FromMe).Scan(&id, &chat, &kind, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ad := binding(a.Owner, chat, ev.MessageID, kind)
	raw, err := a.media.box.Open(nil, nil, sealed, ad)
	var d descriptor
	if err != nil || json.Unmarshal(raw, &d) != nil || !d.valid() {
		return nil
	}
	if len(ev.IV) != 12 || len(ev.Ciphertext) < 16 || len(ev.Ciphertext) > 64<<10 {
		return nil
	}
	reply, err := whatsmeow.DecryptMediaRetryNotification(ev, d.Key)
	if err != nil || reply.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || reply.GetStanzaID() != "" && reply.GetStanzaID() != ev.MessageID {
		return nil
	}
	d.Path = reply.GetDirectPath()
	if !d.valid() {
		return nil
	}
	raw, err = json.Marshal(d)
	if err != nil {
		return err
	}
	replacement := a.media.box.Seal(nil, nil, raw, ad)
	return a.Write(ctx, func(b *Batch) {
		b.exec("UPDATE attachments SET sealed=? WHERE record=? AND sealed=?", replacement, id, sealed)
		b.exec(`UPDATE voice_notes SET state='queued',due=0,attempts=0 WHERE record=? AND state IN ('queued','unavailable')
   AND EXISTS(SELECT 1 FROM attachments WHERE record=? AND sealed=?)`, id, id, replacement)
	})
}

// A fresh direct path is accepted only for the identical media digest.
func (a *Bridge) waitReupload(ctx context.Context, in link.AttachmentInput, t target, d descriptor) (target, descriptor, error) {
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-timer.C:
			return t, d, mediaExpired
		case <-ctx.Done():
			return t, d, mediaExpired
		case <-tick.C:
		}
		after, err := a.lookup(ctx, in)
		if err != nil || after.mid != t.mid || after.kind != t.kind {
			return t, d, noAttachment
		}
		if bytes.Equal(after.sealed, t.sealed) {
			continue
		}
		raw, e := a.media.box.Open(nil, nil, after.sealed, binding(a.Owner, in.Chat, t.mid, t.kind))
		var fresh descriptor
		if e != nil || json.Unmarshal(raw, &fresh) != nil || !fresh.valid() || fresh.Size != d.Size || !bytes.Equal(fresh.Hash, d.Hash) {
			return t, d, noAttachment
		}
		if fresh.Path != d.Path {
			return after, fresh, nil
		}
	}
}
