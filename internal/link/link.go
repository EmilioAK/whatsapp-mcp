// Package link defines the local protocol. Only wa-sync has device credentials.
package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"time"
)

const Socket = "/run/wa-live/bridge.sock"
const Library = "/var/lib/wa-index"

type State struct {
	Ready    bool
	Index    string
	Epoch    string
	LastSync string
}
type Action struct {
	SourceChat string   `json:"sourceChatId,omitempty" jsonschema:"Exact source chat ID for forward. Destination is chatId or phone."`
	File       string   `json:"fileId,omitempty" jsonschema:"Private staged file ID for send_attachment"`
	Kind       string   `json:"as,omitempty" jsonschema:"document (default), image or video for a staged file"`
	Latitude   *float64 `json:"latitude,omitempty"`
	Longitude  *float64 `json:"longitude,omitempty"`
	Address    string   `json:"address,omitempty"`
	Name       string   `json:"name,omitempty" jsonschema:"Name for a contact card or static location"`
	Number     string   `json:"contactPhone,omitempty" jsonschema:"International phone number on a shared contact card"`
	Options    []string `json:"options,omitempty" jsonschema:"Two to twelve distinct poll choices"`
	Multiple   bool     `json:"multiple,omitempty" jsonschema:"Allow more than one answer to a new poll"`
	Selections []int    `json:"selections,omitempty" jsonschema:"One-based poll option numbers. A new vote replaces the previous vote."`
	Action     string   `json:"action" jsonschema:"One WhatsApp action, e.g. send, reply, react, edit, revoke, star, archive, mute, mark_read"`
	Chat       string   `json:"chatId,omitempty" jsonschema:"Chat ID from the live archive. Use self for your own messages."`
	Phone      string   `json:"phone,omitempty" jsonschema:"For a new direct message or forward. Use an international number beginning with + instead of chatId."`
	Message    int64    `json:"messageId,omitempty" jsonschema:"Numeric live message ID in this chat for a message action."`
	Text       string   `json:"text,omitempty" jsonschema:"Exact text, reaction emoji, or new group name or description for the requested action."`
}
type Request struct {
	Epoch   string
	Command Action
}
type Result struct {
	OK     bool   `json:"ok"`
	Action string `json:"action"`
	Error  string `json:"error,omitempty"`
	ID     int64  `json:"id,omitempty"`
}
type Client struct{ http *http.Client }

func New(socket string) *Client {
	return &Client{&http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
	}}}}
}

var Closed = errors.New("WhatsApp is offline, paused or not linked. Check the private VPS controls.")
var valid = regexp.MustCompile("^[0-9a-f]{32}$")

func (s State) Path() string {
	if !valid.MatchString(s.Index) {
		return ""
	}
	return filepath.Join(Library, s.Index+".db")
}
func (c *Client) call(ctx context.Context, route string, body any, dest any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://localhost/"+route, bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Closed
	}
	var max int64 = 4096
	if route == "message-batch" {
		max = 32 << 10
	}
	if route == "schedules" || route == "schedule" {
		max = 512 << 10
	}
	if route == "attachment" {
		max = 160 << 10
	}
	return json.NewDecoder(io.LimitReader(resp.Body, max)).Decode(dest)
}
func (c *Client) Check(ctx context.Context) (State, error) {
	var s State
	if c.call(ctx, "state", nil, &s) != nil || !s.Ready || !valid.MatchString(s.Index) || !valid.MatchString(s.Epoch) {
		return State{}, Closed
	}
	return s, nil
}
func (c *Client) Apply(ctx context.Context, cmd Action) (Result, error) {
	s, err := c.Check(ctx)
	if err != nil {
		return Result{}, err
	}
	var res Result
	if c.call(ctx, "action", Request{s.Epoch, cmd}, &res) != nil {
		return Result{}, errors.New("Outcome unknown. Check WhatsApp before trying again.")
	}
	if !res.OK {
		return Result{}, errors.New(res.Error)
	}
	return res, nil
}
