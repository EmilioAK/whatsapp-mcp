package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/push"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func batchSocket(t *testing.T, fn http.HandlerFunc) string {
	t.Helper()
	address := "@wa-batch-" + rand.Text()
	l, err := net.Listen("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: fn}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return address
}

func TestMessageBatchReaderMCP(t *testing.T) {
	t.Setenv("WA_MESSAGE_PUSH", "1")
	token := "watch_" + strings.Repeat("a", 40)
	id := "evt_" + strings.Repeat("b", 40)
	epoch := strings.Repeat("1", 32)
	var revoked, changed atomic.Bool
	bridge := batchSocket(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/state":
			st := link.State{Ready: true, Index: strings.Repeat("c", 32), Epoch: epoch}
			if changed.Load() {
				st.Epoch = strings.Repeat("2", 32)
			}
			json.NewEncoder(w).Encode(st)
		case "/message-batch":
			var req link.BatchRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Input.BatchID != id || req.Epoch != epoch {
				w.WriteHeader(404)
				return
			}
			if req.Input.PageToken == "race" {
				changed.Store(true)
			}
			json.NewEncoder(w).Encode(link.BatchResponse{Token: token, Page: push.Page{Items: []push.Item{{ID: 2, Chat: "w" + strings.Repeat("e", 20), At: "2026-12-01T10:00:00Z", Kind: "text", Text: "synthetic item"}}}})
		default:
			w.WriteHeader(404)
		}
	})
	registry := batchSocket(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/active" {
			w.WriteHeader(404)
			return
		}
		v, _ := io.ReadAll(r.Body)
		if string(v) != token || revoked.Load() {
			w.WriteHeader(403)
			return
		}
		w.Write([]byte("ok"))
	})
	s := mcp.NewServer(&mcp.Implementation{Name: "whatsapp", Version: "0"}, nil)
	addBatchReader(s, link.New(bridge), registry)
	h := handler(s, false)
	call := func(handler http.Handler, method, params string) []byte {
		t.Helper()
		req := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"%s","params":%s}`, method, params)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte(token)) {
			t.Fatal("MCP transport or token leak")
		}
		return w.Body.Bytes()
	}
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string
				Annotations struct{ ReadOnlyHint bool }
			}
		}
	}
	if json.Unmarshal(call(handler(liveServer("/unused"), true), "tools/list", "{}"), &listed) != nil || len(listed.Result.Tools) != 9 {
		t.Fatal("live catalog")
	}
	found := false
	for _, tool := range listed.Result.Tools {
		if tool.Name == "read_message_batch" {
			found = tool.Annotations.ReadOnlyHint
		}
	}
	if !found {
		t.Fatal("missing read-only tool")
	}
	read := func(batch, page string, allowed bool) {
		t.Helper()
		raw := call(h, "tools/call", fmt.Sprintf(`{"name":"read_message_batch","arguments":{"batchId":%q,"pageToken":%q}}`, batch, page))
		var reply struct {
			Result struct {
				IsError           bool
				StructuredContent *push.Page
			}
		}
		if json.Unmarshal(raw, &reply) != nil || reply.Result.IsError == allowed {
			t.Fatalf("wrong response %s", raw)
		}
		p := reply.Result.StructuredContent
		if allowed {
			if p == nil || len(p.Items) != 1 || p.Items[0].Text != "synthetic item" {
				t.Fatal("missing page")
			}
		} else if p != nil || bytes.Contains(raw, []byte("synthetic item")) {
			t.Fatal("exposed private page")
		}
	}
	read(id, "", true)
	read("evt_"+strings.Repeat("0", 40), "", false)
	revoked.Store(true)
	read(id, "", false)
	revoked.Store(false)
	read(id, "race", false)
}
