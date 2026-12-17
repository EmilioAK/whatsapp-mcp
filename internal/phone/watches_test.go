package phone

import (
	"context"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/push"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func quote(id string, mentions ...string) *e2e.Message {
	return &e2e.Message{ExtendedTextMessage: &e2e.ExtendedTextMessage{Text: new("reply"), ContextInfo: &e2e.ContextInfo{StanzaID: &id, MentionedJID: mentions}}}
}
func TestPushFirstReplyAndNext(t *testing.T) {
	w := newPush(t)
	ctx := t.Context()
	live(t, w.Bridge, w.j, "mine", w.now, &e2e.Message{Conversation: new("question")}, true)
	_, target := ids(t, w.Bridge, "mine")
	_, theirs := ids(t, w.Bridge, "existing")
	req := push.Request{Filter: push.Filter{Mode: "reply", Chat: w.chat, Message: theirs}, Token: pushID(1), Expires: w.now.Add(time.Hour).UnixMilli()}
	if err := w.Push.Register(ctx, req, false); err == nil {
		t.Fatal("not a sent message")
	}
	req.Filter.Message = target
	if err := w.Push.Register(ctx, req, false); err != nil {
		t.Fatal(err)
	}
	w.add(2, push.Filter{Mode: "next", Chat: w.chat})
	w.text("first", "here")
	n := w.expect(2, 1)
	if w.read(2, n, "").Items[0].Text != "here" {
		t.Fatal("first inbound DM")
	}
	w.finish(2, n, 200)
	w.expect(1, 0)
	live(t, w.Bridge, w.j, "other", w.now, quote("existing"), false)
	w.expect(1, 0)
	live(t, w.Bridge, w.j, "reply1", w.now, quote("mine"), false)
	w.finish(1, w.expect(1, 1), 204)
	req.Refresh = true
	req.Expires = w.now.Add(2 * time.Hour).UnixMilli()
	if err := w.Push.Register(ctx, req, false); err != nil {
		t.Fatal(err)
	}
	live(t, w.Bridge, w.j, "reply2", w.now, quote("mine"), false)
	w.expect(1, 0)
	w.expect(2, 0)
	if w.stats().Pending != 0 {
		t.Fatal("one-shot rearmed")
	}
	if _, err := w.Push.Reconcile(ctx, []string{pushID(2)}); err != nil {
		t.Fatal(err)
	}
	if err := w.Push.Register(ctx, req, false); err == nil {
		t.Fatal("refresh recreated forgotten watch")
	}
}
func TestPushGroupOnlyMentionsOrMyReplies(t *testing.T) {
	w := newPush(t)
	g := types.NewJID("12345", types.GroupServer)
	group := func(mid string, m *e2e.Message) {
		event(t, w.Bridge, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: g, Sender: w.j, IsGroup: true}, ID: mid, Timestamp: w.now}, Message: m})
	}
	group("old", &e2e.Message{Conversation: new("group")})
	chat, _ := ids(t, w.Bridge, "old")
	live(t, w.Bridge, g, "sent", w.now, &e2e.Message{Conversation: new("mine")}, true)
	if err := w.Push.Register(t.Context(), push.Request{Token: pushID(1), Filter: push.Filter{Mode: "burst", Chat: chat}, Expires: w.now.Add(time.Hour).UnixMilli()}, false); err == nil {
		t.Fatal("group accepted for DM watch")
	}
	w.add(1, push.Filter{Mode: "group", Chat: chat})
	w.add(2, push.Filter{Mode: "hourly"})
	group("ordinary", &e2e.Message{Conversation: new("Me @everyone")})
	group("wrong", quote("old", w.j.String()))
	group("unrelated", quote("existing"))
	group("mention", quote("", w.Client.Store.GetJID().String()))
	group("answer", quote("sent"))
	w.now = w.now.Add(push.Quiet)
	n := w.expect(1, 2)
	page := w.read(1, n, "")
	for k, key := range []string{"mention", "answer"} {
		_, id := ids(t, w.Bridge, key)
		if page.Items[k].ID != id {
			t.Fatal("wrong group item")
		}
	}
	w.finish(1, n, 202)
	w.now = w.now.Add(time.Hour)
	w.expect(2, 0)
}
func TestPushHourlyExclusions(t *testing.T) {
	w := newPush(t)
	ctx := t.Context()
	w.add(1, push.Filter{Mode: "hourly"})
	w.add(2, push.Filter{Mode: "burst", Chat: w.chat})
	w.text("fast", "direct")
	other := types.NewJID("18005550024", types.DefaultUserServer)
	live(t, w.Bridge, other, "a", w.now, &e2e.Message{ImageMessage: &e2e.ImageMessage{Caption: new("private caption")}}, false)
	live(t, w.Bridge, other, "b", w.now, &e2e.Message{Conversation: new("hi")}, false)
	w.now = w.now.Add(59 * time.Minute)
	w.expect(1, 0)
	w.finish(2, w.expect(2, 1), 200)
	w.now = w.now.Add(time.Minute)
	live(t, w.Bridge, other, "c", w.now, &e2e.Message{Conversation: new("next hour")}, false)
	n := w.expect(1, 2)
	page := w.read(1, n, "")
	if len(page.Items) != 2 || page.Items[0].Text != "" || page.Items[0].Kind != "image" || page.Items[1].Text != "hi" {
		t.Fatal("digest content")
	}
	w.finish(1, n, 200)
	w.expect(1, 0)
	w.now = w.now.Add(time.Hour)
	w.finish(1, w.expect(1, 1), 200)
	w.now = w.now.Add(time.Hour)
	w.expect(1, 0)
	w.Push.Pause(true)
	w.text("paused", "not a notification")
	w.Push.Pause(false)
	w.Push.OfflineSync(true)
	w.text("offline", "while disconnected")
	w.now = w.now.Add(time.Minute)
	w.expect(2, 0)
	w.Push.OfflineSync(false)
	w.finish(2, w.expect(2, 1), 200)
	w.text("expires", "late")
	w.now = w.now.Add(25 * time.Hour)
	if err := w.Push.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if v := w.stats(); v.Pending != 0 || v.Expired != 1 {
		t.Fatal("retained stale reference", v)
	}
}
func TestPushWaiterAndRevokedSubscription(t *testing.T) {
	w := newPush(t)
	w.add(1, push.Filter{Mode: "next", Chat: w.chat})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	got := make(chan *push.Notice, 1)
	go func() {
		n, _ := w.Push.Next(ctx, pushID(1))
		got <- n
	}()
	w.text("new", "test")
	n := <-got
	if n == nil || n.Count != 1 {
		t.Fatal("missed committed insert")
	}
	w.finish(1, n, 410)
	if w.stats().Watches != 0 {
		t.Fatal("410 did not remove watch")
	}
}

