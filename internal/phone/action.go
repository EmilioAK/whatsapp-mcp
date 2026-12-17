package phone

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type remote interface {
	Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	BuildPollVote(context.Context, *types.MessageInfo, []string) (*e2e.Message, error)
	SendMessage(context.Context, types.JID, *e2e.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	SendAppState(context.Context, appstate.PatchInfo) error
	SetGroupName(context.Context, types.JID, string) error
	SetGroupDescription(context.Context, types.JID, string) error
	LeaveGroup(context.Context, types.JID) error
	UpdateBlocklist(context.Context, types.JID, events.BlocklistChangeAction, string) (*types.Blocklist, error)
}

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

func (a *Bridge) Apply(ctx context.Context, x link.Action) link.Result {
	return a.apply(ctx, x, a.Client)
}

// Resolve the recipient and all message identifiers server-side. Never accept
// a remote message key, a sender, or a quoted message supplied by the model.
func (a *Bridge) apply(ctx context.Context, x link.Action, wa remote) link.Result {
	return a.checked(ctx, x, wa, nil)
}
func (a *Bridge) ApplyWhile(ctx context.Context, x link.Action, ready func() bool) link.Result {
	return a.checked(ctx, x, a.Client, ready)
}
func (a *Bridge) checked(ctx context.Context, x link.Action, wa remote, ready func() bool) link.Result {
	if ready != nil && !ready() {
		return link.Result{Error: link.Closed.Error()}
	}
	switch x.Action {
	case "send_attachment", "forward", "send_contact", "send_location", "create_poll", "vote", "retract_vote":
		return a.sendRich(ctx, x, wa, sendGuard{ready: ready})
	}
	if extraArgs(x) {
		return link.Result{Error: "Unexpected fields for this action."}
	}
	invalid := link.Result{Error: "Invalid action or target. Use an exact chat ID and a message ID from that chat when required."}
	unknown := link.Result{Error: "WhatsApp did not confirm the action. Check the phone before attempting it again."}
	result := link.Result{OK: true, Action: x.Action}
	needsText, needsMessage, needsLast := false, false, false
	switch x.Action {
	case "send", "rename_group", "describe_group":
		needsText = true
	case "reply", "react", "edit":
		needsMessage = true
		needsText = true
	case "unreact", "revoke", "star", "unstar":
		needsMessage = true
	case "archive", "unarchive", "mark_read", "mark_unread", "delete_chat":
		needsLast = true
	case "mute", "unmute", "pin", "unpin", "leave_group", "block", "unblock":
	default:
		return invalid
	}
	if (x.Chat == "") == (x.Phone == "") || needsMessage != (x.Message > 0) || x.Message < 0 ||
		needsText != (x.Text != "") || (needsText && strings.TrimSpace(x.Text) == "") ||
		strings.ContainsRune(x.Text, 0) || len(x.Text) > 16384 || !utf8.ValidString(x.Text) {
		return invalid
	}
	if x.Action == "react" && (len(x.Text) > 64 || strings.ContainsAny(x.Text, " \r\n\t")) {
		return invalid
	}
	var to types.JID
	if x.Phone != "" || x.Chat == "self" {
		if x.Phone != "" {
			if x.Action != "send" || !e164.MatchString(x.Phone) {
				return invalid
			}
			to = types.NewJID(x.Phone[1:], types.DefaultUserServer)
		} else {
			to = a.Client.Store.GetJID().ToNonAD()
		}
		if !valid(to) {
			return invalid
		}
		if err := a.Write(ctx, func(b *Batch) { x.Chat = a.channel(ctx, b, to, types.EmptyJID, "") }); err != nil {
			return invalid
		}
	}
	var addr string
	if a.DB.QueryRowContext(ctx, "SELECT addr FROM chats WHERE id=? AND deny=0", x.Chat).Scan(&addr) != nil {
		return invalid
	}
	to = jid(addr)
	if !valid(to) {
		return invalid
	}
	group := to.Server == types.GroupServer
	var orig entry
	var sender types.JID
	if needsMessage || needsLast {
		q := `SELECT mid,sender,sent,mine,kind,body FROM records WHERE chat=? AND kind!='reaction'`
		args := []any{x.Chat}
		if needsMessage {
			q += " AND id=?"
			args = append(args, x.Message)
		} else {
			q += " ORDER BY sent DESC,id DESC LIMIT 1"
		}
		var t string
		if a.DB.QueryRowContext(ctx, q, args...).Scan(&orig.mid, &orig.sender, &t, &orig.mine, &orig.kind, &orig.text) != nil {
			return invalid
		}
		orig.sent, _ = time.Parse(time.RFC3339, t)
		sender = jid(orig.sender)
		if !valid(sender) || orig.sent.IsZero() {
			return invalid
		}
	}
	var err error
	var patch appstate.PatchInfo
	var msg *e2e.Message
	switch x.Action {
	case "send":
		msg = &e2e.Message{Conversation: &x.Text}
	case "reply":
		msg = &e2e.Message{ExtendedTextMessage: &e2e.ExtendedTextMessage{Text: &x.Text, ContextInfo: &e2e.ContextInfo{
			StanzaID: &orig.mid, Participant: &orig.sender, QuotedMessage: &e2e.Message{Conversation: &orig.text},
		}}}
	case "react", "unreact":
		msg = a.Client.BuildReaction(to, sender, orig.mid, x.Text)
	case "edit":
		if !orig.mine || orig.kind != "text" {
			return invalid
		}
		msg = a.Client.BuildEdit(to, orig.mid, &e2e.Message{Conversation: &x.Text})
	case "revoke":
		if !orig.mine {
			return invalid
		}
		msg = a.Client.BuildRevoke(to, types.EmptyJID, orig.mid)
	case "star", "unstar":
		patch = appstate.BuildStar(to, sender, orig.mid, orig.mine, x.Action == "star")
	case "pin", "unpin":
		patch = appstate.BuildPin(to, x.Action == "pin")
	case "mute", "unmute":
		patch = appstate.BuildMute(to, x.Action == "mute", 0)
	case "archive", "unarchive":
		patch = appstate.BuildArchive(to, x.Action == "archive", orig.sent, a.Client.BuildMessageKey(to, sender, orig.mid))
	case "mark_read", "mark_unread":
		patch = appstate.BuildMarkChatAsRead(to, x.Action == "mark_read", orig.sent, a.Client.BuildMessageKey(to, sender, orig.mid))
	case "delete_chat":
		patch = appstate.BuildDeleteChat(to, orig.sent, a.Client.BuildMessageKey(to, sender, orig.mid), false)
	case "rename_group":
		if !group || utf8.RuneCountInString(x.Text) > 100 {
			return invalid
		}
		err = wa.SetGroupName(ctx, to, x.Text)
	case "describe_group":
		if !group || utf8.RuneCountInString(x.Text) > 2048 {
			return invalid
		}
		err = wa.SetGroupDescription(ctx, to, x.Text)
	case "leave_group":
		if !group {
			return invalid
		}
		err = wa.LeaveGroup(ctx, to)
	case "block", "unblock":
		if group || a.isSelf(to) {
			return invalid
		}
		_, err = wa.UpdateBlocklist(ctx, to, events.BlocklistChangeAction(x.Action), "")
	default:
		return invalid
	}
	if err != nil {
		return unknown
	}
	if len(patch.Mutations) > 0 {
		if wa.SendAppState(ctx, patch) != nil {
			return unknown
		}
	}
	if msg == nil {
		if len(patch.Mutations) > 0 || x.Action == "rename_group" || x.Action == "leave_group" {
			err = a.Write(ctx, func(b *Batch) {
				if x.Action == "delete_chat" {
					b.clear(x.Chat, orig.sent)
				} else if x.Action == "rename_group" {
					b.name(to, x.Text, 3)
				} else if x.Action == "leave_group" {
					b.exec("DELETE FROM group_info WHERE chat=?", x.Chat)
				} else {
					b.applied(x.Chat, x.Action, orig.sent)
				}
			})
			if err != nil {
				return link.Result{Error: "Action confirmed. Local index needs resync. Do not retry."}
			}
		}
		return result
	}
	resp, err := wa.SendMessage(ctx, to, msg)
	if err != nil || resp.ID == "" {
		return unknown
	}
	r := entry{chat: x.Chat, mid: resp.ID, mine: true, kind: "text", sender: a.Client.Store.GetJID().ToNonAD().String(), sent: resp.Timestamp, text: x.Text}
	if r.sent.IsZero() {
		r.sent = time.Now()
	}
	switch x.Action {
	case "reply":
		r.ref = orig.mid
	case "react", "unreact":
		r.reaction(orig.mid, x.Text, msg.GetReactionMessage().GetSenderTimestampMS())
	case "edit":
		r.mid = orig.mid
		r.sent = orig.sent
		r.revision = time.Now().UnixMilli()
	}
	// The remote side may already have committed even if the request was cancelled.
	local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = a.Write(local, func(b *Batch) {
		if x.Action == "revoke" {
			b.remove(x.Chat, orig.mid)
		} else {
			b.put(r)
			if r.kind == "text" {
				b.status(b.recordID(r), 2)
			}
		}
	})
	if err != nil {
		return link.Result{Error: "WhatsApp accepted the action. Local index update failed. Do not retry."}
	}
	if r.kind == "text" && x.Action != "revoke" {
		_ = a.DB.QueryRowContext(local, "SELECT id FROM records WHERE chat=? AND mid=?", x.Chat, r.mid).Scan(&result.ID)
	}
	return result
}
