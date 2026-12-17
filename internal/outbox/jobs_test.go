package outbox

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/link"
)

func instant(s string) time.Time {
	t, e := time.Parse(time.RFC3339, s)
	if e != nil {
		panic(e)
	}
	return t
}
func TestCalendar(t *testing.T) {
	loc, _ := zone(DefaultZone)
	for _, x := range []string{"2026-03-29T02:30", "2026-10-25T02:30", "2026-02-29T11:24", "2026-01-03T22:30:45.1"} {
		if _, e := parseAt(x, loc); e == nil {
			t.Fatalf("invalid time %s", x)
		}
	}
	for _, x := range []struct{ at, frequency, after, want string }{
		{"2026-01-31T12:00", "monthly", "2026-01-31T11:00:00Z", "2026-02-28T11:00:00Z"},
		{"2026-01-31T12:00", "monthly", "2026-02-28T11:00:00Z", "2026-03-31T10:00:00Z"},
		{"2024-02-29T12:00", "yearly", "2027-03-01T10:00:00Z", "2028-02-29T11:00:00Z"},
		{"2026-03-28T02:30", "daily", "2026-03-28T02:00:00Z", "2026-03-30T00:30:00Z"},
		{"2026-10-24T02:30", "daily", "2026-10-24T02:00:00Z", "2026-10-25T00:30:00Z"},
		{"2026-10-24T02:30", "daily", "2026-10-25T00:30:00Z", "2026-10-26T01:30:00Z"},
		{"2026-10-25T02:30:00+01:00", "weekly", "2026-10-25T00:30:00Z", "2026-10-25T01:30:00Z"},
		{"2026-03-28T20:00", "daily", "2026-03-28T19:00:00Z", "2026-03-29T18:00:00Z"},
		{"2026-03-28T20:00", "weekly", "2026-03-28T19:00:00Z", "2026-04-04T18:00:00Z"},
		{"2026-03-28T20:00", "minutes", "2029-03-28T19:02:45Z", "2029-03-28T19:03:00Z"},
	} {
		a, e := parseAt(x.at, loc)
		if e != nil {
			t.Fatal(e)
		}
		s := spec{Anchor: a, Repeat: x.frequency, Zone: DefaultZone, Every: 1}
		got := s.next(instant(x.after).Unix())
		if got != instant(x.want).Unix() {
			t.Errorf("%+v => %v", x, time.Unix(got, 0))
		}
		s.Until = got - 1
		if got > s.Anchor && s.next(instant(x.after).Unix()) != 0 {
			t.Fatal("beyond end")
		}
	}
}

