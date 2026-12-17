package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
	"example.local/whatsapp-mcp/internal/push"
)

const dbFile = "/var/lib/wa-events/subscriptions.json"

type subscription struct {
	ID, URL, Secret, OldSecret string
	OldUntil, Expires          time.Time
	Queue                      []queued
}
type queued struct {
	ID       string
	Body     json.RawMessage
	Attempts int
	Next     time.Time
}
type storage struct {
	Subscriptions            map[string]subscription
	Incident                 string
	FirstFailure             time.Time
	LastSuccess, LastFailure string
}
type server struct {
	mu       sync.Mutex
	changes  sync.Mutex
	db       storage
	file     string
	deliver  sendFunc
	messages *messageHub
}

func open(file string) (*server, error) {
	s := &server{file: file, deliver: send}
	b, err := os.ReadFile(file)
	if err == nil {
		if json.Unmarshal(b, &s.db) != nil {
			return nil, fmt.Errorf("invalid event storage")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if s.db.Subscriptions == nil {
		s.db.Subscriptions = make(map[string]subscription)
	}
	return s, nil
}
func (s *server) save() bool {
	if monitor.AtomicJSON(s.file, s.db, 0600) != nil {
		log.Print("cannot save event state")
		return false
	}
	return true
}
func (s *server) summary(now time.Time) monitor.Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := monitor.Delivery{LastSuccess: s.db.LastSuccess, LastFailure: s.db.LastFailure}
	if s.messages != nil {
		s.messages.summary(&out, now)
	}
	for _, sub := range s.db.Subscriptions {
		if now.Before(sub.Expires) {
			out.Active++
			out.Pending += len(sub.Queue)
		}
	}
	return out
}

type rpc struct {
	ID      json.RawMessage `json:"id"`
	Version string          `json:"jsonrpc"`
	Modern  bool            `json:"-"`
	Method  string          `json:"method"`
	Params  struct {
		Name      string                             `json:"name"`
		Arguments map[string]json.RawMessage         `json:"arguments"`
		Delivery  struct{ Mode, URL, Secret string } `json:"delivery"`
		TTL       *int64                             `json:"ttlMs"`
	} `json:"params"`
}
type object = map[string]any

func catalog() object {
	return object{"events": []object{{
		"name":        monitor.EventName,
		"description": "A confirmed WhatsApp service outage or the following recovery. Includes service health only, no WhatsApp content. Subscribe to receive both transitions. No filters required.",
		"delivery":    []string{"webhook"},
		"inputSchema": object{"type": "object", "properties": object{}, "additionalProperties": false},
		"payloadSchema": object{"type": "object", "additionalProperties": false, "required": []string{"state", "incident", "reasons"},
			"properties": object{"state": object{"type": "string", "enum": []string{"down", "recovered"}}, "incident": object{"type": "string"}, "reasons": object{"type": "array", "items": object{"type": "string"}}}},
	}}}
}
func response(q rpc, result object, code int, reason string) object {
	v := object{"jsonrpc": "2.0", "id": q.ID}
	if code != 0 {
		v["error"] = object{"code": code, "message": "Event request failed", "data": object{"reason": reason}}
	} else {
		if q.Modern {
			result["resultType"] = "complete"
		}
		v["result"] = result
	}
	return v
}
func (s *server) handle(ctx context.Context, q rpc, now time.Time) object {
	if q.Method == "events/list" {
		c := catalog()
		if s.messages != nil {
			c["events"] = append(c["events"].([]object), push.Definition())
		}
		return response(q, c, 0, "")
	}
	if q.Method != "events/subscribe" && q.Method != "events/unsubscribe" {
		return response(q, nil, -32601, "method")
	}
	if q.Params.Name == push.EventName && s.messages != nil {
		return s.messages.handle(ctx, q, now)
	}
	d := q.Params.Delivery
	if q.Params.Name != monitor.EventName || len(q.Params.Arguments) != 0 || d.Mode != "webhook" {
		return response(q, nil, -32602, "invalid_event")
	}
	if !allowedURL(d.URL) {
		log.Print("event callback outside permitted ChatGPT domains")
		return response(q, nil, -32015, "invalid_url")
	}
	// This deployment has one principal: the authorized personal tunnel.
	// Identity is stable across key rotation, refresh and process restarts.
	hash := sha256.Sum256([]byte("personal\x00" + monitor.EventName + "\x00{}\x00" + d.URL))
	id := "sub_" + hex.EncodeToString(hash[:20])
	s.changes.Lock()
	defer s.changes.Unlock()
	if q.Method == "events/unsubscribe" {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.db.Subscriptions, id)
		if !s.save() {
			return response(q, nil, -32603, "storage")
		}
		log.Print("health subscription removed")
		return response(q, object{}, 0, "")
	}
	if key(d.Secret) == nil {
		return response(q, nil, -32602, "invalid_secret")
	}
	ttl := int64((7 * 24 * time.Hour) / time.Millisecond)
	if q.Params.TTL != nil {
		ttl = min(ttl, *q.Params.TTL)
	}
	if ttl < 1 {
		return response(q, nil, -32602, "invalid_lifetime")
	}
	s.mu.Lock()
	old, exists := s.db.Subscriptions[id]
	full := len(s.db.Subscriptions) >= 8 && !exists
	s.mu.Unlock()
	if full {
		return response(q, nil, -32602, "subscription_limit")
	}
	sub := subscription{ID: id, URL: d.URL, Secret: d.Secret, Expires: now.Add(time.Duration(ttl) * time.Millisecond)}
	if exists && now.Before(old.Expires) {
		sub.OldSecret, sub.OldUntil = old.OldSecret, old.OldUntil
		if old.Secret != sub.Secret {
			sub.OldSecret = old.Secret
			sub.OldUntil = now.Add(5 * time.Minute)
		}
	}
	if reason := verify(ctx, sub, s.deliver); reason != "" {
		log.Printf("health callback verification failed (%s)", reason)
		return response(q, nil, -32015, reason)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.db.Subscriptions[id]; ok && current.Expires.After(now) {
		sub.Queue = current.Queue
	}
	s.db.Subscriptions[id] = sub
	if !s.save() {
		if exists {
			s.db.Subscriptions[id] = old
		} else {
			delete(s.db.Subscriptions, id)
		}
		return response(q, nil, -32603, "storage")
	}
	log.Print("health subscription verified")
	return response(q, object{"id": id, "refreshBefore": sub.Expires.UTC().Format(time.RFC3339Nano), "cursor": nil, "truncated": false}, 0, "")
}
func (s *server) mux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /active", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
		if err != nil || s.messages == nil || !push.ValidToken(string(data)) || !s.messages.active(string(data)) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /summary", func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(s.summary(time.Now())) })
	mux.HandleFunc("POST /rpc", func(w http.ResponseWriter, r *http.Request) {
		var q rpc
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil || json.Unmarshal(b, &q) != nil || q.Version != "2.0" || len(q.ID) == 0 {
			w.WriteHeader(400)
			return
		}
		var meta struct {
			Params struct {
				Meta map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(b, &meta) == nil && meta.Params.Meta["io.modelcontextprotocol/protocolVersion"] == "2026-07-28" {
			q.Modern = true
		}
		result := s.handle(r.Context(), q, time.Now())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	return mux
}
func Run(ctx context.Context) error {
	s, err := open(dbFile)
	if err != nil {
		return err
	}
	if os.Getenv("WA_MESSAGE_PUSH") == "1" {
		s.messages, err = openMessages(ctx, messageFile, push.Socket, send)
		if err != nil {
			// Preserve health delivery if the separate message registry is broken.
			log.Print("message registry unavailable")
		} else {
			s.messages.start()
		}
	}
	_ = os.Remove(monitor.Socket)
	l, err := net.Listen("unix", monitor.Socket)
	if err != nil {
		return err
	}
	defer l.Close()
	if err = os.Chmod(monitor.Socket, 0660); err != nil {
		return err
	}
	srv := &http.Server{Handler: s.mux(), ReadTimeout: 4 * time.Second, WriteTimeout: 18 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go s.worker(ctx)
	err = srv.Serve(l)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
