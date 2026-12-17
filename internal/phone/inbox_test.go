package phone

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/push"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	syncAction "go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (w *pushFixture) group(j types.JID, mid string, m *e2e.Message) {
	w.t.Helper()
	event(w.t, w.Bridge, &events.Message{Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: j, Sender: types.NewJID("18005550044", types.DefaultUserServer), IsGroup: true},
		ID:            mid, Timestamp: w.now, PushName: "Test participant"}, Message: m})
}
func (w *pushFixture) muteArchive(j types.JID, mute, archive bool) {
	w.t.Helper()
	if mute {
		event(w.t, w.Bridge, &events.Mute{JID: j, Timestamp: w.now, Action: &syncAction.MuteAction{Muted: new(true), MuteEndTimestamp: new(int64(-1))}})
	}
	if archive {
		event(w.t, w.Bridge, &events.Archive{JID: j, Timestamp: w.now, Action: &syncAction.ArchiveChatAction{Archived: new(true)}})
	}
}
func TestInboxIncludesMutedAndArchived(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mute, archive bool
	}{{"muted", true, false}, {"archived", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPush(t)
			w.add(1, push.Filter{Mode: "inbox"})
			w.add(2, push.Filter{Mode: "burst", Chat: w.chat})
			w.add(3, push.Filter{Mode: "hourly"})
			w.text("first", "before setting")
			w.muteArchive(w.j, tc.mute, tc.archive)
			w.text("second", "after setting")
			if v := w.stats(); v.Pending != 2 || v.InboxWatches != 1 || v.Watches != 3 {
				t.Fatalf("watch counts %+v", v)
			}
			w.now = w.now.Add(push.Quiet)
			n := w.expect(1, 2)
			w.finish(1, n, 200)
			w.expect(2, 0)
			p := w.read(1, n, "")
			for _, i := range p.Items {
				c := i.Context
				if c == nil || c.Muted != tc.mute || c.Archived != tc.archive || c.ChatType != "direct" || c.ChatName != "Friend" || c.YouSentSince || c.TextSource != "text" {
					t.Fatalf("context %+v", c)
				}
			}
			if len(p.Items) != 2 || p.Items[1].Text != "after setting" {
				t.Fatal("missing DM")
			}
			w.now = w.now.Add(time.Second)
			live(t, w.Bridge, w.j, "mine", w.now, &e2e.Message{Conversation: new("answered")}, true)
			if !w.read(1, n, "").Items[0].Context.YouSentSince {
				t.Fatal("missing later owner activity")
			}
			w.now = w.now.Add(time.Hour)
			w.expect(3, 0)
			w.expect(1, 0)
			event(t, w.Bridge, &events.DeleteForMe{ChatJID: w.j, MessageID: "first"})
			if p = w.read(1, n, ""); len(p.Items) != 1 || p.Items[0].Text != "after setting" {
				t.Fatal("deleted item visible")
			}
			blocked := history(w.j, "lock", "locked")
			blocked.Data.Conversations[0].Locked = new(true)
			event(t, w.Bridge, blocked)
			w.text("denied", "not eligible")
			if len(w.read(1, n, "").Items) != 0 || w.stats().Pending != 0 {
				t.Fatal("locked data visible")
			}
		})
	}
}

func TestInboxGroupRoutingAndBoundaries(t *testing.T) {
	w := newPush(t)
	start := w.now
	g := types.NewJID("10300001", types.GroupServer)
	other := types.NewJID("10300002", types.GroupServer)
	me := w.Client.Store.GetJID().String()
	w.add(1, push.Filter{Mode: "inbox"})
	w.group(g, "a", &e2e.Message{Conversation: new("ordinary @everyone")})
	w.muteArchive(g, true, true)
	live(t, w.Bridge, g, "sent", w.now, &e2e.Message{Conversation: new("my question")}, true)
	w.group(g, "b", quote("a", w.j.String()))
	w.group(g, "c", quote("", me))
	w.group(g, "d", quote("sent"))
	w.group(other, "e", quote("sent"))
	w.now = w.now.Add(push.Quiet)
	n := w.expect(1, 2)
	p := w.read(1, n, "")
	if len(p.Items) != 2 || !p.Items[0].Context.MentionsYou || p.Items[0].Context.RepliesToYou || !p.Items[1].Context.RepliesToYou || p.Items[1].Context.MentionsYou {
		t.Fatal("incorrect mention/quote classification")
	}
	for _, v := range p.Items {
		c := v.Context
		if c.ChatType != "group" || c.Sender != "Test participant" || !c.Archived || !c.Muted {
			t.Fatalf("group context %+v", c)
		}
	}
	raw, err := n.Body()
	if err != nil || bytes.Contains(raw, []byte("participant")) || bytes.Contains(raw, []byte(p.Items[0].Chat)) || bytes.Contains(raw, []byte("mention")) || bytes.Contains(raw, []byte("reply")) {
		t.Fatal("context leaked into callback")
	}
	w.finish(1, n, 204)
	w.now = start.Add(push.GroupInterval - time.Millisecond)
	w.expect(1, 0)
	w.now = start.Add(push.GroupInterval)
	w.group(other, "f", &e2e.Message{Conversation: new("next interval")})
	digest := w.expect(1, 3)
	page := w.read(1, digest, "")
	if len(page.Items) != 3 {
		t.Fatal("wrong digest size")
	}
	for i, mid := range []string{"a", "b", "e"} {
		_, id := ids(t, w.Bridge, mid)
		if page.Items[i].ID != id || page.Items[i].Context.MentionsYou || page.Items[i].Context.RepliesToYou {
			t.Fatal("group digest included faster message")
		}
	}
	w.finish(1, digest, 202)
	w.expect(1, 0)
	w.now = w.now.Add(push.GroupInterval)
	w.finish(1, w.expect(1, 1), 204)
	w.now = w.now.Add(push.GroupInterval)
	w.expect(1, 0)
}

