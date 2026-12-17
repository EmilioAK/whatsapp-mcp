package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"example.local/whatsapp-mcp/internal/link"
)

const (
	broker  = "/run/wa-demo.sock"
	tunnel  = "/run/wa-demo-tunnel/health.sock"
	history = "/run/wa-watch/restarts.json"
)

func probe(ctx context.Context, socket, route string, request []byte, out any) bool {
	data, err := Call(ctx, socket, route, request)
	return err == nil && json.Unmarshal(data, out) == nil
}
func polling(data []byte, now time.Time) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.SplitN(f[0], "{", 2)[0] != "commands_poll_last_successful_timestamp_seconds" {
			continue
		}
		v, err := strconv.ParseFloat(f[1], 64)
		age := now.Sub(time.Unix(int64(v), 0))
		return err == nil && age >= -15*time.Second && age < 150*time.Second
	}
	return false
}
func tunnelUp(ctx context.Context) bool {
	var h struct {
		Ready, Live bool
		Components  map[string]struct {
			State   string
			Details struct {
				Startup struct{ State string } `json:"startup_probe"`
			}
		}
	}
	if !probe(ctx, tunnel, "/health?details=true", nil, &h) || !h.Ready || !h.Live || h.Components["mcp"].Details.Startup.State != "succeeded" {
		return false
	}
	b, err := Call(ctx, tunnel, "/metrics", nil)
	return err == nil && polling(b, time.Now())
}
func assess(r *Report) {
	r.Reasons = []string{}
	add := func(problem string) { r.Reasons = append(r.Reasons, problem) }
	p := r.Phone
	switch {
	case p.Phase == "":
		add("device_service_unreachable")
	case p.Phase == "unlinked" || p.Phase == "expired" || p.Phase == "scan" || p.Phase == "starting":
		add("pairing_required")
	case p.Phase == "offline":
		add("session_ended")
	case !p.Connected || !p.Authenticated || p.Phase != "connected":
		add("whatsapp_disconnected")
	case p.KeepAliveFailed:
		add("whatsapp_keepalive")
	}
	if p.Phase != "" && !p.DatabaseOK {
		add("database_unavailable")
	}
	switch p.VoiceIssue {
	case "login":
		add("voice_login_required")
	case "model":
		add("voice_model_unavailable")
	case "limit":
		add("voice_usage_limit")
	case "":
	default:
		add("voice_worker_unavailable")
	}
	if p.ScheduleReview > 0 {
		add("scheduled_message_needs_review")
	}
	if p.OutboxFailed {
		add("outbox_unavailable")
	}
	if p.SyncFailed {
		add("sync_failed")
	}
	if !r.BrokerReady {
		add("mcp_unreachable")
	} else if r.Sandbox == "failed" {
		add("sandbox_failed")
	}
	if !r.TunnelReady {
		add("tunnel_not_polling")
	}
	if r.AvailableMiB < 0 {
		add("disk_check_failed")
	} else if r.AvailableMiB < 2048 {
		add("disk_low")
	}
	if !r.EventsReady {
		add("event_service_unreachable")
	}
	if r.Events.LastFailure > r.Events.LastSuccess && r.Events.Pending > 0 {
		add("event_delivery_failed")
	}
	if p.InboxFailed || p.Inbox != nil && !r.Events.MessageReady {
		add("message_push_unavailable")
	}
	r.Status = "healthy"
	if len(r.Reasons) > 0 {
		r.Status = "unhealthy"
	} else if p.Paused {
		r.Status = "paused"
	}
}
func Check(ctx context.Context) Report {
	r := Report{Version: Version, TunnelVersion: os.Getenv("WA_TUNNEL_VERSION"), AvailableMiB: -1, Sandbox: "skipped"}
	var stat syscall.Statfs_t
	if syscall.Statfs(link.Library, &stat) == nil {
		r.AvailableMiB = int64(stat.Bavail) * stat.Bsize / (1024 * 1024)
	}
	// Each probe has an independent deadline, so one broken component cannot
	// make healthy components look unresponsive as well.
	part := func(f func(context.Context)) {
		p, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		f(p)
	}
	part(func(c context.Context) { probe(c, link.Socket, "/health", nil, &r.Phone) })
	part(func(c context.Context) { r.TunnelReady = tunnelUp(c) })
	part(func(c context.Context) { r.EventsReady = probe(c, Socket, "/summary", nil, &r.Events) })
	part(func(c context.Context) {
		var server struct {
			Result struct{ Tools []struct{ Name string } }
		}
		if !probe(c, broker, "/mcp", []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`), &server) {
			return
		}
		var found []string
		for _, t := range server.Result.Tools {
			found = append(found, t.Name)
		}
		r.BrokerReady = true
		if r.Phone.Inbox != nil && !slices.Contains(found, "read_message_batch") {
			r.BrokerReady = false
		}
		for _, name := range []string{"health", "execute", "whatsapp_action", "download_attachment", "whatsapp_group", "stage_attachment", "schedule_message", "list_schedules"} {
			if !slices.Contains(found, name) {
				r.BrokerReady = false
				break
			}
		}
	})
	p := r.Phone
	if r.BrokerReady && p.Connected && p.Authenticated && !p.Paused && !p.SyncFailed && p.DatabaseOK && p.Phase == "connected" {
		c, cancel := context.WithTimeout(ctx, 7*time.Second)
		defer cancel()
		var m struct {
			Result struct {
				IsError bool
				Data    struct {
					Result bool
					Source string
				} `json:"structuredContent"`
				Content []struct{ Text string }
			}
		}
		// Initializes the real JS sandbox and verifies the owner of the pinned
		// snapshot. A constant expression never requests a row of personal data.
		ok := probe(c, broker, "/mcp", []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"execute","arguments":{"code":"() => true"}}}`), &m)
		switch {
		case ok && !m.Result.IsError && m.Result.Data.Result && m.Result.Data.Source == "whatsapp":
			r.Sandbox = "ok"
		case ok && m.Result.IsError && len(m.Result.Content) > 0 && strings.Contains(m.Result.Content[0].Text, "workers are busy"):
			r.Sandbox = "busy"
		default:
			r.Sandbox = "failed"
		}
	}
	r.CheckedAt = Time(time.Now())
	assess(&r)
	return r
}

