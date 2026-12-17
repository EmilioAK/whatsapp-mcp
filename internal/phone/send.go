package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type sendGuard struct {
	ready     func() bool
	job       string
	messageID string
	// Set immediately before requesting delivery, so that a scheduler can
	// distinguish a preparation failure from an ambiguous network outcome.
	started *bool
}

func (g sendGuard) active(ctx context.Context) bool {
	return ctx.Err() == nil && (g.ready == nil || g.ready())
}
func extraArgs(x link.Action) bool {
	return x.SourceChat != "" || x.File != "" || x.Kind != "" || x.Latitude != nil || x.Longitude != nil || x.Address != "" || x.Name != "" || x.Number != "" || x.Options != nil || x.Multiple || x.Selections != nil
}
func clean(s string, n int) bool {
	return len(s) <= n && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func textOK(s string, n int) bool { return clean(s, n) && strings.TrimSpace(s) != "" }
func richArgs(x link.Action) bool {
	if (x.Phone == "") == (x.Chat == "") || (x.Phone != "" && !e164.MatchString(x.Phone)) || !clean(x.Chat, 64) {
		return false
	}
	switch x.Action {
	case "send":
		if !textOK(x.Text, 16384) {
			return false
		}
		x.Text = ""
	case "send_attachment":
		if !strings.HasPrefix(x.File, "file_") || len(x.File) != 37 || !clean(x.Text, 4096) || (x.Kind != "" && x.Kind != "document" && x.Kind != "image" && x.Kind != "video") {
			return false
		}
		x.File, x.Kind, x.Text = "", "", ""
	case "forward":
		if !textOK(x.SourceChat, 64) || x.Message < 1 {
			return false
		}
		x.SourceChat = ""
		x.Message = 0
	case "send_location":
		if x.Latitude == nil || x.Longitude == nil || !validPoint(*x.Latitude, *x.Longitude) || !clean(x.Name, 200) || !clean(x.Address, 512) {
			return false
		}
		x.Latitude, x.Longitude = nil, nil
		x.Name, x.Address = "", ""
	case "send_contact":
		if !textOK(x.Name, 160) || strings.ContainsAny(x.Name, "\r\n") || !e164.MatchString(x.Number) {
			return false
		}
		x.Name, x.Number = "", ""
	case "create_poll":
		if !textOK(x.Text, 1024) || len(x.Options) < 2 || len(x.Options) > 12 {
			return false
		}
		seen := map[string]bool{}
		for _, opt := range x.Options {
			key := strings.ToLower(strings.TrimSpace(opt))
			if seen[key] || !textOK(opt, 256) || opt != strings.TrimSpace(opt) {
				return false
			}
			seen[key] = true
		}
		x.Options = nil
		x.Text = ""
		x.Multiple = false
	case "vote", "retract_vote":
		if x.Message < 1 || x.Phone != "" || x.Action == "vote" && (len(x.Selections) == 0 || len(x.Selections) > 64) || x.Action == "retract_vote" && len(x.Selections) != 0 {
			return false
		}
		x.Selections = nil
		x.Message = 0
	default:
		return false
	}
	return !extraArgs(x) && x.Message == 0 && x.Text == ""
}

func (a *Bridge) recipient(ctx context.Context, chat, phone string) (string, types.JID, error) {
	if (chat == "") == (phone == "") {
		return "", types.EmptyJID, invalidTarget
	}
	if chat == "self" || phone != "" {
		j := a.Client.Store.GetJID().ToNonAD()
		if phone != "" {
			if !e164.MatchString(phone) {
				return "", types.EmptyJID, invalidTarget
			}
			j = types.NewJID(phone[1:], types.DefaultUserServer)
		}
		if !valid(j) || a.Write(ctx, func(b *Batch) { chat = a.channel(ctx, b, j, types.EmptyJID, "") }) != nil {
			return "", types.EmptyJID, invalidTarget
		}
	}
	var addr string
	if a.DB.QueryRowContext(ctx, "SELECT addr FROM chats WHERE id=? AND deny=0", chat).Scan(&addr) != nil || !valid(jid(addr)) {
		return "", types.EmptyJID, invalidTarget
	}
	return chat, jid(addr), nil
}

var invalidTarget = errors.New("Invalid or unavailable chat. Resolve an exact target first.")
var badSource = errors.New("The original message is missing or cannot be forwarded intact.")
var invalidPoll = errors.New("Check the poll's chat ID, message ID, selection numbers and permitted number of answers.")
var invalidFile = errors.New("Check the staged file ID, expiration and requested media type.")

func makeLocation(loc link.Location, ci *e2e.ContextInfo) *e2e.Message {
	return &e2e.Message{LocationMessage: &e2e.LocationMessage{DegreesLatitude: &loc.Latitude, DegreesLongitude: &loc.Longitude, Name: &loc.Name, Address: &loc.Address, ContextInfo: ci}}
}
func cardMessage(name, number string) *e2e.Message {
	n := strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,").Replace(name)
	v := fmt.Sprintf("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:%s\r\nN:%s;;;;\r\nTEL;TYPE=CELL;waid=%s:%s\r\nEND:VCARD", n, n, number[1:], number)
	return &e2e.Message{ContactMessage: &e2e.ContactMessage{DisplayName: &name, Vcard: &v}}
}

func (a *Bridge) pollVote(ctx context.Context, wa remote, to types.JID, x link.Action) (*e2e.Message, []string, error) {
	var orig types.MessageInfo
	orig.Chat, orig.IsGroup = to, to.Server == types.GroupServer
	var sender, raw, sent string
	err := a.DB.QueryRowContext(ctx, `SELECT r.mid,r.sender,r.mine,r.sent,d.info FROM records r JOIN record_details d ON d.record=r.id
 JOIN chats c ON c.id=r.chat AND c.deny=0 WHERE chat=? AND r.id=? AND kind='poll'`, x.Chat, x.Message).
		Scan(&orig.ID, &sender, &orig.IsFromMe, &sent, &raw)
	var det link.Details
	if err != nil || json.Unmarshal([]byte(raw), &det) != nil || det.Poll == nil || len(x.Selections) > det.Poll.Max {
		return nil, nil, invalidPoll
	}
	orig.Sender = jid(sender)
	orig.Timestamp, _ = time.Parse(time.RFC3339, sent)
	if !valid(orig.Sender) {
		return nil, nil, invalidPoll
	}
	seen := map[int]bool{}
	var names []string
	for _, i := range x.Selections {
		if i < 1 || i > len(det.Poll.Options) || seen[i] {
			return nil, nil, invalidPoll
		}
		seen[i] = true
		names = append(names, det.Poll.Options[i-1])
	}
	msg, err := wa.BuildPollVote(ctx, &orig, names)
	if err != nil || msg.GetPollUpdateMessage().GetPollCreationMessageKey().GetID() != orig.ID {
		return nil, nil, errors.New("The linked device could not encrypt this vote. The original poll secret may be unavailable.")
	}
	return msg, names, nil
}

func (a *Bridge) sendRich(ctx context.Context, x link.Action, wa remote, guard sendGuard) link.Result {
	if !richArgs(x) {
		return link.Result{Error: "Invalid or conflicting action parameters. No message sent."}
	}
	chat, to, err := a.recipient(ctx, x.Chat, x.Phone)
	if err != nil {
		return link.Result{Error: invalidTarget.Error()}
	}
	x.Chat = chat
	var msg *e2e.Message
	var names []string
	switch x.Action {
	case "send":
		msg = &e2e.Message{Conversation: &x.Text}
	case "send_contact":
		msg = cardMessage(x.Name, x.Number)
	case "send_location":
		msg = makeLocation(link.Location{Latitude: *x.Latitude, Longitude: *x.Longitude, Name: x.Name, Address: x.Address}, nil)
	case "send_attachment":
		if a.Outbox == nil {
			return link.Result{Error: invalidFile.Error()}
		}
		file, buf, e := a.Outbox.File(ctx, time.Now(), x.File, guard.job)
		if e != nil {
			return link.Result{Error: invalidFile.Error()}
		}
		msg, err = upload(ctx, wa, x.Kind, file.Name, file.MIME, x.Text, buf, link.Details{}, nil, guard)
	case "forward":
		msg, err = a.forward(ctx, wa, x, guard)
	case "create_poll":
		maxPicks := 1
		if x.Multiple {
			maxPicks = 0
		}
		msg = a.Client.BuildPollCreation(x.Text, x.Options, maxPicks)
	case "vote", "retract_vote":
		msg, names, err = a.pollVote(ctx, wa, to, x)
	}
	if err != nil {
		return link.Result{Error: err.Error()}
	}
	if msg == nil || !guard.active(ctx) {
		return link.Result{Error: link.Closed.Error()}
	}
	var args []whatsmeow.SendRequestExtra
	if guard.messageID != "" {
		args = append(args, whatsmeow.SendRequestExtra{ID: guard.messageID})
	}
	if guard.started != nil {
		*guard.started = true
	}
	resp, err := wa.SendMessage(ctx, to, msg, args...)
	if err != nil || resp.ID == "" {
		return link.Result{Error: "WhatsApp did not confirm delivery. Check the phone before attempting it again."}
	}
	at := resp.Timestamp
	if at.IsZero() {
		at = time.Now()
	}
	local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	out := link.Result{OK: true, Action: x.Action}
	sender := a.Client.Store.GetJID().ToNonAD()
	err = a.Write(local, func(b *Batch) {
		if vote := msg.GetPollUpdateMessage(); vote != nil {
			t := vote.GetSenderTimestampMS()
			if t <= 0 {
				t = at.UnixMilli()
			}
			b.vote(chat, vote.GetPollCreationMessageKey().GetID(), sender, true, whatsmeow.HashPollOptions(names), t)
			out.ID = x.Message
			return
		}
		b.message(chat, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: to, Sender: sender, IsFromMe: true, IsGroup: to.Server == types.GroupServer}, Timestamp: at, ID: resp.ID}, Message: msg})
		if b.err == nil {
			b.err = b.tx.QueryRow("SELECT id FROM records WHERE chat=? AND mid=? AND mine=1", chat, resp.ID).Scan(&out.ID)
		}
		b.status(out.ID, 2)
	})
	if err != nil {
		return link.Result{Error: "WhatsApp accepted the action. Local update failed. Do not retry."}
	}
	return out
}