func TestInboxTimersRetriesAndBudgetArePerChat(t *testing.T) {
	w := newPush(t)
	w.add(1, push.Filter{Mode: "inbox"})
	w.add(2, push.Filter{Mode: "burst", Chat: w.chat})
	second := types.NewJID("18005550052", types.DefaultUserServer)
	third := types.NewJID("18005550053", types.DefaultUserServer)
	base := w.now
	w.text("one", "fast A")
	live(t, w.Bridge, second, "two", w.now, &e2e.Message{Conversation: new("fast B")}, false)
	w.now = w.now.Add(20 * time.Second)
	live(t, w.Bridge, second, "more", w.now, &e2e.Message{Conversation: new("more B")}, false)
	w.now = base.Add(push.Quiet)
	n := w.expect(1, 1)
	if w.read(1, n, "").Items[0].Text != "fast A" {
		t.Fatal("a different timer fired")
	}
	scoped := w.expect(2, 1)
	if w.read(2, scoped, "").Items[0].Context != nil {
		t.Fatal("inbox metadata leaked into scoped watch")
	}
	w.finish(2, scoped, 200)
	w.now = base.Add(50 * time.Second)
	// The first outstanding request's 25s lease is still running.
	m := w.expect(1, 2)
	if m.ID == n.ID || m.Attempt != 1 || w.read(1, m, "").Items[0].Text != "fast B" {
		t.Fatal("crossed chat retry")
	}
	w.finish(1, m, 204)
	w.finish(1, n, 503)
	w.expect(1, 0)
	w.now = w.now.Add(7 * time.Second)
	retry := w.expect(1, 1)
	if retry.ID != n.ID || retry.Attempt != 2 {
		t.Fatal("lost retry identity")
	}
	w.finish(1, retry, 200)
	for k := range 2 {
		w.text(fmt.Sprintf("again-%d", k), "more")
		w.now = w.now.Add(push.Quiet)
		w.finish(1, w.expect(1, 1), 200)
		w.finish(2, w.expect(2, 1), 200)
	}
	w.text("limited", "held")
	live(t, w.Bridge, third, "three", w.now, &e2e.Message{Conversation: new("fast C")}, false)
	w.now = w.now.Add(push.Quiet)
	next := w.expect(1, 1)
	if w.read(1, next, "").Items[0].Text != "fast C" {
		t.Fatal("one busy chat blocked another")
	}
	w.finish(1, next, 204)
	w.expect(1, 0)
	w.now = base.Add(push.Quiet + push.BudgetWindow)
	w.finish(1, w.expect(1, 1), 200)
}

func TestInboxMediaAndAccess(t *testing.T) {
	w := newPush(t)
	w.add(1, push.Filter{Mode: "inbox"})
	w.add(2, push.Filter{Mode: "burst", Chat: w.chat})
	long := strings.Repeat("ø", 321)
	live(t, w.Bridge, w.j, "photo", w.now, &e2e.Message{ImageMessage: &e2e.ImageMessage{Caption: &long}}, false)
	live(t, w.Bridge, w.j, "clip", w.now, &e2e.Message{AudioMessage: &e2e.AudioMessage{}}, false)
	_, rec := ids(t, w.Bridge, "clip")
	if _, err := w.DB.Exec("INSERT INTO voice_notes(record,digest,state,transcript,updated) VALUES(?,'fixture','done',?,1)", rec, long); err != nil {
		t.Fatal(err)
	}
	live(t, w.Bridge, w.j, "empty", w.now, &e2e.Message{VideoMessage: &e2e.VideoMessage{}}, false)
	w.now = w.now.Add(push.Quiet)
	n := w.expect(1, 3)
	p := w.read(1, n, "")
	if len(p.Items) != 3 || p.Items[0].Context.TextSource != "caption" || p.Items[1].Context.TextSource != "machineTranscript" || p.Items[2].Text != "" {
		t.Fatal("wrong media metadata")
	}
	for _, v := range p.Items[:2] {
		if v.MoreText == "" || w.read(1, n, v.MoreText).Items[0].Text != "ø" {
			t.Fatal("missing continuation")
		}
	}
	if _, err := w.DB.Exec("UPDATE voice_notes SET transcript='new',updated=2 WHERE record=?", rec); err != nil {
		t.Fatal(err)
	}
	if len(w.read(1, n, p.Items[1].MoreText).Items) != 0 {
		t.Fatal("old transcript cursor reused")
	}
	old := w.read(2, w.expect(2, 3), "")
	for _, i := range old.Items {
		if i.Context != nil || i.Text != "" {
			t.Fatal("changed prior scope")
		}
	}
	w.Push.Pause(true)
	if _, _, err := w.Push.Read(t.Context(), push.ReadInput{BatchID: n.ID}); err == nil {
		t.Fatal("read while paused")
	}
	w.Push.Pause(false)
	if err := w.Push.Forget(t.Context(), pushID(1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Push.Read(t.Context(), push.ReadInput{BatchID: n.ID}); err == nil || w.stats().InboxWatches != 0 {
		t.Fatal("access after cancellation")
	}
}
