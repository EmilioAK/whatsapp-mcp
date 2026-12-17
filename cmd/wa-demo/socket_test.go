package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPrivateSocket(t *testing.T) {
	t.Setenv("LISTEN_PID", "0")
	if serveSocket(t.Context(), nil, false) == nil {
		t.Fatal("accepted missing socket")
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	h := handler(server, false)
	for _, tc := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"GET", "/healthz", "", 200, "synthetic"},
		{"POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, 200, `"tools"`},
		{"GET", "/mcp", "", 405, ""},
		{"GET", "/", "", 404, ""},
	} {
		r := httptest.NewRequest(tc.method, "http://localhost"+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func TestLiveTools(t *testing.T) {
	h := handler(liveServer("/unused"), true)
	for _, item := range []struct{ path, body, want string }{
		{"/healthz", "", "whatsapp"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "whatsapp_action"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "download_attachment"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "stage_attachment"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "openai/fileParams"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "whatsapp_group"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "schedule_message"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "list_schedules"},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`, attachmentURI},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://whatsapp/attachment-v1.html"}}`, "ui/download-file"},
	} {
		method := "POST"
		if item.body == "" {
			method = "GET"
		}
		r := httptest.NewRequest(method, "http://localhost"+item.path, strings.NewReader(item.body))
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), item.want) || strings.Contains(w.Body.String(), "synthetic") {
			t.Fatalf("bad live metadata %s", w.Body.String())
		}
	}
}
