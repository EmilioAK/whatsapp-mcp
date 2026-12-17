package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/alerts"
	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/phone"
	"example.local/whatsapp-mcp/internal/push"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	syncAction "go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type roundtrip func(*http.Request) (*http.Response, error)

func (fn roundtrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }
func TestInboxFullRoundtrip(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	idx, e := phone.Open(ctx, dir, "scratch")
	if e != nil {
		t.Fatal(e)
	}
	defer idx.DB.Close()
	idx.Push, e = push.Open(ctx, idx.DB, time.Now)
	if e != nil {
		t.Fatal(e)
	}
	owner := types.NewJID("18005550000", types.DefaultUserServer)
	j := types.NewJID("18005550011", types.DefaultUserServer)
	phonebridge := &phone.Bridge{Index: idx, Client: &whatsmeow.Client{Store: &store.Device{ID: &owner}}}
	receive := func(event any) {
		if e := phonebridge.Handle(ctx, event); e != nil {
			t.Fatal(e)
		}
	}
	inject := func(i int) {
		receive(&events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: j}, ID: fmt.Sprint("dm-", i), PushName: "Synthetic label", Timestamp: time.Now()}, Message: &e2e.Message{Conversation: new(fmt.Sprintf("test-body-%d", i))}})
	}
	inject(0)
	receive(&events.Mute{JID: j, Timestamp: time.Now(), Action: &syncAction.MuteAction{Muted: new(true), MuteEndTimestamp: new(int64(-1))}})
	receive(&events.Archive{JID: j, Timestamp: time.Now(), Action: &syncAction.ArchiveChatAction{Archived: new(true)}})
	epoch := strings.Repeat("a", 32)
	control := batchSocket(t, idx.Push.Handler(func() string { return epoch }).ServeHTTP)
	bridge := batchSocket(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/state":
			json.NewEncoder(w).Encode(link.State{Ready: true, Index: strings.Repeat("d", 32), Epoch: epoch})
		case "/message-batch":
			var q link.BatchRequest
			if json.NewDecoder(r.Body).Decode(&q) != nil || q.Epoch != epoch {
				w.WriteHeader(403)
				return
			}
			p, tok, err := idx.Push.Read(r.Context(), q.Input)
			if err != nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(link.BatchResponse{Token: tok, Page: p})
		default:
			w.WriteHeader(404)
		}
	})
	k := bytes.Repeat([]byte{22}, 32)
	type notif struct {
		ID string
		At time.Time
	}
	received := make(chan notif, 3)
	mock := &http.Client{Transport: roundtrip(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		id := req.Header.Get("webhook-id")
		hash := hmac.New(sha256.New, k)
		hash.Write([]byte(id + "." + req.Header.Get("webhook-timestamp") + "."))
		hash.Write(raw)
		if !hmac.Equal([]byte(req.Header.Get("webhook-signature")), []byte("v1,"+base64.StdEncoding.EncodeToString(hash.Sum(nil)))) {
			t.Error("bad signature")
		}
		var out struct {
			Challenge, Name, EventID string
			Data                     map[string]any
		}
		if json.Unmarshal(raw, &out) != nil {
			t.Error("malformed notification")
		}
		reply := "{}"
		if out.Challenge != "" {
			reply = fmt.Sprintf(`{"challenge":%q}`, out.Challenge)
		} else {
			if len(out.Data) != 2 || out.Name != push.EventName || out.EventID != id || out.Data["batchId"] != id || out.Data["count"] != float64(7) || bytes.Contains(raw, []byte("test-body")) || bytes.Contains(raw, []byte("Synthetic")) {
				t.Error("notice projection mismatch")
			}
			received <- notif{id, time.Now()}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	hub, err := alerts.FixtureHandler(ctx, dir, control, mock)
	if err != nil {
		t.Fatal(err)
	}
	registry := batchSocket(t, hub.ServeHTTP)
	srv := mcp.NewServer(&mcp.Implementation{Name: "whatsapp", Version: "0.7.0"}, nil)
	addBatchReader(srv, link.New(bridge), registry)
	route := withEvents(handler(srv, false), registry)
	call := func(method string, params any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 9, "method": method, "params": params})
		req := httptest.NewRequest("POST", "http://localhost/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		route.ServeHTTP(w, req)
		var resp struct {
			Result map[string]any
			Error  any
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Error != nil || bytes.Contains(w.Body.Bytes(), []byte("watch_")) {
			t.Fatalf("RPC failed for %s", method)
		}
		return resp.Result
	}
	data := map[string]any{"mode": "webhook", "url": "https://chatgpt.com/synthetic", "secret": "whsec_" + base64.StdEncoding.EncodeToString(k)}
	q := map[string]any{"name": push.EventName, "arguments": map[string]string{"mode": "inbox"}, "delivery": data}
	if len(call("events/list", map[string]any{})["events"].([]any)) != 2 {
		t.Fatal("catalog")
	}
	if call("events/subscribe", q)["id"] == nil {
		t.Fatal("no subscription")
	}
	for i := 1; i <= 7; i++ {
		inject(i)
	}
	start := time.Now()
	var event notif
	select {
	case event = <-received:
	case <-time.After(46 * time.Second):
		t.Fatal("no delivery")
	}
	if elapsed := event.At.Sub(start); elapsed < 29*time.Second || elapsed > 45*time.Second {
		t.Fatal("timer", elapsed)
	} else {
		t.Logf("verified HMAC and seven-message delivery after %.2fs", elapsed.Seconds())
	}
	read := func(cursor string) map[string]any {
		return call("tools/call", map[string]any{"name": "read_message_batch", "arguments": map[string]any{"batchId": event.ID, "pageToken": cursor}})
	}
	first := read("")["structuredContent"].(map[string]any)
	second := read(first["nextPageToken"].(string))["structuredContent"].(map[string]any)
	rows := append(first["items"].([]any), second["items"].([]any)...)
	if len(rows) != 7 {
		t.Fatal("missing records")
	}
	for i, raw := range rows {
		item := raw.(map[string]any)
		details := item["inboxContext"].(map[string]any)
		if item["text"] != fmt.Sprintf("test-body-%d", i+1) || details["muted"] != true || details["archived"] != true || details["chatType"] != "direct" {
			t.Fatal("wrong context")
		}
	}
	delete(data, "secret")
	call("events/unsubscribe", q)
	if v := read(""); v["isError"] != true || v["structuredContent"] != nil {
		t.Fatal("read after cancellation")
	}
	if v, e := idx.Push.Stats(ctx); e != nil || v.Watches != 0 || v.Pending != 0 || v.Accepted != 0 {
		t.Fatal("orphaned watch")
	}
	t.Log("verified MCP event registration, two pages with muted/archived context and cancellation")
}
