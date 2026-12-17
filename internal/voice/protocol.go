// Package voice is the narrow interface between the device service and an
// isolated, single-recording Codex process. No chat or sender metadata crosses.
package voice

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	Model    = "gpt-6.3-astra"
	Socket   = "/run/wa-voice.sock"
	MaxAudio = 25 << 20
	MaxText  = 128 << 10
	Deadline = 4 * time.Minute
)

type Request struct {
	Check bool   `json:"check,omitempty"`
	MIME  string `json:"mimeType"`
	Audio []byte `json:"audio"`
}
type Result struct {
	State string `json:"state"`
	Text  string `json:"text,omitempty"`
	Model string `json:"model,omitempty"`
	Retry int    `json:"retryAfter,omitempty"`
}

func Fail(kind string) Result { return Result{State: kind} }
func (r Result) Valid() bool {
	return r.State == "done" && r.Model == Model && len(r.Text) <= MaxText && utf8.ValidString(r.Text) && !strings.ContainsRune(r.Text, 0) && strings.TrimSpace(r.Text) != "" && !strings.EqualFold(strings.TrimSpace(r.Text), "NO AUDIO")
}
func Transcribe(ctx context.Context, in Request) Result {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", Socket)
	if err != nil {
		return Fail("worker")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if json.NewEncoder(conn).Encode(in) != nil {
		return Fail("worker")
	}
	var result Result
	if json.NewDecoder(io.LimitReader(conn, MaxText*6+1024)).Decode(&result) != nil {
		return Fail("worker")
	}
	if result.Valid() {
		return result
	}
	switch result.State {
	case "login", "model", "limit", "unsupported", "empty", "unsafe", "temporary", "worker":
		return Result{State: result.State, Retry: max(0, min(result.Retry, 7*86400))}
	}
	return Fail("worker")
}
