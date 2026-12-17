package alerts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
)

func sampleRequest() rpc {
	var q rpc
	q.Version = "2.0"
	q.Method = "events/subscribe"
	q.Params.Name = monitor.EventName
	q.Params.Delivery.Mode = "webhook"
	q.Params.Delivery.URL = "https://chatgpt.com/example"
	q.Params.Delivery.Secret = "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	return q
}
func TestOnlyPublicChatGPT(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "192.0.2.1", "192.168.1.1", "10.0.0.1", "169.254.169.254", "::1", "fc00::1", "::ffff:127.0.0.1", "2001:db8::1", "100.64.0.1", "224.1.2.3"} {
		if public(netip.MustParseAddr(ip)) {
			t.Fatal(ip)
		}
	}
	for _, raw := range []string{"http://chatgpt.com/test", "https://user@chatgpt.com/test", "https://chatgpt.com.evil.example", "https://localhost", "https://openai.com:444/", "https://notopenai.com/"} {
		if allowedURL(raw) {
			t.Fatal(raw)
		}
	}
	if !allowedURL("https://api.openai.com/example") {
		t.Fatal("invalid allowlist")
	}
}
func TestSubscriptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	now := time.Now()
	s, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	q := sampleRequest()
	var ids, states, incidents []string
	var responseCode = 503
	fake := func(ctx context.Context, sub subscription, id string, body []byte) (int, []byte) {
		var msg struct {
			Type, Challenge, EventID string
			Data                     struct{ State, Incident string }
		}
		if json.Unmarshal(body, &msg) != nil {
			t.Fatal("malformed request")
		}
		if msg.Type == "verification" {
			if msg.Challenge == "" {
				t.Fatal("missing challenge")
			}
			b, _ := json.Marshal(object{"challenge": msg.Challenge})
			return 200, b
		}
		if id != msg.EventID {
			t.Fatal("signature id mismatch")
		}
		ids = append(ids, id)
		states = append(states, msg.Data.State)
		incidents = append(incidents, msg.Data.Incident)
		return responseCode, nil
	}
	s.deliver = func(context.Context, subscription, string, []byte) (int, []byte) {
		return 200, []byte(`{"challenge":"wrong"}`)
	}
	if s.handle(t.Context(), q, now)["error"] == nil || s.summary(now).Active != 0 {
		t.Fatal("unverified subscription accepted")
	}
	s.deliver = fake
	bad := q
	bad.Params.Delivery.Secret = "bad"
	if s.handle(t.Context(), bad, now)["error"] == nil {
		t.Fatal("bad secret")
	}
	bad = q
	bad.Params.Arguments = map[string]json.RawMessage{"foo": nil}
	if s.handle(t.Context(), bad, now)["error"] == nil {
		t.Fatal("filter mismatch")
	}
	first := s.handle(t.Context(), q, now)["result"].(object)["id"]
	if first == "" || s.summary(now).Active != 1 {
		t.Fatal("missing subscription")
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("unsafe store")
	}
	q.Params.Delivery.Secret = "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32)))
	if s.handle(t.Context(), q, now)["result"].(object)["id"] != first || s.summary(now).Active != 1 {
		t.Fatal("unstable refresh")
	}
	if s.db.Subscriptions[first.(string)].OldSecret == "" {
		t.Fatal("missing rotation overlap")
	}
	down := monitor.Report{Status: "unhealthy", Reasons: []string{"tunnel_not_polling"}}
	healthy := monitor.Report{Status: "healthy"}
	s.observe(now, down)
	s.observe(now.Add(20*time.Second), healthy)
	if s.summary(now).Pending != 0 {
		t.Fatal("alerted for transient failure")
	}
	s.observe(now.Add(time.Minute), down)
	s.observe(now.Add(130*time.Second), down)
	s.observe(now.Add(140*time.Second), down)
	if s.summary(now).Pending != 1 {
		t.Fatal("expected exactly one alert")
	}
	s.flush(t.Context(), now.Add(141*time.Second))
	s, err = open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.deliver = fake
	responseCode = 200
	s.flush(t.Context(), now.Add(142*time.Second))
	if len(ids) != 1 {
		t.Fatal("retry backoff ignored")
	}
	s.flush(t.Context(), now.Add(160*time.Second))
	s.observe(now.Add(161*time.Second), healthy)
	s.observe(now.Add(162*time.Second), healthy)
	s.flush(t.Context(), now.Add(163*time.Second))
	if !slices.Equal(states, []string{"down", "down", "recovered"}) || ids[0] != ids[1] || incidents[0] != incidents[2] || ids[1] == ids[2] {
		t.Fatal("invalid event sequence")
	}
	if s.summary(now).Pending != 0 {
		t.Fatal("queue not drained")
	}
	if s.summary(now.Add(8*24*time.Hour)).Active != 0 {
		t.Fatal("subscription didn't expire")
	}
	q.Method = "events/unsubscribe"
	q.Params.Delivery.Secret = ""
	for range 2 {
		if s.handle(t.Context(), q, now)["error"] != nil {
			t.Fatal("unsubscribe failed")
		}
	}
	if s.summary(now).Active != 0 {
		t.Fatal("unsubscribe lost")
	}
}
func TestImmediateLogoutAndRevocation(t *testing.T) {
	s, _ := open(filepath.Join(t.TempDir(), "state"))
	now := time.Now()
	s.db.Subscriptions["id"] = subscription{ID: "id", Expires: now.Add(time.Hour)}
	s.deliver = func(context.Context, subscription, string, []byte) (int, []byte) { return 410, nil }
	s.observe(now, monitor.Report{Status: "unhealthy", Reasons: []string{"session_ended"}})
	if s.summary(now).Pending != 1 {
		t.Fatal("missing logout event")
	}
	s.flush(t.Context(), now)
	if s.summary(now).Active != 0 {
		t.Fatal("410 should remove subscription")
	}
}