func database(t *testing.T, dir string) *Store {
	t.Helper()
	block, _ := aes.NewCipher(make([]byte, 32))
	box, _ := cipher.NewGCMWithRandomNonce(block)
	s, err := Open(t.Context(), dir, "fake-owner", box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func create(t *testing.T, s *Store, now time.Time, in link.ScheduleCommand) link.Schedule {
	t.Helper()
	r, err := s.Change(t.Context(), now, in, "test-destination")
	if err != nil || len(r.Items) != 1 {
		t.Fatal(err, r)
	}
	return r.Items[0]
}
func get(t *testing.T, s *Store, id string) link.Schedule {
	t.Helper()
	r, e := s.List(t.Context(), link.ListInput{ID: id})
	if e != nil || len(r.Items) != 1 {
		t.Fatal(r, e)
	}
	return r.Items[0]
}
func TestDurability(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := database(t, dir)
	now := instant("2026-02-19T13:00:00Z")
	in := link.ScheduleCommand{Action: "create", Chat: "test-target", Text: new("a private note"), At: "2026-02-19T15:00"}
	entry := create(t, s, now, in)
	if entry.At != "2026-02-19T15:00:00+01:00" || entry.State != "pending" {
		t.Fatal(entry)
	}
	var raw []byte
	if s.db.QueryRow("SELECT spec FROM jobs").Scan(&raw) != nil || strings.Contains(string(raw), *in.Text) || strings.Contains(string(raw), in.Chat) {
		t.Fatal("data stored in clear")
	}
	if _, e := s.Change(ctx, now, in, "test-destination"); e != errDuplicate {
		t.Fatal("duplicate", e)
	}
	if x, _, e := s.Claim(ctx, now); x != nil || e != nil {
		t.Fatal(x, e)
	}
	s.Close()
	s = database(t, dir)
	now = now.Add(time.Hour)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			d, _, e := s.Claim(ctx, now)
			if e != nil {
				t.Error(e)
			} else if d != nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal(wins.Load())
	}
	s.Close()
	s = database(t, dir)
	if r := get(t, s, entry.ID); r.State != "uncertain" || r.Reason != "interrupted" {
		t.Fatal(r)
	}
	if d, _, e := s.Claim(ctx, now); d != nil || e != nil {
		t.Fatal("replayed", d, e)
	}
	if n, e := s.Problems(ctx); n != 1 || e != nil {
		t.Fatal(n, e)
	}
	if _, e := s.Change(ctx, now, link.ScheduleCommand{ID: entry.ID, Action: "resume"}, ""); e == nil {
		t.Fatal("resumed without review")
	}
	if _, e := s.Change(ctx, now, link.ScheduleCommand{ID: entry.ID, Action: "edit", At: "2026-02-19T15:01"}, ""); e != nil {
		t.Fatal(e)
	}
	if r := get(t, s, entry.ID); r.State != "paused" {
		t.Fatal(r)
	}
	if _, e := s.Change(ctx, now, link.ScheduleCommand{ID: entry.ID, Action: "resume"}, ""); e != nil {
		t.Fatal(e)
	}
	if d, review, e := s.Claim(ctx, now.Add(time.Minute+Grace+time.Second)); d != nil || !review || e != nil {
		t.Fatal(d, review, e)
	}
	if r := get(t, s, entry.ID); r.State != "missed" {
		t.Fatal(r)
	}
	if _, e := s.Change(ctx, now, link.ScheduleCommand{ID: entry.ID, Action: "cancel"}, ""); e != nil {
		t.Fatal(e)
	}
	if n, e := s.Problems(ctx); n != 0 || e != nil {
		t.Fatal(n, e)
	}
}
func TestScheduleFileRetentionAndRecurrence(t *testing.T) {
	ctx := t.Context()
	s := database(t, t.TempDir())
	now := instant("2026-01-01T10:00:00Z")
	f, err := s.Stage(ctx, now, "note.txt", "text/plain", []byte("file test"))
	if err != nil {
		t.Fatal(err)
	}
	in := link.ScheduleCommand{Action: "create", Chat: "target", File: &f.ID, At: "2026-01-03T10:00", Repeat: "daily", Until: new("2026-01-06T10:00")}
	entry := create(t, s, now, in)
	change := func(action string, at time.Time) {
		if _, err := s.Change(ctx, at, link.ScheduleCommand{ID: entry.ID, Action: action}, ""); err != nil {
			t.Fatal(err)
		}
	}
	change("pause", now)
	now = instant("2026-01-04T09:00:00Z")
	if err = s.Cleanup(ctx, now); err != nil {
		t.Fatal(err)
	}
	if d, _, _ := s.Claim(ctx, now); d != nil {
		t.Fatal("paused send")
	}
	change("resume", now)
	if get(t, s, entry.ID).At != "2026-01-05T10:00:00+01:00" {
		t.Fatal("missed repeat replayed")
	}
	if _, _, e := s.File(ctx, now, f.ID, entry.ID); !errors.Is(e, ErrFile) {
		t.Fatal("expired file accessible", e)
	}
	for i := 1; i <= 2; i++ {
		at := now.AddDate(0, 0, i)
		d, _, e := s.Claim(ctx, at)
		if e != nil || d == nil || d.Action.File != f.ID {
			t.Fatal(d, e)
		}
		if _, data, e := s.File(ctx, at, f.ID, d.ID); e != nil || string(data) != "file test" {
			t.Fatal(e)
		}
		if _, _, e := s.File(ctx, at, f.ID, "wrong"); e == nil {
			t.Fatal("exposed to another job")
		}
		if e = s.Complete(ctx, d, at, "sent", ""); e != nil {
			t.Fatal(e)
		}
		if e = s.Complete(ctx, d, at, "sent", ""); e == nil {
			t.Fatal("accepted obsolete send confirmation")
		}
	}
	if j := get(t, s, entry.ID); j.State != "sent" || j.Occurrences != 2 {
		t.Fatal(j)
	}
	if e := s.Cleanup(ctx, now.AddDate(0, 0, 45)); e != nil {
		t.Fatal(e)
	}
	var n int
	if s.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM files)+(SELECT count(*) FROM jobs)").Scan(&n) != nil || n != 0 {
		t.Fatal("retained expired data")
	}
}

func TestRejectInvalid(t *testing.T) {
	ctx := context.Background()
	now := instant("2026-01-01T00:00:00Z")
	s := database(t, t.TempDir())
	for _, i := range []link.ScheduleCommand{
		{At: "2026-02-01T12:30", Repeat: "whenever"},
		{At: "2026-02-01T12:30", Repeat: "daily", Every: -1},
		{At: "2026-02-01T12:30", Repeat: "daily", Until: new("2025-01-01T12:00")},
		{At: "2025-01-01T12:00"},
		{At: "2027-01-01T12:00", Zone: "Local"},
		{At: "2027-01-01T12:00", File: new("file_bad")},
	} {
		i.Action = "create"
		i.Text = new("hi")
		i.Chat = "c"
		if _, e := s.Change(ctx, now, i, "dest"); e == nil {
			t.Fatalf("accepted %+v", i)
		}
	}
}
