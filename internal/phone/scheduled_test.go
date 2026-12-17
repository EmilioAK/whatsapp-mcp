package phone

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

type uncertainSend struct{ filesRemote }

func (f *uncertainSend) SendMessage(_ context.Context, _ types.JID, _ *e2e.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.calls++
	return whatsmeow.SendResponse{}, errors.New("connection dropped")
}
func TestScheduledDispatch(t *testing.T) {
	for _, test := range []string{"success", "changed", "disconnected", "uncertain", "paused", "upload"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			a, _ := testBridge(t)
			withFiles(t, a)
			event(t, a, history(types.NewJID("18005550056", types.DefaultUserServer), "abc", "example"))
			chat, _ := ids(t, a, "abc")
			at := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
			in := link.ScheduleCommand{Action: "create", At: at.Format(time.RFC3339), Chat: chat, Text: new("synthetic")}
			ok := true
			f := new(uncertainSend)
			var wa remote = &f.filesRemote
			if test == "upload" {
				file, e := a.StageLocal(ctx, "test.txt", "text/plain", bytes.NewBufferString("test"))
				if e != nil {
					t.Fatal(e)
				}
				in.File = &file.ID
				f.onUpload = func() { ok = false }
			}
			r, e := a.Schedule(ctx, at.Add(-time.Hour), in)
			if e != nil {
				t.Fatal(e)
			}
			id := r.Items[0].ID
			expected, calls := "sent", 1
			switch test {
			case "changed":
				_, e := a.DB.ExecContext(ctx, "UPDATE chats SET addr='18005550057@s.whatsapp.net' WHERE id=?", chat)
				if e != nil {
					t.Fatal(e)
				}
				expected, calls = "failed", 0
			case "disconnected":
				ok = false
				expected, calls = "pending", 0
			case "uncertain":
				wa = f
				expected = "uncertain"
			case "upload":
				expected, calls = "failed", 0
			case "paused":
				if _, e = a.Schedule(ctx, at.Add(-time.Minute), link.ScheduleCommand{Action: "pause", ID: id}); e != nil {
					t.Fatal(e)
				}
				expected, calls = "paused", 0
			}
			for i := 0; i < 2; i++ {
				if _, e := a.dispatch(ctx, func() bool { return ok }, wa, func() time.Time { return at }); e != nil {
					t.Fatal(e)
				}
			}
			r, e = a.Outbox.List(ctx, link.ListInput{ID: id})
			if e != nil || r.Items[0].State != expected || f.calls != calls {
				t.Fatal(r, e, f.calls)
			}
		})
	}
}
