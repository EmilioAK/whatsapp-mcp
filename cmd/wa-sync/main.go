// wa-sync owns the linked device. The tunnel only has access to wa-demo.sock.
// Neither QR codes nor the management page are ever served on the MCP socket.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/phone"
	"example.local/whatsapp-mcp/internal/push"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
)

const private = "/var/lib/wa-sync/private"
const pausedFile = private + "/paused"

type service struct {
	*phone.Bridge
	ctx             context.Context
	mu              sync.Mutex
	epoch, phase    string
	qr              []byte
	generation      int
	paused          bool
	linked          bool
	failed          bool
	keepAliveFailed bool
	writes          chan struct{}
}

func token() string { var x [16]byte; rand.Read(x[:]); return hex.EncodeToString(x[:]) }

func (s *service) access() link.State {
	if !s.Client.IsConnected() || !s.Client.IsLoggedIn() {
		return link.State{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != "connected" || !s.linked || s.paused || s.failed {
		return link.State{}
	}
	return link.State{Ready: true, Index: s.Owner, Epoch: s.epoch}
}

func decodeInput(w http.ResponseWriter, r *http.Request, x any, limit int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(x) != nil || decoder.Decode(new(any)) != io.EOF {
		w.WriteHeader(400)
		return false
	}
	return true
}
func (s *service) bridgeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	if s.Push != nil {
		mux.HandleFunc("POST /message-batch", s.messageBatch)
	}
	s.files(mux)
	mux.HandleFunc("POST /state", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(s.access())
	})
	mux.HandleFunc("POST /attachment", func(w http.ResponseWriter, r *http.Request) {
		var x link.FileRequest
		if !decodeInput(w, r, &x, 4096) {
			return
		}
		state := s.access()
		if !state.Ready || state.Epoch != x.Epoch {
			_ = json.NewEncoder(w).Encode(link.FileResponse{Error: link.Closed.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 21*time.Second)
		defer cancel()
		file, err := s.Attachment(ctx, x.Input)
		if end := s.access(); !end.Ready || end.Epoch != x.Epoch || end.Index != state.Index {
			err = link.Closed
		}
		if err != nil {
			_ = json.NewEncoder(w).Encode(link.FileResponse{Error: err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(link.FileResponse{File: file})
	})
	s.operations(mux)
	return mux
}

func (s *service) event(event any) {
	if s.Push != nil {
		switch event.(type) {
		case *events.OfflineSyncPreview:
			s.Push.OfflineSync(true)
		case *events.OfflineSyncCompleted:
			s.Push.OfflineSync(false)
		case *events.Disconnected, events.PermanentDisconnect:
			s.Push.Wake()
		}
	}
	switch event.(type) {
	case *events.Connected:
		defer notifyChange()
		s.mu.Lock()
		s.linked = true
		s.phase = "connected"
		s.keepAliveFailed = false
		s.qr = nil
		s.epoch = token()
		s.mu.Unlock()
		log.Print("WhatsApp connected")
		go func() {
			ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
			defer cancel()
			if s.Refresh(ctx) != nil {
				log.Print("Contact or group name refresh incomplete")
			}
		}()
	case *events.KeepAliveTimeout, *events.KeepAliveRestored:
		_, bad := event.(*events.KeepAliveTimeout)
		s.mu.Lock()
		changed := bad != s.keepAliveFailed
		s.keepAliveFailed = bad
		s.mu.Unlock()
		if changed {
			notifyChange()
		}
	case *events.Disconnected:
		defer notifyChange()
		s.mu.Lock()
		if s.linked && s.phase != "offline" {
			s.phase = "reconnecting"
		}
		s.epoch = token()
		s.mu.Unlock()
	case events.PermanentDisconnect:
		defer notifyChange()
		s.mu.Lock()
		s.qr = nil
		s.phase = "offline"
		s.epoch = token()
		s.mu.Unlock()
		log.Printf("WhatsApp connection stopped (%T)", event)
	default:
		if err := s.Handle(s.ctx, event); err != nil && s.ctx.Err() == nil {
			s.mu.Lock()
			if !s.failed {
				defer notifyChange()
			}
			s.failed = true
			s.epoch = token()
			s.mu.Unlock()
			log.Printf("Index update failed (%T, %T). MCP suspended.", event, err)
		}
	}
}

func (s *service) pair() {
	s.mu.Lock()
	if s.linked || (s.phase != "unlinked" && s.phase != "expired") {
		s.mu.Unlock()
		return
	}
	s.phase = "starting"
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.qr = nil
			if !s.linked && s.phase != "offline" {
				s.phase = "expired"
			}
		}()
		ch, err := s.Client.GetQRChannel(s.ctx)
		if err != nil {
			log.Printf("Pairing unavailable (%T)", err)
			return
		}
		if err = s.Client.ConnectContext(s.ctx); err != nil {
			log.Printf("Pairing connection failed (%T)", err)
			return
		}
		for {
			select {
			case <-s.ctx.Done():
				return
			case item, ok := <-ch:
				if !ok {
					return
				}
				switch item.Event {
				case whatsmeow.QRChannelEventCode:
					img, err := qrcode.Encode(item.Code, qrcode.Medium, 448)
					if err != nil {
						return
					}
					s.mu.Lock()
					if !s.linked {
						s.qr = img
						s.generation++
						s.phase = "scan"
					}
					s.mu.Unlock()
				case "success":
					s.mu.Lock()
					s.linked = true
					s.qr = nil
					if s.phase != "connected" {
						s.phase = "linking"
					}
					s.mu.Unlock()
					return
				case "timeout":
					return
				default:
					log.Printf("Pairing needs attention (%s)", item.Event)
				}
			}
		}
	}()
}

func main() {
	if err := run(); err != nil {
		log.Printf("Cannot start WhatsApp service (%v)", err)
		os.Exit(1)
	}
}
func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := os.MkdirAll(private, 0700); err != nil {
		return err
	}
	if err := os.Chmod(private, 0700); err != nil {
		return err
	}
	store.SetOSInfo("WhatsApp MCP", [3]uint32{1, 0, 0})
	store.DeviceProps.RequireFullSync = new(true)
	db, err := sqlstore.New(ctx, "sqlite", "file:"+private+"/device.db?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", nil)
	if err != nil {
		return fmt.Errorf("device database initialization: %T", err)
	}
	defer db.Close()
	devices, err := db.GetAllDevices(ctx)
	if err != nil || len(devices) > 1 {
		return fmt.Errorf("expected zero or one linked device (%T)", err)
	}
	var device *store.Device
	if len(devices) == 1 {
		device = devices[0]
	} else {
		device = db.NewDevice()
	}
	h := sha256.Sum256(device.IdentityKey.Pub[:])
	index, err := phone.Open(ctx, link.Library, hex.EncodeToString(h[:16]))
	if err != nil {
		return fmt.Errorf("index initialization: %T", err)
	}
	defer index.DB.Close()
	if err := index.EnableMedia(private + "/media.key"); err != nil {
		return fmt.Errorf("private attachment store: %T", err)
	}
	if err := index.ProjectExisting(ctx); err != nil {
		return fmt.Errorf("attachment labels: %T", err)
	}
	if err := index.OpenOutbox(ctx, private); err != nil {
		return fmt.Errorf("private outbox: %T", err)
	}
	defer index.Outbox.Close()
	cli := whatsmeow.NewClient(device, nil)
	cli.EmitAppStateEventsOnFullSync = true
	cli.InitialAutoReconnect = len(devices) > 0
	_, pauseErr := os.Stat(pausedFile)
	s := &service{Bridge: &phone.Bridge{Client: cli, Index: index}, epoch: token(), ctx: ctx, phase: "unlinked", linked: len(devices) > 0, paused: !os.IsNotExist(pauseErr), writes: make(chan struct{}, 1)}
	var eventSocket net.Listener
	if os.Getenv("WA_MESSAGE_PUSH") == "1" {
		eventSocket, err = messageListener()
		if err != nil {
			return err
		}
		defer eventSocket.Close()
		s.Push, err = push.Open(ctx, index.DB, time.Now)
		if err != nil {
			return fmt.Errorf("message inbox initialization: %T", err)
		}
		s.Push.Pause(s.paused)
	}
	if s.linked {
		s.phase = "reconnecting"
	}
	cli.AddEventHandler(s.event)
	defer cli.Disconnect()

	_ = os.Remove(link.Socket)
	bridge, err := net.Listen("unix", link.Socket)
	if err != nil {
		return err
	}
	defer bridge.Close()
	if err = os.Chmod(link.Socket, 0660); err != nil {
		return err
	}
	admin, err := net.Listen("tcp4", adminAddr)
	if err != nil {
		return err
	}
	defer admin.Close()
	done := make(chan error, 3)
	serve := func(l net.Listener, h http.Handler) {
		srv := http.Server{Handler: h, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 28 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
		done <- srv.Serve(l)
	}
	var workers sync.WaitGroup
	workers.Go(s.runOutbox)
	for range 3 {
		workers.Go(s.runVoice)
	}
	defer func() { cancel(); workers.Wait() }()
	go serve(bridge, s.bridgeHandler())
	go serve(admin, s.controls())
	if eventSocket != nil {
		workers.Go(s.runRetention)
		go serve(eventSocket, s.Push.Handler(func() string { return s.access().Epoch }))
	}
	log.Print("Device service ready, private controls on loopback")
	if s.linked {
		if err := cli.ConnectContext(ctx); err != nil {
			return fmt.Errorf("connection failed: %T", err)
		}
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-done:
		return err
	}
}
