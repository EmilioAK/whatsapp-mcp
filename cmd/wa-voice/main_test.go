package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/voice"
)

func TestSyntheticCodex(t *testing.T) {
	dir := os.Getenv("WA_SYNTHETIC_CLIPS")
	if dir == "" {
		t.Skip("requires separate synthetic voice fixtures and a signed-in CLI")
	}
	ready := transcribe(t.Context(), voice.Request{Check: true}, os.Getenv("WA_CODEX"), os.Getenv("WA_AUTH"))
	if ready.State != "ready" {
		t.Fatalf("voice login check: %v", ready.State)
	}
	for _, tc := range []struct{ name, mime, want, word string }{{"sample.ogg", "audio/ogg", "done", "amsterdam"}, {"sample.mp3", "audio/mpeg", "done", "bicycle"}, {"injection.ogg", "audio/ogg", "done", "command"}, {"silence.ogg", "audio/ogg", "empty", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join(dir, tc.name))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			r := transcribe(ctx, voice.Request{Audio: b, MIME: tc.mime}, os.Getenv("WA_CODEX"), os.Getenv("WA_AUTH"))
			if r.State != tc.want || !strings.Contains(strings.ToLower(r.Text), tc.word) {
				t.Fatalf("status %s, expected %s, text size %d", r.State, tc.want, len(r.Text))
			}
			t.Logf("synthetic %s (%d bytes)", r.State, len(r.Text))
		})
	}
}
func TestClosedProtocol(t *testing.T) {
	for _, tc := range []struct{ message, state string }{
		{"Codex authentication failed.", "login"}, {"Codex usage limit reached.", "limit"},
		{"Unexpected tool or action.", "unsafe"}, {"MCP servers are enabled.", "worker"},
		{"No intelligible speech was returned.", "empty"}, {"Requested model lacks audio support", "model"},
		{"Codex rejected the input size.", "unsupported"}, {"untrusted content", "worker"},
	} {
		r := classify(tc.message)
		if r.State != tc.state || r.Text != "" {
			t.Fatal(r)
		}
	}
	if supported(voice.Request{MIME: "audio/ogg", Audio: []byte("not an audio stream")}) {
		t.Fatal("unsafe input")
	}
	for _, bad := range []string{`{"model":"other","transcript":"test"}`, `{"model":"gpt-6.3-astra","transcript":"[NO_SPEECH]"}`, `{"model":"gpt-6.3-astra","transcript":"partial"} {}`} {
		if parse([]byte(bad), false).Valid() {
			t.Fatal("invalid result")
		}
	}
	if !parse([]byte(`{"model":"gpt-6.3-astra","transcript":"speech"}`), false).Valid() {
		t.Fatal("valid result missing")
	}
}
