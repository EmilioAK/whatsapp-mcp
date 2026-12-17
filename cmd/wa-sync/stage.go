package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"example.local/whatsapp-mcp/internal/link"
)

// This endpoint exists only on the private service socket. It is not routed
// through the pairing page. Staging never addresses a recipient or sends.
func (s *service) files(mux *http.ServeMux) {
	slot := make(chan struct{}, 1)
	mux.HandleFunc("POST /stage", func(w http.ResponseWriter, r *http.Request) {
		var in link.StageRequest
		if !decodeInput(w, r, &in, 32<<10) {
			return
		}
		s.stage(w, r, in, false, slot)
	})
	mux.HandleFunc("POST /local-file", func(w http.ResponseWriter, r *http.Request) {
		var in link.StageRequest
		in.Epoch = r.Header.Get("X-Link-Epoch")
		name, err := url.QueryUnescape(r.Header.Get("X-File-Name"))
		if err != nil || name == "" || len(name) > 512 {
			w.WriteHeader(400)
			return
		}
		in.File = link.ChatFile{Name: name, MIME: r.Header.Get("Content-Type")}
		s.stage(w, r, in, true, slot)
	})
}
func (s *service) stage(w http.ResponseWriter, r *http.Request, in link.StageRequest, local bool, slot chan struct{}) {
	var out link.StageResponse
	defer func() { _ = json.NewEncoder(w).Encode(out) }()
	st := s.access()
	if !st.Ready || in.Epoch != st.Epoch {
		out.Error = link.Closed.Error()
		return
	}
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	default:
		out.Error = "A file is already being staged."
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 21*time.Second)
	defer cancel()
	var err error
	if local {
		out.Staged, err = s.StageLocal(ctx, in.File.Name, in.File.MIME, r.Body)
	} else {
		out.Staged, err = s.StageRemote(ctx, in.File)
	}
	if err != nil {
		out.Error = err.Error()
	}
	if end := s.access(); end.Epoch != in.Epoch || !end.Ready || end.Index != st.Index {
		out = link.StageResponse{Error: link.Closed.Error()}
	}
}
