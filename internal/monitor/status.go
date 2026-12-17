// Package monitor exposes operational metadata only. It never needs a device
// identity, chat identifier, message body, or a credential.
package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"example.local/whatsapp-mcp/internal/push"
)

const (
	Version   = "0.7.0"
	File      = "/run/wa-watch/health.json"
	Socket    = "/run/wa-events/notify.sock"
	EventName = "whatsapp.health_changed"
	Stale     = 150 * time.Second
)

type Phone struct {
	Inbox            *push.Stats `json:"messagePush,omitempty"`
	InboxFailed      bool        `json:"messagePushFailed,omitempty"`
	VoicePending     int         `json:"voicePending,omitempty"`
	VoiceComplete    int         `json:"voiceComplete,omitempty"`
	VoiceUnavailable int         `json:"voiceUnavailable,omitempty"`
	VoiceIssue       string      `json:"voiceIssue,omitempty"`
	ScheduleReview   int         `json:"scheduleReview,omitempty"`
	OutboxFailed     bool        `json:"outboxFailed,omitempty"`
	Phase            string      `json:"phase"`
	Authenticated    bool        `json:"authenticated"`
	Connected        bool        `json:"connected"`
	Paused           bool        `json:"paused"`
	DatabaseOK       bool        `json:"databaseOK"`
	SyncFailed       bool        `json:"syncFailed"`
	KeepAliveFailed  bool        `json:"keepAliveFailed"`
	LastIndexWrite   string      `json:"lastIndexWrite,omitempty"`
	Whatsmeow        string      `json:"whatsmeowVersion"`
}
type Delivery struct {
	Messages       int    `json:"messageSubscriptions"`
	MessageReady   bool   `json:"messageDeliveryReady"`
	LastMessage    string `json:"lastMessageDelivery,omitempty"`
	MessageFailure string `json:"lastMessageFailure,omitempty"`
	Active         int    `json:"subscriptions"`
	Pending        int    `json:"pending"`
	LastSuccess    string `json:"lastDelivery,omitempty"`
	LastFailure    string `json:"lastFailure,omitempty"`
}
type Report struct {
	Status        string   `json:"status"`
	CheckedAt     string   `json:"checkedAt"`
	Reasons       []string `json:"reasons"`
	Phone         Phone    `json:"phone"`
	TunnelReady   bool     `json:"tunnelReady"`
	BrokerReady   bool     `json:"brokerReady"`
	Sandbox       string   `json:"sandbox"`
	AvailableMiB  int64    `json:"availableMiB"`
	Version       string   `json:"mcpVersion"`
	TunnelVersion string   `json:"tunnelVersion"`
	EventsReady   bool     `json:"eventsReady"`
	Events        Delivery `json:"events"`
}

func Time(t time.Time) string { return t.UTC().Format(time.RFC3339) }
func Read(path string, now time.Time) Report {
	var r Report
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	t, parseErr := time.Parse(time.RFC3339, r.CheckedAt)
	if err != nil || parseErr != nil || now.Sub(t) > Stale || t.After(now.Add(15*time.Second)) || r.Status == "" {
		r.Status = "unhealthy"
		r.Reasons = []string{"monitor_stale"}
	}
	return r
}

// AtomicJSON keeps the previous complete file on disk if a write fails.
func AtomicJSON(path string, value any, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(value); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func Call(ctx context.Context, socket, route string, request []byte) ([]byte, error) {
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
	}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	verb := "GET"
	if request != nil {
		verb = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, verb, "http://localhost"+route, bytes.NewReader(request))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("upstream status %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, 1<<20))
}