func TestPushLateWakeSeparatesDeadlines(t *testing.T) {
	for _, d := range []time.Duration{push.Quiet, push.MaxWait} {
		t.Run(d.String(), func(t *testing.T) {
			w := newPush(t)
			w.add(1, push.Filter{Mode: "burst", Chat: w.chat})
			count := 1
			w.text("first", "first")
			if d == push.MaxWait {
				for k := range 7 {
					w.now = w.now.Add(15 * time.Second)
					w.text(string(rune('a'+k)), "continuous")
					count++
				}
				w.now = w.now.Add(15 * time.Second)
			} else {
				w.now = w.now.Add(d)
			}
			w.text("second", "second")
			w.now = w.now.Add(time.Second)
			w.finish(1, w.expect(1, count), 204)
			w.expect(1, 0)
			w.now = w.now.Add(push.Quiet)
			n := w.expect(1, 1)
			if p := w.read(1, n, ""); len(p.Items) != 1 || p.Items[0].Text != "second" {
				t.Fatal("boundary message lost")
			}
			w.finish(1, n, 202)
		})
	}
}

func TestPushCatchUpAndExpiredLease(t *testing.T) {
	w := newPush(t)
	w.add(1, push.Filter{Mode: "burst", Chat: w.chat})
	w.Push.OfflineSync(true)
	w.text("before", "early")
	w.now = w.now.Add(42 * time.Second)
	w.text("after", "late")
	w.now = w.now.Add(push.Quiet)
	w.expect(1, 0)
	w.Push.OfflineSync(false)
	w.finish(1, w.expect(1, 2), 204)
	w.now = w.now.Add(time.Second)
	w.text("before-pause", "pending")
	w.Push.Pause(true)
	w.now = w.now.Add(42 * time.Second)
	w.text("ignored", "during pause")
	w.Push.Pause(false)
	w.finish(1, w.expect(1, 1), 204)
	w.now = w.now.Add(49 * time.Hour)
	if err := w.Push.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v := w.stats(); v.Watches+v.Accepted != 0 {
		t.Fatal("expired lease", v)
	}
}
