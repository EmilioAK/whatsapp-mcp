package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
)

// The pinned SDK supports both discovery versions but doesn't model the
// draft events capability. Extend only the discovery JSON and three event
// methods on the existing authenticated Unix transport.
type discovery struct {
	header http.Header
	status int
	bytes.Buffer
}

func (d *discovery) Header() http.Header { return d.header }
func (d *discovery) WriteHeader(code int) {
	if d.status == 0 {
		d.status = code
	}
}
func (d *discovery) Flush()                      {}
func (d *discovery) Write(p []byte) (int, error) { d.WriteHeader(200); return d.Buffer.Write(p) }
func withEvents(next http.Handler, socket string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			next.ServeHTTP(w, r)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		var q struct {
			Method  string          `json:"method"`
			ID      json.RawMessage `json:"id"`
			Version string          `json:"jsonrpc"`
		}
		if json.Unmarshal(data, &q) != nil || q.Version != "2.0" || len(q.ID) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		switch q.Method {
		case "server/discover", "initialize":
			rec := &discovery{header: make(http.Header)}
			next.ServeHTTP(rec, r)
			body := rec.Bytes()
			var msg map[string]any
			if rec.status == 200 && json.Unmarshal(body, &msg) == nil {
				result, _ := msg["result"].(map[string]any)
				caps, _ := result["capabilities"].(map[string]any)
				if caps != nil {
					caps["events"] = map[string]any{}
					msg["id"] = q.ID
					if updated, err := json.Marshal(msg); err == nil {
						body = updated
					}
				}
			}
			for k, v := range rec.header {
				w.Header()[k] = v
			}
			w.Header().Del("Content-Length")
			if rec.status > 0 {
				w.WriteHeader(rec.status)
			}
			_, _ = w.Write(body)
		case "events/list", "events/subscribe", "events/unsubscribe":
			ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
			defer cancel()
			body, err := monitor.Call(ctx, socket, "/rpc", data)
			fmt.Fprintf(os.Stderr, "%s available=%t\n", q.Method, err == nil)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "error": map[string]any{"code": -32603, "message": "Event service unavailable"}})
				return
			}
			_, _ = w.Write(body)
		default:
			next.ServeHTTP(w, r)
		}
	})
}
