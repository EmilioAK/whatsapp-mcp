package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEventDiscovery(t *testing.T) {
	h := handler(liveServer("/unused"), true)
	for _, method := range []string{"initialize", "server/discover"} {
		body := `{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"check","version":"1"}}}`
		if method == "server/discover" {
			body = `{"jsonrpc":"2.0","id":9,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"check","version":"1"}}}}`
		}
		req := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(body))
		if method == "server/discover" {
			req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
			req.Header.Set("Mcp-Method", method)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var res struct {
			Result struct{ Capabilities map[string]any }
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Result.Capabilities["events"] == nil || res.Result.Capabilities["tools"] == nil {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
	}
}
