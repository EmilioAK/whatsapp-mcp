package phone

import (
	"context"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestRecoverTimestampTiesAndLatest(t *testing.T) {
	a, _ := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	alt := types.NewJID("77123456789", types.HiddenUserServer)
	ctx := t.Context()
	if err := a.Write(ctx, func(b *Batch) { b.channel(j, alt, "Test", false) }); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	file := &e2e.Message{DocumentMessage: &e2e.DocumentMessage{FileName: new("test.pdf")}}
	live(t, a, j, "wanted", at, file, false)
	live(t, a, j, "tie", at, file, false)
	other := types.NewJID("18005550057", types.DefaultUserServer)
	live(t, a, other, "elsewhere", at.Add(time.Second), file, false)
	chat, rec := ids(t, a, "wanted")
	x := link.AttachmentInput{Chat: chat, Message: rec}
	target, err := a.lookup(ctx, x)
	if err != nil {
		t.Fatal(err)
	}
	request := func(first bool, count int) *e2e.PeerDataOperationRequestMessage {
		t.Helper()
		m, err := a.recoveryMessage(ctx, x, target, count, first)
		if err != nil {
			t.Fatal(err)
		}
		return m.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	}
	h := request(true, 1).GetHistorySyncOnDemandRequest()
	if h.GetChatJID() != j.String() || h.GetMode() != e2e.PeerDataOperationRequestMessage_HistorySyncOnDemandRequest_INITIAL_REVERSE_HISTORY || h.GetOnDemandMsgCount() != 2 || h.OldestMsgID != nil || h.OldestMsgTimestampMS != nil {
		t.Fatal("latest-message request left the target chat, omitted a tie or supplied an invented anchor")
	}
	p := request(false, 1).GetPlaceholderMessageResendRequest()
	if len(p) != 1 || p[0].GetMessageKey().GetRemoteJID() != j.String() || p[0].GetMessageKey().GetID() != "wanted" || p[0].GetMessageKey().GetFromMe() {
		t.Fatal("wrong exact record or chat when no newer second exists")
	}
	live(t, a, j, "anchor", at.Add(3*time.Second), file, true)
	live(t, a, j, "peer", at.Add(3*time.Second), file, false)
	for count, want := range map[int]int32{1: 3, 50: 50} {
		h := request(true, count).GetHistorySyncOnDemandRequest()
		if h.GetChatJID() != j.String() || h.GetOldestMsgID() != "anchor" || !h.GetOldestMsgFromMe() || h.GetOldestMsgTimestampMS() != at.Unix()+3 || h.GetOnDemandMsgCount() != want {
			t.Fatal("history window omitted timestamp tie")
		}
	}
	if p := request(false, 1).GetPlaceholderMessageResendRequest(); len(p) != 1 || p[0].GetMessageKey().GetRemoteJID() != j.String() {
		t.Fatal("anchored fallback changed identity")
	}
}

func TestRecoverLabels(t *testing.T) {
	a, _ := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	m := &e2e.Message{DocumentMessage: &e2e.DocumentMessage{FileName: new("train.xlsx")}}
	e := live(t, a, j, "older", time.Now().Add(-time.Hour), m, false)
	live(t, a, j, "latest", time.Now(), m, false)
	if _, err := a.DB.Exec("DELETE FROM file_info"); err != nil {
		t.Fatal(err)
	}
	event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "latest"})
	enabled := false
	ready := func() bool { return enabled }
	n := 0
	request := func(_ context.Context, x link.AttachmentInput, info target, count int) error {
		if info.mid != "older" || x.Chat == "" || info.kind != "document" || count != 50 {
			t.Fatal("wrong recovery target")
		}
		n++
		return nil
	}
	check := func(probe bool, status string, missing int) {
		t.Helper()
		res, err := a.recover(t.Context(), "documents", probe, ready, request)
		if err != nil || res.Missing != missing || res.Status != status {
			t.Fatal(err, res)
		}
	}
	if _, err := a.recover(t.Context(), "documents", false, ready, request); err == nil {
		t.Fatal("not paused")
	}
	enabled = true
	check(true, "pending", 1)
	check(false, "requested", 1)
	check(false, "wait", 1)
	a.media.recovery = time.Time{}
	check(false, "exhausted", 1)
	event(t, a, e)
	check(false, "complete", 0)
	if n != 1 {
		t.Fatal("duplicate peer request")
	}
}

func TestRetryOnlyTransientVoiceFailures(t *testing.T) {
	a, _ := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	for _, mid := range []string{"silent", "bad", "old", "success"} {
		testNote(t, a, j, mid, true)
	}
	_, err := a.DB.Exec(`UPDATE voice_notes SET state='unavailable',attempts=5;
 UPDATE voice_notes SET state='done',transcript='already done' WHERE record=4;
 INSERT INTO voice_reasons(record,reason) VALUES(1,'empty'),(2,'unsupported'),(3,'expired'),(4,'temporary')`)
	if err != nil {
		t.Fatal(err)
	}
	ok := func() bool { return true }
	if r, e := a.RetryVoices(t.Context(), true, ok); e != nil || r.Missing != 1 || r.Total != 4 {
		t.Fatal(r, e)
	}
	if _, e := a.RetryVoices(t.Context(), false, func() bool { return false }); e == nil {
		t.Fatal("requeued while suspended")
	}
	if r, e := a.RetryVoices(t.Context(), false, ok); e != nil || r.Status != "queued" {
		t.Fatal(r, e)
	}
	if j, e := a.claimVoice(t.Context(), time.Now()); e != nil || j == nil || j.id != 3 {
		t.Fatal(j, e)
	}
	if j, e := a.claimVoice(t.Context(), time.Now()); e != nil || j != nil {
		t.Fatal("requeued ineligible note")
	}
}
