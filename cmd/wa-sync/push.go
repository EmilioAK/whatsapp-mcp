package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/push"
)

// Never expose the event control methods on the normal bridge or on TCP.
func messageListener() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		return nil, errors.New("expected the private event control socket")
	}
	f := os.NewFile(3, "wa-sync.socket")
	if f == nil {
		return nil, errors.New("missing message socket")
	}
	defer f.Close()
	l, err := net.FileListener(f)
	if err != nil {
		return nil, err
	}
	if l.Addr().Network() != "unix" || l.Addr().String() != push.Socket {
		l.Close()
		return nil, errors.New("wrong message socket")
	}
	return l, nil
}
func (s *service) runRetention() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		err := s.Push.Cleanup(ctx)
		cancel()
		if err != nil && s.ctx.Err() == nil {
			log.Print("Message event retention check failed")
		}
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
	}
}
func (s *service) messageBatch(w http.ResponseWriter, r *http.Request) {
	var req link.BatchRequest
	if !decodeInput(w, r, &req, 2048) {
		return
	}
	st := s.access()
	if !st.Ready || st.Epoch != req.Epoch || s.Push == nil {
		w.WriteHeader(403)
		return
	}
	page, token, err := s.Push.Read(r.Context(), req.Input)
	if end := s.access(); err != nil || !end.Ready || end.Epoch != st.Epoch || end.Index != st.Index {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(link.BatchResponse{Token: token, Page: page})
}
