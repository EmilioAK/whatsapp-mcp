package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/voice"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	"google.golang.org/protobuf/proto"
)

func TestThreeTranscriptions(t *testing.T) {
	a, _ := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	for _, id := range []string{"a", "b", "c", "d"} {
		testNote(t, a, j, id, true)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	first := make(chan bool)
	started := make(chan bool, 3)
	release := make(chan bool)
	done := make(chan error, 3)
	for i := range 3 {
		go func() {
			_, err := a.RunVoice(ctx, func() bool { return true }, func(ctx context.Context, r voice.Request) voice.Result {
				started <- true
				if i == 0 {
					select {
					case <-first:
					case <-ctx.Done():
					}
					return voice.Fail("limit")
				}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return voice.Result{State: "done", Model: voice.Model, Text: "concurrent"}
			})
			done <- err
		}()
	}
	// The first worker may finish before the others start. Force all three
	// claims to happen before any worker reports the limit.
	for range 3 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("concurrent transcription did not start")
		}
	}
	close(first)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	close(release)
	for range 2 {
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	}
	report, e := a.VoiceReport(ctx)
	if e != nil || report.Done != 2 || report.Issue != "limit" || report.Queued != 2 {
		t.Fatal(report, e)
	}
	if job, e := a.claimVoice(ctx, time.Now()); job != nil || e != nil {
		t.Fatal("override of concurrent cooldown")
	}
}
func TestRenewalScope(t *testing.T) {
	a, _ := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	msg := testNote(t, a, j, "older", true)
	chat, id := ids(t, a, "older")
	read := func() descriptor {
		t.Helper()
		info, err := a.lookup(t.Context(), link.AttachmentInput{Chat: chat, Message: id})
		if err != nil {
			t.Fatal(err)
		}
		var d descriptor
		raw, err := a.media.box.Open(nil, nil, info.sealed, binding(a.Owner, chat, "older", "audio"))
		if err != nil || json.Unmarshal(raw, &d) != nil {
			t.Fatal(err)
		}
		return d
	}
	cipherkey := hkdfutil.SHA256(msg.Message.AudioMessage.MediaKey, nil, []byte("WhatsApp Media Retry Notification"), 32)
	iv := bytes.Repeat([]byte{1}, 12)
	raw, _ := proto.Marshal(&waMmsRetry.MediaRetryNotification{Result: waMmsRetry.MediaRetryNotification_SUCCESS.Enum(), StanzaID: new("older"), DirectPath: new("/fake/refreshed")})
	ciphertext, err := gcmutil.Encrypt(cipherkey, iv, raw, []byte("older"))
	if err != nil {
		t.Fatal(err)
	}
	ev := &events.MediaRetry{ChatID: j, IV: iv, Ciphertext: ciphertext, MessageID: "older"}
	old := read()
	event(t, a, ev)
	if read().Path != old.Path {
		t.Fatal("unrequested renewal")
	}
	if _, err = a.DB.Exec("INSERT INTO media_renewal VALUES(?,unixepoch())", id); err != nil {
		t.Fatal(err)
	}
	ev.FromMe = true
	event(t, a, ev)
	if read().Path != old.Path {
		t.Fatal("wrong sender")
	}
	ev.FromMe = false
	event(t, a, ev)
	current := read()
	if current.Path != "/fake/refreshed" || !bytes.Equal(current.Hash, old.Hash) || !bytes.Equal(current.Key, old.Key) {
		t.Fatal("renewal not safely matched")
	}
	event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "older"})
	event(t, a, ev)
	if _, err = a.lookup(t.Context(), link.AttachmentInput{Chat: chat, Message: id}); err == nil {
		t.Fatal("revived deleted media")
	}
}
