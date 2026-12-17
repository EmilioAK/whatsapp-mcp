package push

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"example.local/whatsapp-mcp/internal/wire"
)

// Handler is mounted exclusively on the systemd socket owned by wa-events.
// It cannot serve account data, fetch batches or perform WhatsApp actions.
// gate returns the current device epoch, or an empty string while locked.
func (s *Store) Handler(gate func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
		var q Request
		if r.Method != "POST" || err != nil || wire.Strict(raw, &q) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		response, err := s.control(r.Context(), r.URL.Path, q, gate)
		switch {
		case errors.Is(err, ErrScope):
			response = Response{Status: "invalid"}
		case errors.Is(err, ErrUnavailable):
			response = Response{Status: "locked"}
		case err != nil:
			response = Response{Status: "unavailable"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	})
}

func (s *Store) control(ctx context.Context, path string, q Request, gate func() string) (Response, error) {
	response := Response{Status: "ok"}
	var err error
	// Cleanup and finishing an existing attempt must still work while paused.
	switch path {
	case "/forget":
		return response, s.Forget(ctx, q.Token)
	case "/reconcile":
		response.Missing, err = s.Reconcile(ctx, q.Tokens)
		return response, err
	case "/finish":
		return response, s.Finish(ctx, q)
	}
	epoch := gate()
	if epoch == "" {
		return Response{}, ErrUnavailable
	}
	switch path {
	case "/validate", "/register":
		err = s.Register(ctx, q, path == "/validate")
	case "/next":
		wait, cancel := context.WithTimeout(ctx, 16*time.Second)
		defer cancel()
		response.Notice, err = s.Next(wait, q.Token)
		if errors.Is(err, ErrSettled) {
			return Response{Status: "settled"}, nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return Response{Status: "idle"}, nil
		}
	case "/check":
		var ok bool
		ok, err = s.CanSend(ctx, q)
		if err == nil && !ok {
			err = ErrUnavailable
		}
	default:
		return Response{}, ErrScope
	}
	if err == nil && gate() != epoch {
		return Response{}, ErrUnavailable
	}
	return response, err
}
