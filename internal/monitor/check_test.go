package monitor

import (
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func working() Report {
	r := Report{CheckedAt: Time(time.Now()), TunnelReady: true, BrokerReady: true, EventsReady: true, Sandbox: "ok", AvailableMiB: 4096,
		Phone: Phone{Phase: "connected", Authenticated: true, Connected: true, DatabaseOK: true, LastIndexWrite: "2020-01-01T00:00:00Z"}}
	assess(&r)
	return r
}
func TestHealth(t *testing.T) {
	r := working()
	if r.Status != "healthy" {
		t.Fatal("quiet inbox reported down")
	}
	r.Phone.Paused = true
	assess(&r)
	if r.Status != "paused" {
		t.Fatal(r)
	}
	r.Phone.SyncFailed = true
	r.Phone.DatabaseOK = false
	r.AvailableMiB = 100
	r.TunnelReady = false
	assess(&r)
	if r.Status != "unhealthy" || len(r.Reasons) != 4 {
		t.Fatal(r)
	}
	r = working()
	r.Phone.Phase = "offline"
	assess(&r)
	if !slices.Contains(r.Reasons, "session_ended") {
		t.Fatal("logged out treated as temporary")
	}
	now := time.Now()
	path := filepath.Join(t.TempDir(), "health.json")
	if err := AtomicJSON(path, r, 0640); err != nil {
		t.Fatal(err)
	}
	if Read(path, now).Status != "unhealthy" || Read(path, now.Add(3*time.Minute)).Reasons[0] != "monitor_stale" {
		t.Fatal("freshness")
	}
	if !polling([]byte("commands_poll_last_successful_timestamp_seconds{} 1.70000000e+09\n"), time.Unix(1700000010, 0)) || polling([]byte("commands_poll_last_successful_timestamp_seconds 1700000000"), time.Unix(1700000200, 0)) {
		t.Fatal("poll freshness")
	}
}
func TestRestartBudget(t *testing.T) {
	now := time.Now()
	a := Attempts{}
	r := working()
	r.TunnelReady = false
	assess(&r)
	for i := range 18 {
		due := a.Due(r, now.Add(time.Duration(i)*time.Minute))
		if i == 2 || i == 17 {
			if !slices.Equal(due, []string{"wa-demo-tunnel.service"}) {
				t.Fatal(i, due)
			}
		} else if len(due) > 0 {
			t.Fatal(i, due)
		}
	}
	a = Attempts{}
	for _, phase := range []string{"offline", "unlinked", "connected"} {
		r := working()
		r.Phone.Phase = phase
		r.Phone.Paused = true
		r.Phone.SyncFailed = true
		assess(&r)
		for i := range 5 {
			if len(a.Due(r, now.Add(time.Duration(i)*time.Minute))) > 0 {
				t.Fatal("restarted a paused or logged out device")
			}
		}
	}
}

func TestReviewAndTranscriptionHealth(t *testing.T) {
	r := working()
	r.Phone.VoicePending = 12
	r.Phone.VoiceUnavailable = 2
	r.Phone.VoiceComplete = 7
	assess(&r)
	if r.Status != "healthy" {
		t.Fatal("normal backlog reported as failure")
	}
	r.Phone.ScheduleReview = 1
	r.Phone.VoiceIssue = "login"
	assess(&r)
	if !slices.Contains(r.Reasons, "scheduled_message_needs_review") || !slices.Contains(r.Reasons, "voice_login_required") {
		t.Fatal(r.Reasons)
	}
	a := Attempts{}
	for i := range 5 {
		if len(a.Due(r, time.Now().Add(time.Duration(i)*time.Minute))) > 0 {
			t.Fatal("restarted for queue problem")
		}
	}
}
