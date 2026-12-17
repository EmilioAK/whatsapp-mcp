package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sync"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
	"example.local/whatsapp-mcp/internal/push"
)

// Never put message subscriptions in the old health registry. This preserves
// the meaning of its counters and makes a rollback to a health-only binary safe.
const messageFile = "/var/lib/wa-events/message-subscriptions.json"

type messageSubscription struct {
	subscription
	Token      string
	VerifiedAt time.Time
}
type messageState struct {
	Subscriptions map[string]messageSubscription
	// A refresh from a task bound to a previous device must not start
	// monitoring its replacement. Retain only the hashed ID and expiry.
	Lost                     map[string]time.Time `json:",omitempty"`
	LastSuccess, LastFailure string
}
type messageHub struct {
	ctx          context.Context
	file, socket string
	deliver      sendFunc
	mu           sync.Mutex
	state        messageState
	ready        bool
	// Ordering is lane, membership, mu. HTTPS never holds the membership
	// lock or the health worker's locks. Unsubscribe serializes with delivery.
	lanes      [256]sync.Mutex
	membership sync.Mutex
}

func openMessages(ctx context.Context, file, socket string, deliver sendFunc) (*messageHub, error) {
	h := &messageHub{ctx: ctx, file: file, socket: socket, deliver: deliver}
	raw, err := os.ReadFile(file)
	if err == nil {
		if json.Unmarshal(raw, &h.state) != nil || h.state.Subscriptions == nil || len(h.state.Subscriptions) > push.MaxWatches {
			return nil, errors.New("invalid message event registry")
		}
		for id, sub := range h.state.Subscriptions {
			if id != sub.ID || !push.ValidToken(sub.Token) || !allowedURL(sub.URL) || key(sub.Secret) == nil || len(sub.Queue) != 0 {
				return nil, errors.New("invalid message event subscription")
			}
		}
	} else if os.IsNotExist(err) {
		h.state.Subscriptions = make(map[string]messageSubscription)
	} else {
		return nil, err
	}
	if h.state.Lost == nil {
		h.state.Lost = make(map[string]time.Time)
	}
	return h, nil
}
func (h *messageHub) lane(id string) *sync.Mutex { return &h.lanes[sha256.Sum256([]byte(id))[0]] }
func (h *messageHub) call(ctx context.Context, path string, q push.Request) push.Response {
	timeout := 3 * time.Second
	if path == "/next" {
		timeout = 20 * time.Second
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, _ := json.Marshal(q)
	data, err := monitor.Call(c, h.socket, path, raw)
	var res push.Response
	if err != nil || json.Unmarshal(data, &res) != nil {
		return push.Response{Status: "unavailable"}
	}
	return res
}
func (h *messageHub) saveLocked() bool {
	if monitor.AtomicJSON(h.file, h.state, 0600) != nil {
		h.ready = false
		log.Print("cannot save message event registry")
		return false
	}
	return true
}
func (h *messageHub) current(id string) messageSubscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state.Subscriptions[id]
}
func (h *messageHub) active(token string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range h.state.Subscriptions {
		if sub.Token == token && time.Now().Before(sub.Expires) {
			return true
		}
	}
	return false
}

