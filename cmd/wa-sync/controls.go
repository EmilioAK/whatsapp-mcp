package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const adminAddr = "127.0.0.1:17848"

//go:embed index.html
var page []byte
var hostPattern = regexp.MustCompile(`^(127\.0\.0\.1|localhost):[0-9]{1,5}$`)

// An SSH forward originates on the VPS as the login user. Check the client
// side of this loopback connection, not the listening socket's UID.
func permitted(r *http.Request, uid string) bool {
	host, port, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host != "127.0.0.1" || uid == "" || !hostPattern.MatchString(r.Host) {
		return false
	}
	origin := r.Header.Get("Origin")
	if (origin != "" || r.Method != "GET") && origin != "http://"+r.Host {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	src, dst := fmt.Sprintf("0100007F:%04X", p), fmt.Sprintf("0100007F:%04X", 17848)
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) > 7 && f[1] == src && f[2] == dst && f[3] == "01" && f[7] == uid {
			return true
		}
	}
	return false
}
func (s *service) controls() http.Handler {
	u, err := user.Lookup(os.Getenv("WA_ADMIN_USER"))
	if err != nil {
		panic("missing local control user")
	}
	secret := token()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "wa_local", Value: secret, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("GET /qr", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		img := s.qr
		s.mu.Unlock()
		if len(img) == 0 {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		info := map[string]any{"phase": s.phase, "paused": s.paused, "generation": s.generation, "failed": s.failed}
		linked := s.linked
		s.mu.Unlock()
		if linked {
			if s.Push != nil {
				if stats, err := s.Push.Stats(r.Context()); err == nil {
					info["messagePush"] = stats
				}
			}
			if voice, err := s.VoiceReport(r.Context()); err == nil {
				info["voicePending"] = voice.Queued
				info["voiceComplete"] = voice.Done
				info["voiceUnavailable"] = voice.Unavailable
				info["voiceIssue"] = voice.Issue
			}
			if s.Outbox != nil {
				if n, e := s.Outbox.Problems(r.Context()); e == nil {
					info["scheduleReview"] = n
				}
			}
			chats, n, last, err := s.Summary(r.Context())
			if err == nil {
				info["chats"] = chats
				info["messages"] = n
				info["last"] = last
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(info)
	})
	mux.HandleFunc("POST /recover/{kind}", func(w http.ResponseWriter, r *http.Request) {
		epoch := s.access().Epoch
		ready := func() bool { return epoch != "" && s.access().Epoch == epoch }
		if !ready() {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if r.PathValue("kind") == "retry-voice" {
			v, err := s.RetryVoices(r.Context(), r.URL.Query().Get("probe") == "1", ready)
			if err != nil || !ready() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(v)
			return
		}
		v, err := s.Recover(r.Context(), r.PathValue("kind"), r.URL.Query().Get("probe") == "1", ready)
		if err != nil || !ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("POST /pair", func(w http.ResponseWriter, r *http.Request) { s.pair(); w.WriteHeader(204) })
	mux.HandleFunc("POST /access/{mode}", func(w http.ResponseWriter, r *http.Request) {
		mode := r.PathValue("mode")
		s.mu.Lock()
		defer s.mu.Unlock()
		switch mode {
		case "pause":
			if os.WriteFile(pausedFile, []byte(time.Now().UTC().Format(time.RFC3339)), 0600) != nil {
				w.WriteHeader(500)
				return
			}
			s.paused = true
		case "resume":
			if err := os.Remove(pausedFile); err != nil && !os.IsNotExist(err) {
				w.WriteHeader(500)
				return
			}
			s.paused = false
		default:
			w.WriteHeader(400)
			return
		}
		s.epoch = token()
		if s.Push != nil {
			s.Push.Pause(s.paused)
		}
		notifyChange()
		w.WriteHeader(204)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if !permitted(r, u.Uid) {
			w.WriteHeader(403)
			return
		}
		if r.URL.Path != "/" && r.URL.Path != "/status" {
			c, err := r.Cookie("wa_local")
			if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(secret)) != 1 {
				w.WriteHeader(403)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}
