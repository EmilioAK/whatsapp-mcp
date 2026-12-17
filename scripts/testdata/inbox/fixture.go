package alerts

import (
	"context"
	"net/http"
	"path/filepath"
)

// Only in the isolated integration test overlay. All webhooks hit the
// in-memory receiver and both registries live under t.TempDir.
func FixtureHandler(ctx context.Context, dir, control string, c *http.Client) (http.Handler, error) {
	s, err := open(filepath.Join(dir, "health.json"))
	if err != nil {
		return nil, err
	}
	s.messages, err = openMessages(ctx, filepath.Join(dir, "messages.json"), control, func(ctx context.Context, sub subscription, id string, body []byte) (int, []byte) {
		return sendVia(ctx, c, sub, id, body)
	})
	if err != nil {
		return nil, err
	}
	s.messages.start()
	return s.mux(), nil
}