// The personal tunnel has a single principal. Reuse a recent verification
// only for the same endpoint and signing key while its lease is still live.
// A key change always verifies the new secret. A cache hit never extends
// the verification window.
func (h *messageHub) verifiedAt(sub messageSubscription, now time.Time) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range h.state.Subscriptions {
		if v.URL == sub.URL && v.Secret == sub.Secret && now.Before(v.Expires) &&
			!v.VerifiedAt.After(now) && now.Sub(v.VerifiedAt) < 5*time.Minute {
			return v.VerifiedAt
		}
	}
	return time.Time{}
}
func (h *messageHub) summary(out *monitor.Delivery, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out.MessageReady = h.ready
	out.LastMessage = h.state.LastSuccess
	out.MessageFailure = h.state.LastFailure
	for _, sub := range h.state.Subscriptions {
		if now.Before(sub.Expires) {
			out.Messages++
		}
	}
}
func (h *messageHub) handle(ctx context.Context, q rpc, now time.Time) object {
	d := q.Params.Delivery
	f, err := push.Parse(q.Params.Arguments)
	if err != nil || d.Mode != "webhook" {
		return response(q, nil, -32602, "invalid_message_watch")
	}
	if !allowedURL(d.URL) {
		return response(q, nil, -32015, "invalid_url")
	}
	args, _ := json.Marshal(f)
	hash := sha256.Sum256([]byte("personal\x00" + push.EventName + "\x00" + string(args) + "\x00" + d.URL))
	id := "sub_" + hex.EncodeToString(hash[:20])
	lane := h.lane(id)
	lane.Lock()
	defer lane.Unlock()
	h.mu.Lock()
	old := h.state.Subscriptions[id]
	lost := now.Before(h.state.Lost[id])
	h.mu.Unlock()
	if q.Method == "events/unsubscribe" {
		if old.Token != "" && !h.remove(ctx, old) {
			return response(q, nil, -32603, "storage")
		}
		if lost {
			h.mu.Lock()
			delete(h.state.Lost, id)
			saved := h.saveLocked()
			h.mu.Unlock()
			if !saved {
				return response(q, nil, -32603, "storage")
			}
		}
		return response(q, object{}, 0, "")
	}
	if lost {
		return response(q, nil, -32602, "unavailable_watch_target")
	}
	if key(d.Secret) == nil {
		return response(q, nil, -32602, "invalid_secret")
	}
	ttl := push.Lifetime.Milliseconds()
	if q.Params.TTL != nil {
		ttl = min(ttl, *q.Params.TTL)
	}
	if ttl < 1 {
		return response(q, nil, -32602, "invalid_lifetime")
	}
	expires := now.Add(time.Duration(ttl) * time.Millisecond).Truncate(time.Millisecond)
	sub := messageSubscription{subscription: subscription{ID: id, Expires: expires, URL: d.URL, Secret: d.Secret}, Token: randomID("watch_")}
	refresh := old.Token != "" && now.Before(old.Expires)
	if refresh {
		sub.Token = old.Token
		sub.OldSecret, sub.OldUntil = old.OldSecret, old.OldUntil
		if old.Secret != sub.Secret {
			sub.OldSecret = old.Secret
			sub.OldUntil = now.Add(5 * time.Minute)
		}
	}
	req := push.Request{Filter: f, Token: sub.Token, Expires: expires.UnixMilli(), Refresh: refresh}
	// Refuse an unavailable target before initiating any outbound verification.
	if code := h.call(ctx, "/validate", req).Status; code != "ok" {
		return watchError(q, code)
	}
	if sub.VerifiedAt = h.verifiedAt(sub, now); sub.VerifiedAt.IsZero() {
		if reason := verify(ctx, sub.subscription, h.deliver); reason != "" {
			return response(q, nil, -32015, reason)
		}
		sub.VerifiedAt = time.Now().UTC()
	}
	h.membership.Lock()
	defer h.membership.Unlock()
	h.mu.Lock()
	full := len(h.state.Subscriptions)+len(h.state.Lost) >= push.MaxWatches && h.state.Subscriptions[id].Token == ""
	h.mu.Unlock()
	if full {
		return response(q, nil, -32602, "subscription_limit")
	}
	if code := h.call(ctx, "/register", req).Status; code != "ok" {
		return watchError(q, code)
	}
	h.mu.Lock()
	h.state.Subscriptions[id] = sub
	saved := h.saveLocked()
	if !saved {
		if old.Token == "" {
			delete(h.state.Subscriptions, id)
		} else {
			h.state.Subscriptions[id] = old
		}
	}
	h.mu.Unlock()
	if !saved {
		if !refresh {
			h.call(ctx, "/forget", req)
		}
		return response(q, nil, -32603, "storage")
	}
	if !refresh {
		if old.Token != "" {
			h.call(ctx, "/forget", push.Request{Token: old.Token})
		}
		go h.run(id, sub.Token)
	}
	log.Print("message subscription verified")
	return response(q, object{"id": id, "refreshBefore": expires.UTC().Format(time.RFC3339Nano), "cursor": nil, "truncated": false}, 0, "")
}
func watchError(q rpc, status string) object {
	if status == "invalid" {
		return response(q, nil, -32602, "unavailable_watch_target")
	}
	return response(q, nil, -32603, "message_service_unavailable")
}

