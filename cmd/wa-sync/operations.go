package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"example.local/whatsapp-mcp/internal/link"
)

func (s *service) exclusive(epoch string, fn func(func() bool) any) any {
	select {
	case s.writes <- struct{}{}:
		defer func() { <-s.writes }()
	default:
		return link.Result{Error: "Another WhatsApp action is in progress."}
	}
	ready := func() bool { return epoch != "" && s.access().Epoch == epoch }
	if !ready() {
		return link.Result{Error: link.Closed.Error()}
	}
	return fn(ready)
}

func (s *service) operations(mux *http.ServeMux) {
	mux.HandleFunc("POST /action", func(w http.ResponseWriter, r *http.Request) {
		var in link.Request
		if !decodeInput(w, r, &in, 128<<10) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		_ = json.NewEncoder(w).Encode(s.exclusive(in.Epoch, func(ready func() bool) any { return s.ApplyWhile(ctx, in.Command, ready) }))
	})
	mux.HandleFunc("POST /group", func(w http.ResponseWriter, r *http.Request) {
		var in link.GroupRequest
		if !decodeInput(w, r, &in, 16<<10) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		_ = json.NewEncoder(w).Encode(s.exclusive(in.Epoch, func(ready func() bool) any { return s.Group(ctx, in.Command, ready) }))
	})
	mux.HandleFunc("POST /schedule", func(w http.ResponseWriter, r *http.Request) {
		var in link.ScheduleRequest
		if !decodeInput(w, r, &in, 128<<10) {
			return
		}
		_ = json.NewEncoder(w).Encode(s.exclusive(in.Epoch, func(ready func() bool) any {
			res, err := s.Schedule(r.Context(), time.Now(), in.Command)
			if err != nil {
				return link.ScheduleResponse{Error: err.Error()}
			}
			notifyChange()
			if !ready() {
				return link.ScheduleResponse{Error: "Access changed. Check list_schedules before trying again."}
			}
			return res
		}))
	})
	mux.HandleFunc("POST /schedules", func(w http.ResponseWriter, r *http.Request) {
		var in link.ListRequest
		if !decodeInput(w, r, &in, 4096) {
			return
		}
		var res link.ScheduleResponse
		if in.Epoch == "" || s.access().Epoch != in.Epoch {
			res.Error = link.Closed.Error()
		} else {
			var err error
			res, err = s.Outbox.List(r.Context(), in.Input)
			if err != nil {
				res = link.ScheduleResponse{Error: err.Error()}
			}
			if s.access().Epoch != in.Epoch {
				res = link.ScheduleResponse{Error: link.Closed.Error()}
			}
		}
		_ = json.NewEncoder(w).Encode(res)
	})
}

func (s *service) dispatchTick(now time.Time) error {
	due, err := s.Outbox.Due(s.ctx, now)
	if !due || err != nil {
		return err
	}
	epoch := s.access().Epoch
	if epoch == "" {
		return nil
	}
	select {
	case s.writes <- struct{}{}:
		defer func() { <-s.writes }()
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()
	review, err := s.Dispatch(ctx, func() bool { return s.access().Epoch == epoch })
	if review || err != nil {
		notifyChange()
	}
	return err
}
func (s *service) runOutbox() {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	var cleanAt time.Time
	var failed bool
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-tick.C:
			if now.After(cleanAt) {
				if s.Outbox.Cleanup(s.ctx, now) != nil {
					log.Print("Outbox cleanup unavailable")
				}
				cleanAt = now.Add(10 * time.Minute)
			}
			e := s.dispatchTick(now)
			if e != nil && !failed {
				log.Print("Outbox dispatch unavailable")
			}
			failed = e != nil
		}
	}
}
