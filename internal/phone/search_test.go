package phone

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/archive"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	syncAction "go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func live(t *testing.T, a *Bridge, j types.JID, mid string, at time.Time, m *e2e.Message, mine bool) *events.Message {
	t.Helper()
	who := j
	if mine {
		who = a.Client.Store.GetJID()
	}
	x := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: who, IsGroup: j.Server == types.GroupServer, IsFromMe: mine}, ID: mid, Timestamp: at}, Message: m}
	event(t, a, x)
	return x
}
func ids(t *testing.T, a *Bridge, mid string) (string, int64) {
	t.Helper()
	var id int64
	var chat string
	if err := a.DB.QueryRow("SELECT chat,id FROM records WHERE mid=?", mid).Scan(&chat, &id); err != nil {
		t.Fatal(err)
	}
	return chat, id
}
func inspect(t *testing.T, a *Bridge, file, op, args string, n int, contains ...string) string {
	t.Helper()
	v, err := archive.Snapshot(t.Context(), file, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	s := read(t, v, op, args, n)
	for _, x := range contains {
		if !strings.Contains(s, x) {
			t.Fatalf("missing %s in %s", x, s)
		}
	}
	if strings.Contains(s, "@s.whatsapp.net") || strings.Contains(s, "@lid") || strings.Contains(s, "@g.us") {
		t.Fatal("exposed raw addresses")
	}
	return s
}
func TestAttachmentContextSearch(t *testing.T) {
	a, file := testBridge(t)
	me := types.NewJID("18005550012", types.DefaultUserServer)
	other := types.NewJID("18005550013", types.DefaultUserServer)
	at := time.Now().Add(-time.Hour)
	text := func(chat types.JID, mid, value string, offset time.Duration) {
		live(t, a, chat, mid, at.Add(offset), &e2e.Message{Conversation: &value}, false)
	}
	text(other, "stranger", "crosschat", time.Second)
	text(me, "far", "previousday", -25*time.Hour)
	text(me, "near", "concert tickets", -time.Minute)
	m := &e2e.Message{DocumentMessage: &e2e.DocumentMessage{FileName: new("../../Coût de Juin.XLSX"), Title: new("Summer finances"), Mimetype: new("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"), FileLength: new(uint64(1234)), Caption: new("workbook")}}
	live(t, a, me, "sheet", at, m, false)
	_, near := ids(t, a, "near")
	chat, doc := ids(t, a, "sheet")
	ref := fmt.Sprintf(`{"chatId":%q,"kind":"document"}`, chat)
	inspect(t, a, file, "messages", ref, 1, `"filename":"Coût de Juin.XLSX"`, `"title":"Summer finances"`, `"sizeBytes":1234`, `"mimeType":"application/`)
	inspect(t, a, file, "attachments", `{"filename":"COÛT","extension":".xlsx","fromMe":false}`, 1)
	inspect(t, a, file, "attachments", `{"filename":"concert"}`, 0)
	inspect(t, a, file, "attachments", `{"filename":"%"}`, 0)
	inspect(t, a, file, "attachments", `{"query":"concert tickets"}`, 1, fmt.Sprintf(`"matchMessageId":%d`, near))
	inspect(t, a, file, "attachments", `{"query":"finances"}`, 1, fmt.Sprintf(`"matchMessageId":%d`, doc))
	inspect(t, a, file, "attachments", `{"query":"previousday"}`, 0)
	inspect(t, a, file, "attachments", `{"query":"crosschat"}`, 0)
	inspect(t, a, file, "search", `{"anyOf":["Juin","workbook"]}`, 1, `"filename"`)
	text(me, "f1", "first", time.Second)
	text(me, "f2", "second", 2*time.Second)
	text(me, "f3", "third", 3*time.Second)
	text(me, "f4", "fourth", 4*time.Second)
	inspect(t, a, file, "attachments", `{"query":"third"}`, 1)
	inspect(t, a, file, "attachments", `{"query":"fourth"}`, 0)
	event(t, a, &events.DeleteForMe{ChatJID: me, MessageID: "f1"})
	inspect(t, a, file, "attachments", `{"query":"fourth"}`, 1)
	event(t, a, &events.DeleteForMe{ChatJID: me, MessageID: "near"})
	inspect(t, a, file, "attachments", `{"query":"concert tickets"}`, 0)
	event(t, a, &events.DeleteForMe{ChatJID: me, MessageID: "sheet"})
	live(t, a, me, "sheet", at, m, false)
	inspect(t, a, file, "attachments", `{}`, 0)
	inspect(t, a, file, "search", `{"anyOf":["finances"]}`, 0)
}
func TestNearbyVoiceContext(t *testing.T) {
	a, file := testBridge(t)
	j := types.NewJID("18005550037", types.DefaultUserServer)
	at := time.Now().Add(-time.Hour)
	live(t, a, j, "sheet", at, &e2e.Message{DocumentMessage: &e2e.DocumentMessage{FileName: new("rates.xlsx")}}, false)
	live(t, a, j, "voice", at.Add(time.Minute), &e2e.Message{AudioMessage: &e2e.AudioMessage{PTT: new(true)}}, false)
	_, note := ids(t, a, "voice")
	query := `{"kind":"document","query":"festival prices"}`
	inspect(t, a, file, "attachments", query, 0)
	if _, err := a.DB.Exec("UPDATE voice_notes SET state='done',transcript='festival prices' WHERE record=?", note); err != nil {
		t.Fatal(err)
	}
	inspect(t, a, file, "attachments", query, 1, `"filename":"rates.xlsx"`, fmt.Sprintf(`"matchMessageId":%d`, note))
	inspect(t, a, file, "attachments", `{"filename":"festival"}`, 0)
	inspect(t, a, file, "search", `{"kind":"document","anyOf":["festival"]}`, 0)
	event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "voice"})
	inspect(t, a, file, "attachments", query, 0)
}

