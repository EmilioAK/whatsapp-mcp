package phone

import (
	"context"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	hs "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Bridge is the only owner of the linked device. No protobufs, JIDs, media
// keys, contact databases or credentials are passed into JavaScript.
type Bridge struct {
	*Index
	Client *whatsmeow.Client
}

func jid(s string) types.JID { j, _ := types.ParseJID(s); return j.ToNonAD() }
func (a *Bridge) isSelf(j types.JID) bool {
	return same(j, a.Client.Store.GetJID()) || same(j, a.Client.Store.GetLID())
}

func (a *Bridge) channel(ctx context.Context, b *Batch, j, alt types.JID, label string) string {
	if !valid(j) {
		return ""
	}
	if id := b.chat[j.ToNonAD().String()]; id != "" {
		return id
	}
	if j.Server != types.GroupServer && !valid(alt) && a.Client.Store.LIDs != nil {
		alt, _ = a.Client.Store.GetAltJID(ctx, j.ToNonAD())
	}
	return b.channel(j, alt, label, a.isSelf(j) || (j.Server != types.GroupServer && a.isSelf(alt)))
}

func (a *Bridge) Refresh(ctx context.Context) error {
	contacts, _ := a.Client.Store.Contacts.GetAllContacts(ctx)
	err := a.Write(ctx, func(b *Batch) {
		for j, c := range contacts {
			if s := first(c.FullName, c.FirstName, c.BusinessName); s != "" {
				b.name(j, s, 3)
			} else {
				b.name(j, c.PushName, 1)
			}
		}
	})
	if err != nil {
		return err
	}
	if err = a.seedSettings(ctx); err != nil {
		return err
	}
	groups, err := a.Client.GetJoinedGroups(ctx)
	if err != nil {
		return err
	}
	return a.Write(ctx, func(b *Batch) {
		for _, g := range groups {
			a.saveGroup(ctx, b, g)
		}
	})
}

func (a *Bridge) Handle(ctx context.Context, event any) error {
	var f func(*Batch)
	chat := func(b *Batch, j types.JID) string { return a.channel(ctx, b, j, types.EmptyJID, "") }
	switch e := event.(type) {
	case *events.MediaRetry:
		return a.renewed(ctx, e)
	case *events.HistorySync:
		f = func(b *Batch) {
			for _, p := range e.Data.GetPushnames() {
				b.name(jid(p.GetID()), p.GetPushname(), 1)
			}
			for _, c := range e.Data.GetConversations() {
				j := jid(c.GetID())
				if !valid(j) {
					continue
				}
				alt := jid(c.GetPnJID())
				if j.Server == types.DefaultUserServer {
					alt = jid(c.GetLidJID())
				}
				label := first(c.GetDisplayName(), c.GetName())
				id := a.channel(ctx, b, j, alt, label)
				if c.GetLocked() || c.GetLimitSharing() || c.GetEphemeralExpiration() != 0 || c.GetAfterReadDuration() != 0 {
					b.block(id)
					continue
				}
				b.name(j, label, 2)
				for _, h := range c.GetMessages() {
					if h.GetMessage() == nil {
						continue
					}
					m, err := a.Client.ParseWebMessage(j, h.GetMessage())
					if err == nil {
						if m.Message.GetPollUpdateMessage() != nil {
							a.receivedVote(ctx, b, id, m)
						} else {
							b.message(id, m)
						}
					}
					if b.err != nil {
						return
					}
				}
				if e.Data.GetSyncType() != hs.HistorySync_ON_DEMAND && e.Data.GetSyncType() != hs.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND {
					b.historyState(id, c)
				}
			}
		}
	case *events.Message:
		f = func(b *Batch) {
			// A positive live marker keeps both history sync and local sends out
			// of the notification path even if library metadata changes.
			b.liveSelf = a.isSelf
			i := e.Info
			alt := i.SenderAlt
			if i.IsFromMe {
				alt = i.RecipientAlt
			}
			id := a.channel(ctx, b, i.Chat, alt, "")
			if id == "" {
				return
			}
			if !i.IsFromMe {
				b.name(i.Sender, i.PushName, 1)
				b.name(i.SenderAlt, i.PushName, 1)
			}
			if e.Message.GetPollUpdateMessage() != nil {
				a.receivedVote(ctx, b, id, e)
			} else {
				b.message(id, e)
			}
		}
	case *events.Contact:
		f = func(b *Batch) {
			name := first(e.Action.GetFullName(), e.Action.GetFirstName())
			b.name(e.JID, name, 3)
			if a.Client.Store.LIDs != nil {
				alt, _ := a.Client.Store.GetAltJID(ctx, e.JID)
				b.name(alt, name, 3)
			}
		}
	case *events.PushName:
		f = func(b *Batch) { b.name(e.JID, e.NewPushName, 1); b.name(e.JIDAlt, e.NewPushName, 1) }
	case *events.GroupInfo:
		f = func(b *Batch) { a.groupChanged(ctx, b, e) }
	case *events.JoinedGroup:
		f = func(b *Batch) { a.saveGroup(ctx, b, &e.GroupInfo) }
	case *events.Pin:
		f = func(b *Batch) {
			b.setting(chat(b, e.JID), "pin", e.Action.GetPinned(), 0, max(e.Timestamp.UnixMilli(), 0))
		}
	case *events.Archive:
		f = func(b *Batch) {
			b.setting(chat(b, e.JID), "archive", e.Action.GetArchived(), 0, max(e.Timestamp.UnixMilli(), 0))
		}
	case *events.Mute:
		f = func(b *Batch) {
			b.setting(chat(b, e.JID), "mute", e.Action.GetMuted(), e.Action.GetMuteEndTimestamp(), max(e.Timestamp.UnixMilli(), 0))
		}
	case *events.MarkChatAsRead:
		f = func(b *Batch) {
			b.mark(chat(b, e.JID), e.Action.GetRead(), e.Action.GetMessageRange().GetLastMessageTimestamp(), max(e.Timestamp.UnixMilli(), 0))
		}
	case *events.Receipt:
		f = func(b *Batch) { a.handleReceipts(ctx, b, e) }
	case *events.DeleteForMe:
		f = func(b *Batch) { b.remove(chat(b, e.ChatJID), e.MessageID) }
	case *events.DeleteChat:
		f = func(b *Batch) { b.clear(chat(b, e.JID), e.Timestamp) }
	case *events.ClearChat:
		f = func(b *Batch) { b.clear(chat(b, e.JID), e.Timestamp) }
	case *events.AppState:
		if len(e.Index) < 2 || !e.GetLockChatAction().GetLocked() {
			return nil
		}
		f = func(b *Batch) { b.block(chat(b, jid(e.Index[1]))) }
	default:
		return nil
	}
	return a.Write(ctx, f)
}

func (b *Batch) message(id string, e *events.Message) {
	i, m := e.Info, e.Message
	if m == nil || id == "" || i.ID == "" {
		return
	}
	if e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension ||
		e.SourceWebMsg.GetEphemeralDuration() != 0 || e.SourceWebMsg.GetEphemeralExpirationTimestamp() != 0 {
		return
	}
	r := entry{chat: id, mid: i.ID, sender: i.Sender.ToNonAD().String(), kind: "text", sent: i.Timestamp, mine: i.IsFromMe}
	if e.IsEdit {
		r.revision = i.Timestamp.UnixMilli()
	}
	if p := m.GetProtocolMessage(); p != nil {
		if p.GetLimitSharing().GetSharingLimited() || p.GetEphemeralExpiration() != 0 || p.GetAfterReadDuration() != 0 {
			b.block(id)
			return
		}
		switch p.GetType() {
		case e2e.ProtocolMessage_REVOKE:
			b.remove(id, p.GetKey().GetID())
			return
		case e2e.ProtocolMessage_MESSAGE_EDIT:
			r.mid = p.GetKey().GetID()
			m = p.GetEditedMessage()
			r.revision = max(p.GetTimestampMS(), i.Timestamp.UnixMilli())
		default:
			return
		}
	}
	meta := m.GetMessageContextInfo()
	if meta.GetLimitSharing().GetSharingLimited() || meta.GetLimitSharingV2().GetSharingLimited() || m.GetLimitSharingMessage() != nil {
		b.block(id)
		return
	}
	if m.GetExtendedTextMessage().GetViewOnce() || m.GetImageMessage().GetViewOnce() || m.GetVideoMessage().GetViewOnce() || m.GetAudioMessage().GetViewOnce() {
		return
	}
	var ci *e2e.ContextInfo
	var details link.Details
	switch {
	case m.GetConversation() != "":
		r.text = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		v := m.GetExtendedTextMessage()
		r.text, ci = v.GetText(), v.GetContextInfo()
	case m.GetImageMessage() != nil:
		v := m.GetImageMessage()
		r.kind, r.text, ci = "image", v.GetCaption(), v.GetContextInfo()
	case m.GetVideoMessage() != nil:
		v := m.GetVideoMessage()
		r.kind, r.text, ci = "video", v.GetCaption(), v.GetContextInfo()
		details.Seconds = v.GetSeconds()
	case m.GetDocumentMessage() != nil:
		v := m.GetDocumentMessage()
		r.kind, r.text, ci = "document", v.GetCaption(), v.GetContextInfo()
	case m.GetAudioMessage() != nil:
		r.kind, ci = "audio", m.GetAudioMessage().GetContextInfo()
		details.Voice = m.GetAudioMessage().GetPTT()
		details.Seconds = m.GetAudioMessage().GetSeconds()
	case m.GetStickerMessage() != nil:
		r.kind, ci = "sticker", m.GetStickerMessage().GetContextInfo()
	case m.GetReactionMessage() != nil:
		v := m.GetReactionMessage()
		r.reaction(v.GetKey().GetID(), v.GetText(), v.GetSenderTimestampMS())
	default:
		var ok bool
		ci, ok = richRecord(&r, &details, m)
		if !ok {
			return
		}
	}
	if ci.GetExpiration() != 0 || ci.GetAfterReadDuration() != 0 {
		return
	}
	if r.kind != "reaction" {
		r.ref = ci.GetStanzaID()
		if r.kind != "text" && r.text == "" {
			r.text = "[" + r.kind + "]"
		}
	}
	changed := b.put(r)
	if changed && e.SourceWebMsg == nil && e.UnavailableRequestID == "" {
		b.incoming(r, ci.GetMentionedJID())
	}
	b.retainMedia(r, m)
	details.Forwarded = ci.GetIsForwarded()
	if details.Location != nil || details.Contacts != nil || details.Poll != nil || details.Voice || details.Seconds > 0 || details.Forwarded {
		b.detail(r, details, e)
	}
	if r.mine && r.kind != "reaction" {
		rec := b.recordID(r)
		b.status(rec, int(e.SourceWebMsg.GetStatus()))
		for _, u := range e.SourceWebMsg.GetUserReceipt() {
			b.receipt(rec, jid(u.GetUserJID()), u.GetReceiptTimestamp(), u.GetReadTimestamp(), u.GetPlayedTimestamp())
		}
	}
}
func (r *entry) reaction(ref, text string, at int64) {
	r.kind = "reaction"
	r.ref = ref
	r.text = text
	r.revision = at
	sender := r.sender
	if r.mine {
		sender = "self"
	}
	r.mid = "reaction:" + digest(ref+"/"+sender)
	if at > 0 {
		r.sent = time.UnixMilli(at)
	}
}
