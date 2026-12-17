package phone

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/archive"
	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	hs "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func testBridge(t *testing.T) (*Bridge, string) {
	t.Helper()
	dir := t.TempDir()
	index, err := Open(t.Context(), dir, digest("test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { index.DB.Close() })
	me := types.NewJID("18005550000", types.DefaultUserServer)
	return &Bridge{index, &whatsmeow.Client{Store: &store.Device{ID: &me}}}, filepath.Join(dir, index.Owner+".db")
}
func history(j types.JID, mid, text string) *events.HistorySync {
	v := &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: &mid, FromMe: new(false)}, MessageTimestamp: new(uint64(time.Now().Add(-time.Hour).Unix())), Message: &e2e.Message{Conversation: &text}}
	return &events.HistorySync{Data: &hs.HistorySync{Conversations: []*hs.Conversation{{ID: new(j.String()), DisplayName: new("Friend"), Messages: []*hs.HistorySyncMsg{{Message: v}}}}}}
}
func event(t *testing.T, a *Bridge, e any) {
	t.Helper()
	if err := a.Handle(t.Context(), e); err != nil {
		t.Fatal(err)
	}
}
func read(t *testing.T, a *archive.Archive, op, params string, want int) string {
	t.Helper()
	got, count, err := a.Query(t.Context(), op, []byte(params))
	if err != nil || count != want {
		t.Fatalf("%s wanted %d got %d: %s %v", op, want, count, got, err)
	}
	return string(got)
}
func TestHistorySnapshot(t *testing.T) {
	a, file := testBridge(t)
	ctx := t.Context()
	j := types.NewJID("18005550123", types.DefaultUserServer)
	h := history(j, "orig", "museum tickets")
	event(t, a, h)
	event(t, a, h)
	if _, err := archive.Snapshot(ctx, file, "another-account"); err == nil {
		t.Fatal("wrong owner")
	}
	before, err := archive.Snapshot(ctx, file, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	read(t, before, "chats", `{"name":"friend"}`, 1)
	if !strings.Contains(read(t, before, "contacts", `{"name":"friend"}`, 1), "+18005550123") {
		t.Fatal("missing contact")
	}
	read(t, before, "contacts", `{"name":"5550123"}`, 1)
	if !strings.Contains(read(t, before, "search", `{"anyOf":["museum"],"since":"1d"}`, 1), `"sender":"Friend"`) {
		t.Fatal("missing sender")
	}
	m := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: j}, ID: "reply", Timestamp: time.Now()}, Message: &e2e.Message{ExtendedTextMessage: &e2e.ExtendedTextMessage{Text: new("great"), ContextInfo: &e2e.ContextInfo{StanzaID: new("orig")}}}}
	event(t, a, m)
	read(t, before, "context", `{"id":1,"after":10}`, 1)
	after, err := archive.Snapshot(ctx, file, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if !strings.Contains(read(t, after, "context", `{"id":1,"after":10}`, 2), `"replyTo":1`) {
		t.Fatal("reply lost")
	}
	event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "orig"})
	event(t, a, h)
	m.Info.ID = "once"
	m.IsViewOnce = true
	event(t, a, m)
	m.Info.ID = "short"
	m.IsViewOnce = false
	m.IsEphemeral = true
	event(t, a, m)
	current, err := archive.Snapshot(ctx, file, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	read(t, current, "search", `{"anyOf":["museum"]}`, 0)
	read(t, current, "search", `{"anyOf":["great"]}`, 1)
	h.Data.Conversations[0].Locked = new(true)
	event(t, a, h)
	h.Data.Conversations[0].Locked = new(false)
	event(t, a, h)
	locked, err := archive.Snapshot(ctx, file, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Close()
	read(t, locked, "contacts", `{}`, 0)
	chats, n, _, err := a.Summary(ctx)
	if err != nil || chats != 0 || n != 0 {
		t.Fatal(chats, n, err)
	}
}

type fakeRemote struct {
	remote
	calls int
	last  *e2e.Message
	to    types.JID
}

func (f *fakeRemote) SendMessage(_ context.Context, to types.JID, m *e2e.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.calls++
	f.to = to
	f.last = m
	return whatsmeow.SendResponse{Timestamp: time.Now(), ID: fmt.Sprint(f.calls)}, nil
}
func (f *fakeRemote) SendAppState(_ context.Context, p appstate.PatchInfo) error {
	f.calls++
	if len(p.Mutations) == 0 {
		return fmt.Errorf("empty patch")
	}
	return nil
}
func (f *fakeRemote) SetGroupName(context.Context, types.JID, string) error { f.calls++; return nil }
func (f *fakeRemote) SetGroupDescription(context.Context, types.JID, string) error {
	f.calls++
	return nil
}
func (f *fakeRemote) LeaveGroup(context.Context, types.JID) error { f.calls++; return nil }
func (f *fakeRemote) UpdateBlocklist(context.Context, types.JID, events.BlocklistChangeAction, string) (*types.Blocklist, error) {
	f.calls++
	return nil, nil
}
func TestWritesUseExactChat(t *testing.T) {
	a, file := testBridge(t)
	ctx := t.Context()
	f := &fakeRemote{}
	j := types.NewJID("18005550123", types.DefaultUserServer)
	event(t, a, history(j, "orig", "museum tickets"))
	var chat string
	if err := a.DB.QueryRow("SELECT id FROM chats").Scan(&chat); err != nil {
		t.Fatal(err)
	}
	apply := func(x link.Action) link.Result {
		t.Helper()
		n := f.calls
		out := a.apply(ctx, x, f)
		if !out.OK || f.calls != n+1 {
			t.Fatal(x, out, f.calls)
		}
		return out
	}
	for _, x := range []link.Action{
		{Action: "edit", Chat: chat, Message: 1, Text: "bad"}, {Action: "revoke", Chat: chat, Message: 1},
		{Action: "reply", Chat: "self", Message: 1, Text: "wrong chat"}, {Action: "send", Chat: chat, Phone: "+18005550123", Text: "ambiguous"},
		{Action: "send", Phone: "John", Text: "bad"}, {Action: "leave_group", Chat: chat}, {Action: "unknown", Chat: "self"},
	} {
		if a.apply(ctx, x, f).OK || f.calls != 0 {
			t.Fatal("sent invalid request", x)
		}
	}
	sent := apply(link.Action{Action: "reply", Chat: chat, Message: 1, Text: "sure"})
	if sent.ID == 0 || f.to != j || f.last.GetExtendedTextMessage().GetContextInfo().GetStanzaID() != "orig" {
		t.Fatal("bad reply")
	}
	apply(link.Action{Action: "edit", Chat: chat, Message: sent.ID, Text: "changed"})
	apply(link.Action{Action: "react", Chat: chat, Message: 1, Text: "👍"})
	view, err := archive.Snapshot(ctx, file, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	read(t, view, "search", `{"anyOf":["changed"]}`, 1)
	read(t, view, "search", `{"anyOf":["sure"]}`, 0)
	read(t, view, "context", `{"id":1,"after":10}`, 3)
	for _, op := range []string{"star", "unstar", "unreact"} {
		apply(link.Action{Action: op, Chat: chat, Message: 1})
	}
	apply(link.Action{Action: "revoke", Chat: chat, Message: sent.ID})
	for _, op := range []string{"archive", "unarchive", "pin", "unpin", "mute", "unmute", "mark_read", "mark_unread", "block", "unblock", "delete_chat"} {
		apply(link.Action{Action: op, Chat: chat})
	}
	apply(link.Action{Action: "send", Chat: "self", Text: "test"})
	if f.to != a.Client.Store.GetJID() {
		t.Fatal("wrong self")
	}
	apply(link.Action{Action: "send", Phone: "+18005550321", Text: "hello"})
	if f.to.User != "18005550321" {
		t.Fatal("wrong direct")
	}
	g := types.NewJID("12345", types.GroupServer)
	group := history(g, "grouporig", "group tickets")
	group.Data.Conversations[0].Messages[0].Message.Participant = new(j.String())
	event(t, a, group)
	if err := a.DB.QueryRow("SELECT id FROM chats WHERE type='group'").Scan(&chat); err != nil {
		t.Fatal(err)
	}
	apply(link.Action{Action: "rename_group", Chat: chat, Text: "Renamed"})
	apply(link.Action{Action: "describe_group", Chat: chat, Text: "Info"})
	apply(link.Action{Action: "leave_group", Chat: chat})
}
