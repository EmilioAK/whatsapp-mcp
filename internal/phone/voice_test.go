package phone

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/archive"
	"example.local/whatsapp-mcp/internal/broker"
	"example.local/whatsapp-mcp/internal/voice"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func testNote(t *testing.T, a *Bridge, j types.JID, mid string, ptt bool) *events.Message {
	t.Helper()
	buf := []byte("synthetic audio")
	hash := sha256.Sum256(buf)
	a.media.cachedHash = string(hash[:])
	a.media.cachedBytes = buf
	m := &e2e.Message{AudioMessage: &e2e.AudioMessage{PTT: &ptt, Seconds: new(uint32(4)), Mimetype: new("audio/ogg; codecs=opus"), FileLength: new(uint64(len(buf))), FileSHA256: hash[:], FileEncSHA256: hash[:], MediaKey: bytes.Repeat([]byte{7}, 32), DirectPath: new("/fake/audio")}}
	return live(t, a, j, mid, time.Now(), m, false)
}

func TestVoiceLifecycle(t *testing.T) {
	a, db := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	ctx := t.Context()
	testNote(t, a, j, "ordinary", false)
	e := testNote(t, a, j, "ptt", true)
	event(t, a, e)
	chat, id := ids(t, a, "ptt")
	ref := fmt.Sprintf(`{"chatId":%q,"messageId":%d}`, chat, id)
	inspect(t, a, db, "messages", fmt.Sprintf(`{"chatId":%q,"kind":"audio"}`, chat), 2, `"transcriptStatus":"queued"`)
	n := 0
	gen := func(_ context.Context, r voice.Request) voice.Result {
		n++
		if string(r.Audio) != "synthetic audio" || r.MIME != "audio/ogg" {
			t.Fatal("audio changed")
		}
		return voice.Result{State: "done", Text: "De trein " + strings.Repeat("ø", 3400) + " reisschema", Model: voice.Model}
	}
	ok := func() bool { return true }
	if did, err := a.RunVoice(ctx, func() bool { return false }, gen); did || err != nil {
		t.Fatal("processed while paused")
	}
	did, err := a.RunVoice(ctx, ok, gen)
	if !did || err != nil || n != 1 {
		t.Fatal(did, err, n)
	}
	event(t, a, e)
	if did, err := a.RunVoice(ctx, ok, gen); did || err != nil || n != 1 {
		t.Fatal("processed twice", did, err)
	}
	inspect(t, a, db, "search", `{"anyOf":["reisschema"]}`, 1, `"transcriptTruncated":true`, `"transcript":"De trein`, `"text":"[audio]"`)
	inspect(t, a, db, "transcript", ref, 1, `"nextOffset":3200`, `"machineGenerated":true`)
	inspect(t, a, db, "transcript", strings.TrimSuffix(ref, "}")+`,"offset":3200}`, 1, "reisschema")
	event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "ptt"})
	event(t, a, e)
	inspect(t, a, db, "search", `{"anyOf":["trein"]}`, 0)
	var indexed int
	if err := a.DB.QueryRow("SELECT count(*) FROM voice_idx WHERE voice_idx MATCH 'trein'").Scan(&indexed); err != nil || indexed != 0 {
		t.Fatal("stale FTS", err)
	}
	report, err := a.VoiceReport(ctx)
	if err != nil || report != (VoiceReport{}) {
		t.Fatal("stale transcript", report, err)
	}
}
func TestVoiceChangesWhileRunning(t *testing.T) {
	for _, test := range []string{"revoked", "excluded", "paused", "limited", "expired", "silent"} {
		t.Run(test, func(t *testing.T) {
			a, db := testBridge(t)
			withFiles(t, a)
			ctx := t.Context()
			j := types.NewJID("18005550056", types.DefaultUserServer)
			testNote(t, a, j, "test", true)
			chat, _ := ids(t, a, "test")
			allowed := true
			worker := func(_ context.Context, _ voice.Request) voice.Result {
				switch test {
				case "revoked":
					event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "test"})
				case "excluded":
					if e := a.Write(ctx, func(b *Batch) { b.block(chat) }); e != nil {
						t.Fatal(e)
					}
				case "paused":
					allowed = false
				case "limited":
					return voice.Result{State: "limit", Retry: 1800}
				case "expired":
					return voice.Fail("login")
				case "silent":
					return voice.Fail("empty")
				}
				return voice.Result{State: "done", Text: "discardme", Model: voice.Model}
			}
			if did, e := a.RunVoice(ctx, func() bool { return allowed }, worker); !did || e != nil {
				t.Fatal(did, e)
			}
			inspect(t, a, db, "search", `{"anyOf":["discardme"]}`, 0)
			if did, e := a.RunVoice(ctx, func() bool { return true }, worker); did || e != nil {
				t.Fatal("ignored backoff")
			}
			r, e := a.VoiceReport(ctx)
			if e != nil || r.Done != 0 {
				t.Fatal(r, e)
			}
			if test == "limited" && r.Issue != "limit" || test == "expired" && r.Issue != "login" || test == "silent" && r.Unavailable != 1 {
				t.Fatal(r)
			}
		})
	}
}
func TestVoiceSensitiveExcluded(t *testing.T) {
	a, _ := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	eventBase := testNote(t, a, j, "ordinary", false)
	eventBase.Message.AudioMessage.PTT = new(true)
	eventBase.Info.ID = "once"
	eventBase.Message.AudioMessage.ViewOnce = new(true)
	event(t, a, eventBase)
	eventBase.Info.ID = "temporary"
	eventBase.Message.AudioMessage.ViewOnce = nil
	eventBase.IsEphemeral = true
	event(t, a, eventBase)
	if r, e := a.VoiceReport(t.Context()); e != nil || r != (VoiceReport{}) {
		t.Fatal(r, e)
	}
}
func TestLiveCodeMode(t *testing.T) {
	bin := os.Getenv("WA_DEMO_BIN")
	if bin == "" {
		t.Skip("requires built sandbox")
	}
	a, db := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	ctx := t.Context()
	testNote(t, a, j, "ptt", true)
	if _, err := a.RunVoice(ctx, func() bool { return true }, func(context.Context, voice.Request) voice.Result {
		return voice.Result{State: "done", Text: "Station Noord", Model: voice.Model}
	}); err != nil {
		t.Fatal(err)
	}
	live(t, a, j, "sheet", time.Now(), &e2e.Message{DocumentMessage: &e2e.DocumentMessage{FileName: new("train.xlsx"), Caption: new("railways")}}, false)
	snap, err := archive.Snapshot(ctx, db, a.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	code := `() => {
 const [note]=wa.search({anyOf:["Noord"]}).items;
 const p={chatId:note.chatId,messageId:note.id};
 const d=wa.attachments({filename:"TRAIN",extension:"xlsx"}).items[0];
 return [wa.transcript(p).transcript,d.filename,wa.chats({unread:true}).items[0].unreadCount,typeof wa.group,typeof wa.poll,typeof wa.receipts,typeof wa.send];
 }`
	result, err := broker.New(snap, filepath.Join(filepath.Dir(bin), "wa-sandbox")).Execute(ctx, code)
	if err != nil || string(result.Value) != `["Station Noord","train.xlsx",2,"function","function","function","undefined"]` {
		t.Fatal(err, string(result.Value))
	}
}
