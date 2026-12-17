package alerts

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
)

// Collapse transient reconnects and cold starts. An explicit logout or an
// indexing error is actionable immediately. Silence alone is never failure.
func (s *server) observe(now time.Time, r monitor.Report) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	defer func() {
		if changed {
			s.save()
		}
	}()
	for id, sub := range s.db.Subscriptions {
		if !now.Before(sub.Expires) {
			delete(s.db.Subscriptions, id)
			changed = true
			continue
		}
		if sub.OldSecret != "" && !now.Before(sub.OldUntil) {
			sub.OldSecret = ""
			s.db.Subscriptions[id] = sub
			changed = true
		}
	}
	if r.Status == "paused" {
		return
	}
	reasons := make([]string, 0, len(r.Reasons))
	// Do not generate webhooks in response to a transient webhook failure.
	for _, problem := range r.Reasons {
		if problem != "event_delivery_failed" {
			reasons = append(reasons, problem)
		}
	}
	state, incident := "", s.db.Incident
	if len(reasons) > 0 {
		if incident != "" {
			return
		}
		if s.db.FirstFailure.IsZero() {
			s.db.FirstFailure = now
			changed = true
		}
		urgent := slices.Contains(reasons, "scheduled_message_needs_review") || slices.Contains(reasons, "session_ended") || slices.Contains(reasons, "pairing_required") || slices.Contains(reasons, "sync_failed") || slices.Contains(reasons, "disk_low")
		if !urgent && now.Sub(s.db.FirstFailure) < 65*time.Second {
			return
		}
		state = "down"
		incident = randomID("incident_")
		s.db.Incident = incident
	} else {
		if !s.db.FirstFailure.IsZero() {
			s.db.FirstFailure = time.Time{}
			changed = true
		}
		if incident == "" {
			return
		}
		state = "recovered"
		s.db.Incident = ""
	}
	changed = true
	log.Printf("WhatsApp status %s %v", state, reasons)
	for id, sub := range s.db.Subscriptions {
		eventID := randomID("evt_")
		body, _ := json.Marshal(object{"eventId": eventID, "timestamp": monitor.Time(now), "name": monitor.EventName, "cursor": nil,
			"data": object{"state": state, "incident": incident, "reasons": reasons}})
		if len(sub.Queue) >= 8 {
			sub.Queue = sub.Queue[len(sub.Queue)-7:]
		}
		sub.Queue = append(sub.Queue, queued{ID: eventID, Body: body})
		s.db.Subscriptions[id] = sub
	}
}
func (s *server) flush(ctx context.Context, now time.Time) {
	s.mu.Lock()
	var active []string
	for id, sub := range s.db.Subscriptions {
		if len(sub.Queue) > 0 {
			active = append(active, id)
		}
	}
	s.mu.Unlock()
	for _, id := range active {
		if ctx.Err() != nil {
			return
		}
		s.dispatch(ctx, now, id)
	}
}
func (s *server) dispatch(ctx context.Context, now time.Time, id string) {
	// Serialize with unsubscribe/refresh so an acknowledgement cannot race
	// with a stale delivery. The status route remains available during I/O.
	s.changes.Lock()
	defer s.changes.Unlock()
	s.mu.Lock()
	sub, ok := s.db.Subscriptions[id]
	s.mu.Unlock()
	if !ok || !now.Before(sub.Expires) || len(sub.Queue) == 0 {
		return
	}
	q := sub.Queue[0]
	if now.Before(q.Next) {
		return
	}
	code, _ := s.deliver(ctx, sub, q.ID, q.Body)
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case code/100 == 2:
		sub.Queue = sub.Queue[1:]
		s.db.LastSuccess = monitor.Time(now)
		log.Print("health event accepted")
	case code == 410 || code == 401 || code == 403:
		delete(s.db.Subscriptions, id)
		s.db.LastFailure = monitor.Time(now)
		s.save()
		log.Printf("health subscription stopped (%d)", code)
		return
	default:
		q.Attempts++
		s.db.LastFailure = monitor.Time(now)
		if (code == 0 || code == 408 || code == 429 || code >= 500) && q.Attempts < 9 {
			q.Next = now.Add(time.Duration(5<<(q.Attempts-1)) * time.Second)
			sub.Queue[0] = q
		} else {
			sub.Queue = sub.Queue[1:]
		}
		log.Printf("health event delivery failed (%d), attempt %d", code, q.Attempts)
	}
	s.db.Subscriptions[id] = sub
	s.save()
}
func (s *server) worker(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			r := monitor.Read(monitor.File, now)
			s.observe(now, r)
			s.flush(ctx, now)
		}
	}
}