func TestStateReceiptsAndRichMessages(t *testing.T) {
	a, file := testBridge(t)
	j := types.NewJID("18005550123", types.DefaultUserServer)
	at := time.Now().Add(-time.Hour)
	m := live(t, a, j, "one", at, &e2e.Message{Conversation: new("first")}, false)
	event(t, a, m)
	live(t, a, j, "two", at.Add(time.Second), &e2e.Message{LocationMessage: &e2e.LocationMessage{DegreesLatitude: new(52.4), DegreesLongitude: new(4.9), Name: new("Park")}}, false)
	event(t, a, &events.Pin{JID: j, Timestamp: at, Action: &syncAction.PinAction{Pinned: new(true)}})
	event(t, a, &events.Archive{JID: j, Timestamp: at, Action: &syncAction.ArchiveChatAction{Archived: new(true)}})
	event(t, a, &events.Mute{JID: j, Timestamp: at, Action: &syncAction.MuteAction{Muted: new(true), MuteEndTimestamp: new(int64(-1))}})
	inspect(t, a, file, "chats", `{"unread":true,"archived":true,"pinned":true,"muted":true}`, 1, `"unreadCount":2`, `"unreadKnown":false`)
	event(t, a, &events.Receipt{MessageSource: types.MessageSource{Chat: j, IsFromMe: true}, Type: types.ReceiptTypeReadSelf, Timestamp: at.Add(time.Minute), MessageIDs: []string{"one"}})
	inspect(t, a, file, "chats", `{}`, 1, `"unreadCount":1`)
	event(t, a, &events.MarkChatAsRead{JID: j, Timestamp: at.Add(2 * time.Minute), Action: &syncAction.MarkChatAsReadAction{Read: new(true)}})
	inspect(t, a, file, "chats", `{"unread":false}`, 1, `"unreadKnown":true`, `"unreadCount":0`)
	event(t, a, &events.MarkChatAsRead{JID: j, Timestamp: at.Add(3 * time.Minute), Action: &syncAction.MarkChatAsReadAction{Read: new(false)}})
	inspect(t, a, file, "chats", `{"unread":true}`, 1, `"markedUnread":true`)
	live(t, a, j, "card", time.Now(), &e2e.Message{ContactMessage: &e2e.ContactMessage{Vcard: new("BEGIN:VCARD\r\nFN:Pat\r\nitem1.TEL;type=CELL:+1 800-555-5555\r\nEND:VCARD")}}, true)
	chat, id := ids(t, a, "card")
	for _, typ := range []types.ReceiptType{types.ReceiptTypeRead, types.ReceiptTypeDelivered, types.ReceiptTypeRead} {
		event(t, a, &events.Receipt{MessageSource: types.MessageSource{Chat: j, Sender: j}, Type: typ, Timestamp: time.Now(), MessageIDs: []string{"card"}})
	}
	inspect(t, a, file, "receipts", fmt.Sprintf(`{"chatId":%q,"messageId":%d}`, chat, id), 1, `"deliveredAt"`, `"readAt"`)
	inspect(t, a, file, "receipts", fmt.Sprintf(`{"chatId":"self","messageId":%d}`, id), 0)
	inspect(t, a, file, "messages", fmt.Sprintf(`{"chatId":%q}`, chat), 3, `"latitude":52.4`, `"phones":["+18005555555"]`, `"receipt":"read"`)
}
func TestGroupAndPollSnapshots(t *testing.T) {
	a, file := testBridge(t)
	g := types.NewJID("123457", types.GroupServer)
	j := types.NewJID("18005550123", types.DefaultUserServer)
	me := a.Client.Store.GetJID()
	event(t, a, &events.JoinedGroup{GroupInfo: types.GroupInfo{JID: g, GroupName: types.GroupName{Name: "Cyclists"}, GroupTopic: types.GroupTopic{Topic: "Route"}, Participants: []types.GroupParticipant{{JID: me, IsSuperAdmin: true}, {JID: j}}}})
	live(t, a, g, "voting", time.Now(), a.Client.BuildPollCreation("When?", []string{"May", "June"}, 1), true)
	chat, id := ids(t, a, "voting")
	params := fmt.Sprintf(`{"chatId":%q,"adminsOnly":true}`, chat)
	inspect(t, a, file, "group", params, 1, `"memberCount":2`, `"role":"owner"`, `"description":"Route"`)
	event(t, a, &events.GroupInfo{JID: g, Promote: []types.JID{j}})
	inspect(t, a, file, "group", params, 2, `"role":"admin"`)
	ts := time.Now().UnixMilli()
	if err := a.Write(t.Context(), func(b *Batch) {
		b.vote(chat, "voting", j, false, whatsmeow.HashPollOptions([]string{"May"}), ts)
		b.vote(chat, "voting", j, false, whatsmeow.HashPollOptions([]string{"June"}), ts+1)
		b.vote(chat, "voting", j, false, whatsmeow.HashPollOptions([]string{"May"}), ts)
		b.vote(chat, "voting", me, true, whatsmeow.HashPollOptions([]string{"May"}), ts)
		b.vote(chat, "voting", me, true, nil, ts+1)
	}); err != nil {
		t.Fatal(err)
	}
	inspect(t, a, file, "poll", fmt.Sprintf(`{"chatId":%q,"messageId":%d}`, chat, id), 1, `"voters":1`, `"votesPerOption":[0,1]`, `"selections":[2]`)
	event(t, a, &events.GroupInfo{JID: g, Leave: []types.JID{j}})
	inspect(t, a, file, "group", params, 1, `"memberCount":1`)
}
