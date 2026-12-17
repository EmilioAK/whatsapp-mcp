package alerts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
	"example.local/whatsapp-mcp/internal/phone"
	"example.local/whatsapp-mcp/internal/push"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func unixTest(t *testing.T, handler http.Handler) string {
	t.Helper()
	address := randomID("@wa-test-")
	l, err := net.Listen("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return address
}
func TestMessageEventLifecycle(t *testing.T) {
	for _, mode := range []string{"next", "inbox"} {
		t.Run(mode, func(t *testing.T) { exerciseMessageEvent(t, mode) })
	}
}
func exerciseMessageEvent(t *testing.T, mode string) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	idx, err := phone.Open(ctx, dir, "account-one")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.DB.Close()
	var elapsed atomic.Int64
	idx.Push, err = push.Open(ctx, idx.DB, func() time.Time { return time.Now().Add(time.Duration(elapsed.Load())) })
	if err != nil {
		t.Fatal(err)
	}
	me := types.NewJID("18005550000", types.DefaultUserServer)
	j := types.NewJID("18005550011", types.DefaultUserServer)
	bridge := &phone.Bridge{Index: idx, Client: &whatsmeow.Client{Store: &store.Device{ID: &me}}}
	inject := func(mid string) {
		ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: j}, ID: mid, Timestamp: time.Now()}, Message: &e2e.Message{Conversation: new("PRIVATE content")}}
		if err := bridge.Handle(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	inject("existing")
	var chat string
	if err = idx.DB.QueryRow("SELECT id FROM chats").Scan(&chat); err != nil {
		t.Fatal(err)
	}
	control := unixTest(t, idx.Push.Handler(func() string { return "epoch" }))
	callback := sampleRequest()
	callback.Params.Name = push.EventName
	callback.Params.Arguments = map[string]json.RawMessage{"chatId": json.RawMessage(fmt.Sprintf("%q", chat)), "mode": json.RawMessage(`"next"`)}
	if mode == "inbox" {
		callback.Params.Arguments = map[string]json.RawMessage{"mode": json.RawMessage(`"inbox"`)}
	}
	key1 := callback.Params.Delivery.Secret
	key2 := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	messages := make(chan []byte, 4)
	var challenges atomic.Int32
	// Intercept the signed HTTP request before any DNS or network access.
	fake := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		id := r.Header.Get("webhook-id")
		ts := r.Header.Get("webhook-timestamp")
		sig := r.Header.Get("webhook-signature")
		if r.Method != "POST" || ts == "" || id == "" || r.Header.Get("X-MCP-Subscription-Id") == "" || (!strings.Contains(sig, signature(key1, id, ts, raw)) && !strings.Contains(sig, signature(key2, id, ts, raw))) {
			t.Error("missing or invalid signature")
		}
		var event struct{ Type, Challenge, Name, EventID string }
		if err = json.Unmarshal(raw, &event); err != nil {
			return nil, err
		}
		var body []byte
		if event.Type == "verification" {
			challenges.Add(1)
			body, _ = json.Marshal(object{"challenge": event.Challenge})
		} else {
			if event.Name != push.EventName || event.EventID != id || bytes.Contains(raw, []byte(chat)) || bytes.Contains(raw, []byte("PRIVATE")) || !strings.Contains(sig, signature(key1, id, ts, raw)) || !strings.Contains(sig, signature(key2, id, ts, raw)) {
				t.Error("wrong envelope or rotation overlap")
			}
			messages <- raw
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
	})}
	deliver := func(c context.Context, s subscription, id string, data []byte) (int, []byte) {
		return sendVia(c, fake, s, id, data)
	}
	h, err := openMessages(ctx, filepath.Join(dir, "messages.json"), control, deliver)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := open(filepath.Join(dir, "health.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.messages = h
	h.reconcile()
	rpcSocket := unixTest(t, srv.mux())
	invoke := func(q rpc) map[string]any {
		t.Helper()
		q.ID = json.RawMessage("1")
		args, _ := json.Marshal(q)
		raw, err := monitor.Call(ctx, rpcSocket, "/rpc", args)
		var out map[string]any
		if err != nil || json.Unmarshal(raw, &out) != nil {
			t.Fatal("rpc failed", err)
		}
		return out
	}
	list := callback
	list.Method = "events/list"
	if events := invoke(list)["result"].(object)["events"].([]any); len(events) != 2 {
		t.Fatal("catalog")
	}
	bad := callback
	bad.Params.Arguments = map[string]json.RawMessage{}
	if invoke(bad)["error"] == nil || challenges.Load() != 0 {
		t.Fatal("accepted wildcard")
	}
	first := invoke(callback)
	if first["error"] != nil {
		t.Fatal("subscribe", first["error"])
	}
	id := first["result"].(object)["id"].(string)
	sub := h.current(id)
	if !h.active(sub.Token) || challenges.Load() != 1 || !strings.HasPrefix(id, "sub_") {
		t.Fatal("registration")
	}
	if v := invoke(callback); v["error"] != nil || v["result"].(object)["id"] != id || challenges.Load() != 1 || h.current(id).Token != sub.Token {
		t.Fatal("identical request sent another challenge or created a new lease")
	}
	if !h.verifiedAt(sub, sub.VerifiedAt.Add(5*time.Minute)).IsZero() {
		t.Fatal("stale callback verification")
	}
	callback.Params.Delivery.Secret = key2
	if v := invoke(callback); v["error"] != nil || v["result"].(object)["id"] != id || h.current(id).Token != sub.Token || challenges.Load() != 2 {
		t.Fatal("refresh identity changed")
	}
	if v := srv.summary(time.Now()); v.Active != 0 || v.Messages != 1 || !v.MessageReady {
		t.Fatal("message watch counted for outage", v)
	}
	srv.observe(time.Now(), monitor.Report{Status: "unhealthy", Reasons: []string{"session_ended"}})
	if len(srv.db.Subscriptions) != 0 {
		t.Fatal("health cross routing")
	}
	st, err := os.Stat(h.file)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("unsafe credentials")
	}
	stored, _ := os.ReadFile(h.file)
	if bytes.Contains(stored, []byte(chat)) || bytes.Contains(stored, []byte("PRIVATE")) {
		t.Fatal("content in registry")
	}
	if _, err = monitor.Call(ctx, rpcSocket, "/active", []byte(sub.Token)); err != nil {
		t.Fatal("unknown lease")
	}
	// An explicit subscription starts now. The old row is never sent.
	if s, e := idx.Push.Stats(ctx); e != nil || s.Pending != 0 || s.Accepted != 0 {
		t.Fatal("historical data fired")
	}
	inject("message")
	if mode == "inbox" {
		elapsed.Add(int64(push.Quiet))
		idx.Push.Wake()
	}
	var event struct{ Data struct{ BatchID string } }
	select {
	case raw := <-messages:
		if json.Unmarshal(raw, &event) != nil || !push.ValidBatch(event.Data.BatchID) {
			t.Fatal("missing batch ID")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missing callback")
	}
	page, token, err := idx.Push.Read(ctx, push.ReadInput{BatchID: event.Data.BatchID})
	if err != nil || token != sub.Token || len(page.Items) != 1 || page.Items[0].Text != "PRIVATE content" {
		t.Fatal("batch not readable", err)
	}
	inject("after-first")
	if mode == "inbox" {
		if s, e := idx.Push.Stats(ctx); e != nil || s.InboxWatches != 1 || s.Pending+s.Accepted != 2 || page.Items[0].Context == nil {
			t.Fatal("inbox stopped after first callback")
		}
		elapsed.Add(int64(push.Quiet))
		idx.Push.Wake()
		var second struct{ Data struct{ BatchID string } }
		select {
		case raw := <-messages:
			if json.Unmarshal(raw, &second) != nil || !push.ValidBatch(second.Data.BatchID) || second.Data.BatchID == event.Data.BatchID {
				t.Fatal("second batch did not have a new ID")
			}
		case <-time.After(4 * time.Second):
			t.Fatal("continuous watch did not fire again")
		}
	} else if s, e := idx.Push.Stats(ctx); e != nil || s.Pending+s.Accepted != 1 {
		t.Fatal("one-shot repeated")
	}
	// Force serialization with the outstanding callback before re-opening state.
	h.lane(id).Lock()
	h.lane(id).Unlock()
	reopened, err := openMessages(ctx, h.file, control, deliver)
	if err != nil || !reopened.active(sub.Token) || reopened.state.LastSuccess == "" {
		t.Fatal("state was not durable", err)
	}
	callback.Method = "events/unsubscribe"
	callback.Params.Delivery.Secret = ""
	for range 2 {
		if invoke(callback)["error"] != nil {
			t.Fatal("non-idempotent unsubscribe")
		}
	}
	if _, err = monitor.Call(ctx, rpcSocket, "/active", []byte(sub.Token)); err == nil {
		t.Fatal("active after cancel")
	}
	if _, _, err = idx.Push.Read(ctx, push.ReadInput{BatchID: event.Data.BatchID}); err == nil {
		t.Fatal("read after unsubscribe")
	}
	if len(messages) > 0 {
		t.Fatal("duplicate callback")
	}
}

// A digest has no chat ID. Even a renewal of this broad scope must be
// rejected after the device archive has changed, including across restart.
func TestMessageEventDeviceReplacement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	var replaced atomic.Bool
	var registered atomic.Int32
	socket := unixTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q push.Request
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			w.WriteHeader(400)
			return
		}
		answer := push.Response{Status: "ok"}
		switch r.URL.Path {
		case "/register":
			registered.Add(1)
		case "/next":
			answer.Status = "settled"
		case "/reconcile":
			if replaced.Load() {
				answer.Missing = q.Tokens
			}
		}
		json.NewEncoder(w).Encode(answer)
	}))
	callback := sampleRequest()
	callback.Params.Name = push.EventName
	callback.Params.Arguments = map[string]json.RawMessage{"mode": json.RawMessage(`"hourly"`)}
	var allow atomic.Bool
	deliver := func(_ context.Context, _ subscription, _ string, body []byte) (int, []byte) {
		if !allow.Load() {
			return 200, []byte(`{"challenge":"wrong"}`)
		}
		var v struct{ Challenge string }
		if json.Unmarshal(body, &v) != nil || v.Challenge == "" {
			t.Error("wrong challenge")
		}
		ack, _ := json.Marshal(object{"challenge": v.Challenge})
		return 200, ack
	}
	file := filepath.Join(dir, "subscriptions.json")
	h, err := openMessages(ctx, file, socket, deliver)
	if err != nil {
		t.Fatal(err)
	}
	if res := h.handle(ctx, callback, time.Now()); res["error"] == nil || registered.Load() != 0 {
		t.Fatal("unverified callback activated")
	}
	allow.Store(true)
	result := h.handle(ctx, callback, time.Now())
	if result["error"] != nil || registered.Load() != 1 {
		t.Fatal("valid watch refused")
	}
	id := result["result"].(object)["id"].(string)
	sub := h.current(id)
	replaced.Store(true)
	h.reconcile()
	if h.active(sub.Token) {
		t.Fatal("old subscription survived device replacement")
	}
	after, err := openMessages(ctx, file, socket, deliver)
	if err != nil {
		t.Fatal(err)
	}
	if res := after.handle(ctx, callback, time.Now()); res["error"] == nil || registered.Load() != 1 {
		t.Fatal("previous watch transferred to replacement")
	}
	callback.Method = "events/unsubscribe"
	if res := after.handle(ctx, callback, time.Now()); res["error"] != nil {
		t.Fatal("could not forget expired device")
	}
}
