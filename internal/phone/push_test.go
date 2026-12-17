package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/push"
	"go.mau.fi/whatsmeow/proto/waCommon"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	syncAction "go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type pushFixture struct {
	*Bridge
	t          *testing.T
	j          types.JID
	chat, file string
	now        time.Time
}

func pushID(i int) string { return fmt.Sprintf("watch_%040x", i) }
func newPush(t *testing.T) *pushFixture {
	t.Helper()
	a, file := testBridge(t)
	w := &pushFixture{Bridge: a, file: file, t: t, j: types.NewJID("18005550023", types.DefaultUserServer), now: time.Now().UTC().Truncate(time.Hour)}
	w.enable()
	event(t, a, history(w.j, "existing", "history"))
	w.chat, _ = ids(t, a, "existing")
	return w
}
func (w *pushFixture) enable() {
	v, err := push.Open(w.t.Context(), w.DB, func() time.Time { return w.now })
	if err != nil {
		w.t.Fatal(err)
	}
	w.Push = v
}
func (w *pushFixture) add(i int, filter push.Filter) {
	w.t.Helper()
	e := w.Push.Register(w.t.Context(), push.Request{Token: pushID(i), Expires: w.now.Add(48 * time.Hour).UnixMilli(), Filter: filter}, false)
	if e != nil {
		w.t.Fatal(e)
	}
}
func (w *pushFixture) text(mid, body string) *events.Message {
	return live(w.t, w.Bridge, w.j, mid, w.now, &e2e.Message{Conversation: &body}, false)
}
func (w *pushFixture) expect(i, count int) *push.Notice {
	w.t.Helper()
	timeout := time.Second
	if count == 0 {
		timeout = 30 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(w.t.Context(), timeout)
	defer cancel()
	n, err := w.Push.Next(ctx, pushID(i))
	if count == 0 && n == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, push.ErrScope) || errors.Is(err, push.ErrUnavailable) || errors.Is(err, push.ErrSettled)) {
		return nil
	}
	if err != nil || n == nil || n.Count != count || count == 0 {
		w.t.Fatalf("want %d got %+v err=%v", count, n, err)
	}
	return n
}
func (w *pushFixture) finish(i int, n *push.Notice, code int) {
	w.t.Helper()
	if err := w.Push.Finish(w.t.Context(), push.Request{Token: pushID(i), Batch: n.ID, Attempt: n.Attempt, Code: code}); err != nil {
		w.t.Fatal(err)
	}
}
func (w *pushFixture) read(i int, n *push.Notice, page string) push.Page {
	w.t.Helper()
	p, token, err := w.Push.Read(w.t.Context(), push.ReadInput{BatchID: n.ID, PageToken: page})
	if err != nil || token != pushID(i) {
		w.t.Fatalf("read: %v", err)
	}
	return p
}
func (w *pushFixture) stats() push.Stats {
	w.t.Helper()
	v, err := w.Push.Stats(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}
func TestPushLiveInboundOnly(t *testing.T) {
	w := newPush(t)
	a, j := w.Bridge, w.j
	w.add(1, push.Filter{Mode: "burst", Chat: w.chat})
	event(t, a, history(j, "backfill", "historical"))
	m := &e2e.Message{Conversation: new("example")}
	live(t, a, j, "own", w.now, m, true)
	live(t, a, types.NewJID("18005550024", types.DefaultUserServer), "elsewhere", w.now, m, false)
	live(t, a, j, "emoji", w.now, &e2e.Message{ReactionMessage: &e2e.ReactionMessage{
		Key: &waCommon.MessageKey{ID: new("existing")}, Text: new("👍"), SenderTimestampMS: new(w.now.UnixMilli())}}, false)
	base := events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: j}, Timestamp: w.now}, Message: m}
	for k, change := range []func(*events.Message){
		func(x *events.Message) { x.UnavailableRequestID = "recovery" },
		func(x *events.Message) { x.IsViewOnce = true },
		func(x *events.Message) { x.IsEphemeral = true },
		func(x *events.Message) { x.IsEdit = true },
	} {
		x := base
		x.Info.ID = fmt.Sprint("excluded", k)
		change(&x)
		event(t, a, &x)
	}
	if w.stats().Pending != 0 {
		t.Fatal("excluded rows were queued")
	}
	x := w.text("one", "inbound")
	event(t, a, x)
	x.IsEdit = true
	x.Message = &e2e.Message{Conversation: new("latest")}
	event(t, a, x)
	w.now = w.now.Add(time.Second * 20)
	w.expect(1, 0)
	w.text("two", "second")
	w.now = w.now.Add(time.Second * 29)
	w.expect(1, 0)
	w.now = w.now.Add(time.Second)
	n := w.expect(1, 2)
	items := w.read(1, n, "").Items
	if len(items) != 2 || items[0].Text != "latest" || items[1].Text != "second" {
		t.Fatal("wrong projection")
	}
	var unread int
	if err := w.DB.QueryRow("SELECT count(*) FROM unread_messages WHERE chat=?", w.chat).Scan(&unread); err != nil || unread != 2 {
		t.Fatal("read status changed", err, unread)
	}
}
func TestPushRollbackAndRestart(t *testing.T) {
	w := newPush(t)
	w.add(1, push.Filter{Mode: "burst", Chat: w.chat})
	ctx := t.Context()
	fail := errors.New("abort after enqueue")
	if err := w.Write(ctx, func(b *Batch) {
		b.liveSelf = w.isSelf
		b.message(w.chat, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: w.j, Sender: w.j}, ID: "abort", Timestamp: w.now}, Message: &e2e.Message{Conversation: new("never")}})
		if !b.queued {
			t.Fatal("enqueue did not participate in transaction")
		}
		b.err = fail
	}); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if w.stats().Pending != 0 {
		t.Fatal("rollback leaked")
	}
	w.text("one", "PRIVATE")
	w.text("two", "also PRIVATE")
	w.now = w.now.Add(time.Minute)
	n := w.expect(1, 2)
	before, err := n.Body()
	if err != nil || bytes.Contains(before, []byte("PRIVATE")) || bytes.Contains(before, []byte(w.chat)) || bytes.Contains(before, []byte(w.j.String())) || len(before) > 512 {
		t.Fatal("bad notice", err)
	}
	var e struct {
		EventID, Name string
		Data          map[string]any
	}
	if json.Unmarshal(before, &e) != nil || e.Name != push.EventName || e.EventID != n.ID || len(e.Data) != 2 || e.Data["batchId"] != n.ID || e.Data["count"] != float64(2) {
		t.Fatal("bad webhook fields")
	}
	if err = w.DB.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := Open(ctx, filepath.Dir(w.file), w.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer index.DB.Close()
	w.Index = index
	w.enable()
	event(t, w.Bridge, &events.DeleteForMe{ChatJID: w.j, MessageID: "one"})
	w.expect(1, 0)
	w.now = w.now.Add(time.Minute)
	retry := w.expect(1, 2)
	after, err := retry.Body()
	if err != nil || !bytes.Equal(before, after) || retry.Attempt != 2 {
		t.Fatal("restart changed notice")
	}
	w.finish(1, n, 200)
	if w.stats().Accepted != 0 {
		t.Fatal("stale completion")
	}
	w.finish(1, retry, 503)
	w.expect(1, 0)
	w.now = w.now.Add(time.Minute)
	retry = w.expect(1, 2)
	w.finish(1, retry, 204)
	w.expect(1, 0)
	if v := w.stats(); v.Unread != 1 || v.Accepted != 1 || v.Pending != 0 {
		t.Fatalf("stats %+v", v)
	}
	items := w.read(1, n, "").Items
	if len(items) != 1 || items[0].Text != "also PRIVATE" || w.stats().Unread != 0 {
		t.Fatal("wrong live view")
	}
	event(t, w.Bridge, &events.DeleteForMe{ChatJID: w.j, MessageID: "two"})
	if len(w.read(1, n, "").Items) != 0 {
		t.Fatal("deleted content resurfaced")
	}
}
func TestPushContinuousTrafficPagingAndLimits(t *testing.T) {
	w := newPush(t)
	w.add(1, push.Filter{Mode: "burst", Chat: w.chat})
	origin := w.now
	for k := range 8 {
		w.now = origin.Add(time.Duration(15*k) * time.Second)
		w.text(fmt.Sprint(k), strings.Repeat("ø", 321))
		w.expect(1, 0)
	}
	w.now = origin.Add(120 * time.Second)
	n := w.expect(1, 8)
	first := w.read(1, n, "")
	if len(first.Items) != 6 || first.Next == "" || first.Items[0].Text != strings.Repeat("ø", 320) {
		t.Fatal("first page")
	}
	next := w.read(1, n, first.Next)
	if len(next.Items) != 2 || next.Next != "" || next.Items[0].ID <= first.Items[5].ID {
		t.Fatal("continuation")
	}
	piece := w.read(1, n, first.Items[0].MoreText)
	if len(piece.Items) != 1 || piece.Items[0].Text != "ø" || piece.Items[0].MoreText != "" {
		t.Fatal("long text continuation")
	}
	w.finish(1, n, 200)
	for k := range 2 {
		w.text(fmt.Sprintf("more%d", k), "more")
		w.now = w.now.Add(push.Quiet)
		m := w.expect(1, 1)
		if _, _, err := w.Push.Read(t.Context(), push.ReadInput{BatchID: m.ID, PageToken: first.Next}); err == nil {
			t.Fatal("cross-batch cursor")
		}
		w.finish(1, m, 200)
	}
	w.text("limited", "still coming")
	w.now = w.now.Add(push.MaxWait)
	w.expect(1, 0)
	w.text("again", "extra")
	w.now = origin.Add(push.MaxWait + push.BudgetWindow)
	w.finish(1, w.expect(1, 2), 413)
	if w.stats().Failed != 1 {
		t.Fatal("413 retried")
	}
	w.now = w.now.Add(25 * time.Hour)
	if err := w.Push.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Push.Read(t.Context(), push.ReadInput{BatchID: n.ID}); err == nil {
		t.Fatal("retained expired page")
	}
	if w.stats().Failed != 0 {
		t.Fatal("retained failed batch")
	}
}
func TestPushAccessChanges(t *testing.T) {
	for _, op := range []string{"mute", "archive", "expire", "unsubscribe", "lock", "clear", "revoke", "pause"} {
		t.Run(op, func(t *testing.T) {
			w := newPush(t)
			w.add(1, push.Filter{Mode: "burst", Chat: w.chat})
			w.text("a", "gone")
			w.now = w.now.Add(time.Minute)
			n := w.expect(1, 1)
			switch op {
			case "mute":
				event(t, w.Bridge, &events.Mute{JID: w.j, Timestamp: w.now, Action: &syncAction.MuteAction{Muted: new(true), MuteEndTimestamp: new(int64(-1))}})
			case "archive":
				event(t, w.Bridge, &events.Archive{JID: w.j, Timestamp: w.now, Action: &syncAction.ArchiveChatAction{Archived: new(true)}})
			case "expire":
				w.now = w.now.Add(49 * time.Hour)
			case "unsubscribe":
				if err := w.Push.Forget(t.Context(), pushID(1)); err != nil {
					t.Fatal(err)
				}
			case "lock":
				h := history(w.j, "x", "locked")
				h.Data.Conversations[0].Locked = new(true)
				event(t, w.Bridge, h)
			case "clear":
				event(t, w.Bridge, &events.ClearChat{JID: w.j, Timestamp: w.now})
			case "revoke":
				live(t, w.Bridge, w.j, "cmd", w.now, &e2e.Message{ProtocolMessage: &e2e.ProtocolMessage{Type: e2e.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: new("a")}}}, false)
			case "pause":
				w.Push.Pause(true)
			}
			if ok, err := w.Push.CanSend(t.Context(), push.Request{Token: pushID(1), Batch: n.ID, Attempt: 1}); ok || err != nil {
				t.Fatal("stale callback", err)
			}
			w.now = w.now.Add(time.Minute)
			w.expect(1, 0)
			if p, _, _ := w.Push.Read(t.Context(), push.ReadInput{BatchID: n.ID}); len(p.Items) != 0 {
				t.Fatal("access not rechecked")
			}
		})
	}
}
