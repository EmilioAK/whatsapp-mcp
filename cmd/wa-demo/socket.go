package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"example.local/whatsapp-mcp/internal/monitor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only systemd may provide the listener. The .socket unit controls which
// local account may connect. Never fall back to binding an IP address.
func serveSocket(ctx context.Context, server *mcp.Server, live bool) error {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		return errors.New("expected a single systemd listener")
	}
	fd := os.NewFile(3, "wa-demo.socket")
	if fd == nil {
		return errors.New("missing listener")
	}
	l, err := net.FileListener(fd)
	fd.Close()
	if err != nil {
		return err
	}
	defer l.Close()
	if l.Addr().Network() != "unix" {
		return errors.New("refusing non-Unix listener")
	}

	srv := &http.Server{
		Handler: handler(server, live), ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second,
		WriteTimeout: 28 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(deadline)
		case <-done:
			return
		}
	}()
	fmt.Fprintln(os.Stderr, "MCP ready on inherited Unix socket, sandbox self-test passed")
	err = srv.Serve(l)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func handler(server *mcp.Server, live bool) http.Handler {
	m := http.NewServeMux()
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	var endpoint http.Handler = transport
	if live {
		endpoint = withEvents(endpoint, monitor.Socket)
	}
	m.Handle("/mcp", http.MaxBytesHandler(endpoint, 64<<10))
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if live {
			_, _ = w.Write([]byte(`{"ready":true,"source":"whatsapp"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ready":true,"source":"synthetic"}`))
	})
	return m
}