// Call under the lane lock. Invalidate the credential registry first. If
// wa-sync is down its orphan is pruned during reconciliation. Reads also
// verify the live registry so no orphan can grant access.
func (h *messageHub) remove(ctx context.Context, sub messageSubscription) bool {
	h.membership.Lock()
	defer h.membership.Unlock()
	h.mu.Lock()
	if h.state.Subscriptions[sub.ID].Token != sub.Token {
		h.mu.Unlock()
		return true
	}
	delete(h.state.Subscriptions, sub.ID)
	saved := h.saveLocked()
	h.mu.Unlock()
	h.call(ctx, "/forget", push.Request{Token: sub.Token})
	return saved
}

func (h *messageHub) start() {
	h.mu.Lock()
	for id, sub := range h.state.Subscriptions {
		if time.Now().Before(sub.Expires) {
			go h.run(id, sub.Token)
		}
	}
	h.mu.Unlock()
	go h.maintain()
}
func (h *messageHub) maintain() {
	for {
		h.reconcile()
		delay := time.Minute
		h.mu.Lock()
		if !h.ready {
			delay = 5 * time.Second
		}
		h.mu.Unlock()
		select {
		case <-h.ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
func (h *messageHub) reconcile() {
	h.membership.Lock()
	defer h.membership.Unlock()
	h.mu.Lock()
	now := time.Now()
	var tokens []string
	changed := false
	for id, expires := range h.state.Lost {
		if !now.Before(expires) {
			delete(h.state.Lost, id)
			changed = true
		}
	}
	for id, sub := range h.state.Subscriptions {
		if !now.Before(sub.Expires) {
			delete(h.state.Subscriptions, id)
			changed = true
			continue
		}
		if sub.OldSecret != "" && !now.Before(sub.OldUntil) {
			sub.OldSecret = ""
			h.state.Subscriptions[id] = sub
			changed = true
		}
		tokens = append(tokens, sub.Token)
	}
	h.mu.Unlock()
	res := h.call(h.ctx, "/reconcile", push.Request{Tokens: tokens})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = res.Status == "ok"
	if h.ready {
		for _, token := range res.Missing {
			for id, sub := range h.state.Subscriptions {
				if sub.Token == token {
					delete(h.state.Subscriptions, id)
					h.state.Lost[id] = sub.Expires
					h.state.LastFailure = monitor.Time(now)
					changed = true
					log.Print("message subscription lost device scope")
				}
			}
		}
	}
	if changed {
		h.saveLocked()
	}
}

func (h *messageHub) run(id, token string) {
	for h.ctx.Err() == nil {
		sub := h.current(id)
		if sub.Token != token || !time.Now().Before(sub.Expires) {
			return
		}
		// A local, blocking wait wakes on a committed insert or deadline. No
		// inbound network listener and no ChatGPT run while the inbox is idle.
		res := h.call(h.ctx, "/next", push.Request{Token: token})
		switch {
		case res.Status == "settled":
			// Keep the read lease and consumed marker until cancellation or
			// expiry. A refresh must never re-arm a one-shot automatically.
			return
		case res.Status == "idle":
			continue
		case res.Status == "ok" && res.Notice != nil:
			h.dispatch(id, token, *res.Notice)
		default:
			select {
			case <-h.ctx.Done():
				return
			case <-time.After(4 * time.Second):
			}
		}
	}
}
func (h *messageHub) dispatch(id, token string, n push.Notice) {
	lane := h.lane(id)
	lane.Lock()
	defer lane.Unlock()
	sub := h.current(id)
	if sub.Token != token || !time.Now().Before(sub.Expires) {
		return
	}
	body, err := n.Body()
	if err != nil || len(body) > 512 {
		return
	}
	req := push.Request{Token: token, Batch: n.ID, Attempt: n.Attempt}
	if h.call(h.ctx, "/check", req).Status != "ok" || !time.Now().Before(sub.Expires) {
		return
	}
	code, _ := h.deliver(h.ctx, sub.subscription, n.ID, body)
	if h.ctx.Err() != nil {
		return
	}
	req.Code = code
	res := h.call(h.ctx, "/finish", req)
	h.mu.Lock()
	if code/100 == 2 && res.Status == "ok" {
		h.state.LastSuccess = monitor.Time(time.Now())
		log.Print("message event accepted")
	} else {
		h.state.LastFailure = monitor.Time(time.Now())
		log.Printf("message event failure (%d), attempt %d", code, n.Attempt)
	}
	h.saveLocked()
	h.mu.Unlock()
	if code == 410 || code == 401 || code == 403 {
		h.remove(h.ctx, sub)
	}
}