type failure struct {
	Since, LastAttempt int64
	Samples            int
}
type Attempts map[string]failure

// Only restart a running, repeatedly unhealthy component. systemd handles
// crashes. An intentional stop, pairing, pause, or failed index stays intact.
func (a Attempts) Due(r Report, now time.Time) []string {
	var result []string
	for _, item := range []struct{ unit, problem string }{
		{"wa-sync.service", "device_service_unreachable"},
		{"wa-demo.service", "mcp_unreachable"},
		{"wa-demo-tunnel.service", "tunnel_not_polling"},
		{"wa-events.service", "event_service_unreachable"},
	} {
		f := a[item.unit]
		bad := slices.Contains(r.Reasons, item.problem)
		if item.unit == "wa-demo.service" && r.Sandbox == "failed" {
			bad = true
		}
		if item.unit == "wa-sync.service" && (r.Phone.Phase == "reconnecting" || r.Phone.KeepAliveFailed) && !r.Phone.Paused && !r.Phone.SyncFailed && r.Phone.DatabaseOK {
			bad = true
		}
		if !bad {
			f.Since = 0
			f.Samples = 0
		} else {
			if f.Since == 0 {
				f.Since = now.Unix()
			}
			f.Samples++
			if f.Samples >= 3 && now.Unix()-f.Since >= 115 && now.Unix()-f.LastAttempt >= 900 {
				result = append(result, item.unit)
				f.LastAttempt = now.Unix()
				f.Samples = 0
				f.Since = 0
			}
		}
		a[item.unit] = f
	}
	return result
}
func RunCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 27*time.Second)
	defer cancel()
	previous := Read(File, time.Now())
	r := Check(ctx)
	if err := AtomicJSON(File, r, 0640); err != nil {
		return err
	}
	if previous.Status != r.Status || !slices.Equal(previous.Reasons, r.Reasons) {
		log.Printf("monitor %s %v", r.Status, r.Reasons)
	}
	attempts := Attempts{}
	if b, err := os.ReadFile(history); err == nil {
		if json.Unmarshal(b, &attempts) != nil || attempts == nil {
			return fmt.Errorf("restart counter unreadable")
		}
	}
	due := attempts.Due(r, time.Now())
	if err := AtomicJSON(history, attempts, 0600); err != nil {
		return err
	}
	for _, unit := range due {
		// Use only compile-time unit names, never data supplied by a service.
		err := exec.CommandContext(ctx, "systemctl", "--no-block", "try-restart", unit).Run()
		log.Printf("requested restart of %s after repeated failures, accepted=%t", unit, err == nil)
	}
	return nil
}
