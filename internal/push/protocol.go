// Package push manages opt-in message notifications. The delivery socket
// never returns text or record IDs. Batch reads use the existing broker.
package push

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

const (
	EventName    = "whatsapp.messages_ready"
	Socket       = "/run/wa-message-events.sock"
	MaxWatches   = 32
	Lifetime     = 7 * 24 * time.Hour
	Retention    = 24 * time.Hour
	Quiet        = 30 * time.Second
	MaxWait      = 2 * time.Minute
	BudgetWindow = 15 * time.Minute
	Budget       = 3
	MaxAttempts  = 9
)

var (
	chatPattern    = regexp.MustCompile("^w[0-9a-f]{20}$")
	tokenPattern   = regexp.MustCompile("^watch_[0-9a-f]{40}$")
	batchPattern   = regexp.MustCompile("^evt_[0-9a-f]{40}$")
	ErrScope       = errors.New("invalid or unavailable message watch")
	ErrUnavailable = errors.New("message batch unavailable")
	ErrSettled     = errors.New("one-shot watch settled")
)

type Filter struct {
	Mode    string `json:"mode"`
	Chat    string `json:"chatId,omitempty"`
	Message int64  `json:"messageId,omitempty"`
}

func (f Filter) Valid() bool {
	if f.Mode == "hourly" {
		return f.Chat == "" && f.Message == 0
	}
	if !chatPattern.MatchString(f.Chat) {
		return false
	}
	switch f.Mode {
	case "burst", "next", "group":
		return f.Message == 0
	case "reply":
		return f.Message > 0 && f.Message <= 9007199254740991
	default:
		return false
	}
}

// Normalize defaults and reject extra or null arguments, including any
// attempted broadening from a chat-scoped watch to an account-wide digest.
func Parse(args map[string]json.RawMessage) (Filter, error) {
	f := Filter{Mode: "burst"}
	for key, v := range args {
		var err error
		switch key {
		case "mode":
			err = json.Unmarshal(v, &f.Mode)
		case "chatId":
			err = json.Unmarshal(v, &f.Chat)
		case "messageId":
			err = json.Unmarshal(v, &f.Message)
		default:
			return Filter{}, ErrScope
		}
		if err != nil || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return Filter{}, ErrScope
		}
	}
	_, chat := args["chatId"]
	_, message := args["messageId"]
	if !f.Valid() || chat != (f.Mode != "hourly") || message != (f.Mode == "reply") {
		return Filter{}, ErrScope
	}
	return f, nil
}

type object = map[string]any

func Definition() map[string]any {
	return object{
		"name":        EventName,
		"description": "New inbound WhatsApp messages for an explicit watch. Use burst for a DM, next for the next DM only, reply for the first quote of one sent message, group for mentions of you or replies to you in a specific group, or hourly only for an explicitly requested digest of all eligible DMs. Muted, archived, self and restricted chats are excluded. Each event contains a batchId for read_message_batch and a count. No message content is pushed.",
		"delivery":    []string{"webhook"},
		"inputSchema": object{"type": "object", "additionalProperties": false, "properties": object{
			"mode":      object{"type": "string", "enum": []string{"burst", "next", "reply", "group", "hourly"}, "description": "Default burst waits for 30 seconds of quiet, normally at most 2 minutes. next and reply fire once immediately. group uses the burst timer. hourly sends at most one combined DM digest per nonempty hour."},
			"chatId":    object{"type": "string", "pattern": chatPattern.String(), "description": "Exact authorized chat ID from wa.chats. Required except for hourly. Omit for hourly."},
			"messageId": object{"type": "integer", "minimum": 1, "maximum": 9007199254740991, "description": "Required only for reply. Numeric ID of a message sent by you in this chat."},
		}},
		"payloadSchema": object{"type": "object", "additionalProperties": false, "required": []string{"batchId", "count"}, "properties": object{
			"batchId": object{"type": "string", "pattern": batchPattern.String()},
			"count":   object{"type": "integer", "minimum": 1},
		}},
	}
}

func ValidToken(token string) bool { return tokenPattern.MatchString(token) }
func ValidBatch(id string) bool    { return batchPattern.MatchString(id) }

// Token is an opaque local generation. A fresh subscription (including
// re-subscription after cancellation) never adopts a previous generation.
type Request struct {
	Token   string   `json:"token,omitempty"`
	Filter  Filter   `json:"filter,omitempty"`
	Expires int64    `json:"expires,omitempty"`
	Refresh bool     `json:"refresh,omitempty"`
	Tokens  []string `json:"tokens,omitempty"`
	Batch   string   `json:"batch,omitempty"`
	Attempt int      `json:"attempt,omitempty"`
	Code    int      `json:"code,omitempty"`
}
type Response struct {
	Status  string   `json:"status"`
	Notice  *Notice  `json:"notice,omitempty"`
	Missing []string `json:"missing,omitempty"`
}

type Notice struct {
	ID      string `json:"id"`
	Sealed  int64  `json:"sealed"`
	Count   int    `json:"count"`
	Attempt int    `json:"attempt"`
}

func (n Notice) Body() ([]byte, error) {
	if !ValidBatch(n.ID) || n.Count < 1 || n.Sealed <= 0 {
		return nil, ErrUnavailable
	}
	// Attempt and signing time are deliberately absent. Retries must be byte-identical.
	return json.Marshal(object{
		"eventId": n.ID, "timestamp": time.UnixMilli(n.Sealed).UTC().Format(time.RFC3339Nano),
		"name": EventName, "cursor": nil, "data": object{"batchId": n.ID, "count": n.Count},
	})
}

type ReadInput struct {
	BatchID   string `json:"batchId" jsonschema:"Exact batchId from whatsapp.messages_ready."`
	PageToken string `json:"pageToken,omitempty" jsonschema:"A nextPageToken or moreTextToken from this batch. Omit for the first six items."`
}
type Item struct {
	ID       int64  `json:"messageId"`
	Chat     string `json:"chatId"`
	At       string `json:"at"`
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	MoreText string `json:"moreTextToken,omitempty"`
}
type Page struct {
	Items []Item `json:"items"`
	Next  string `json:"nextPageToken,omitempty"`
}

// Stats are the only fields the monitoring account can inspect.
type Stats struct {
	Watches  int   `json:"watches"`
	Settled  int   `json:"consumedOneShots,omitempty"`
	Pending  int   `json:"pendingMessages"`
	Accepted int   `json:"acceptedBatches"`
	Unread   int   `json:"acceptedUnreadBatches"`
	Retrying int   `json:"retryingBatches"`
	Failed   int   `json:"failedBatches"`
	Oldest   int64 `json:"oldestPendingSeconds,omitempty"`
	Expired  int64 `json:"expiredMessagesTotal,omitempty"`
}
