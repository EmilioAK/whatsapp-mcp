package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime/debug"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
)

// Wake the timer on link changes. Only the name and mtime of this fixed file
// are watched. The unit never reads input from wa-sync as a command.
func notifyChange() { _ = os.WriteFile("/run/wa-live/changed", nil, 0600) }

func (s *service) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	s.mu.Lock()
	p := monitor.Phone{Phase: s.phase, Paused: s.paused, SyncFailed: s.failed, KeepAliveFailed: s.keepAliveFailed}
	s.mu.Unlock()
	p.Authenticated = s.Client.IsLoggedIn()
	p.Connected = s.Client.IsConnected()
	var ownerOK bool
	err := s.DB.QueryRowContext(ctx, "SELECT owner=? AND EXISTS(SELECT 1 FROM sqlite_schema WHERE name='idx'),updated FROM metadata", s.Owner).Scan(&ownerOK, &p.LastIndexWrite)
	p.DatabaseOK = err == nil && ownerOK
	if s.Push != nil {
		if stats, e := s.Push.Stats(ctx); e == nil {
			p.Inbox = &stats
		} else {
			p.InboxFailed = true
		}
	}
	if s.Outbox != nil {
		p.ScheduleReview, err = s.Outbox.Problems(ctx)
		p.OutboxFailed = err != nil
	}
	if v, err := s.VoiceReport(ctx); err != nil {
		p.VoiceIssue = "queue"
	} else {
		p.VoicePending = v.Queued
		p.VoiceComplete = v.Done
		p.VoiceUnavailable = v.Unavailable
		p.VoiceIssue = v.Issue
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range bi.Deps {
			if dep.Path == "go.mau.fi/whatsmeow" {
				p.Whatsmeow = dep.Version
				break
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p)
}
