package main

import (
	"log"
	"time"

	"example.local/whatsapp-mcp/internal/voice"
)

// The linked-device event handler only writes a queued row. Three consumers
// claim distinct records atomically. Each gets an isolated Codex session.
func (s *service) runVoice() {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
		}
		wait := 3 * time.Second
		if st := s.access(); st.Ready {
			did, e := s.RunVoice(s.ctx, func() bool { return s.access().Epoch == st.Epoch }, voice.Transcribe)
			if e != nil {
				if s.ctx.Err() != nil {
					return
				}
				log.Print("Voice queue temporarily unavailable")
				wait = 30 * time.Second
			} else if did {
				wait = 500 * time.Millisecond
				if status, err := s.VoiceReport(s.ctx); err == nil && status.Issue != "" {
					notifyChange()
				}
			}
		}
		timer.Reset(wait)
	}
}
