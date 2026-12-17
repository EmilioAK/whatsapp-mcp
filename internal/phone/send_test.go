package phone

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type filesRemote struct {
	fakeRemote
	uploaded   []byte
	uploadType whatsmeow.MediaType
	onUpload   func()
	choices    []string
}

func (f *filesRemote) Upload(_ context.Context, b []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	f.uploaded = b
	f.uploadType = kind
	if f.onUpload != nil {
		f.onUpload()
	}
	hash := sha256.Sum256(b)
	return whatsmeow.UploadResponse{FileLength: uint64(len(b)), DirectPath: "/test-media", MediaKey: bytes.Repeat([]byte{7}, 32), FileSHA256: hash[:], FileEncSHA256: hash[:]}, nil
}
func (f *filesRemote) BuildPollVote(_ context.Context, orig *types.MessageInfo, names []string) (*e2e.Message, error) {
	f.choices = names
	return &e2e.Message{PollUpdateMessage: &e2e.PollUpdateMessage{PollCreationMessageKey: (&whatsmeow.Client{}).BuildMessageKey(orig.Chat, types.EmptyJID, orig.ID)}}, nil
}

func withFiles(t *testing.T, a *Bridge) {
	t.Helper()
	dir := t.TempDir()
	if err := a.EnableMedia(filepath.Join(dir, "media.key")); err != nil {
		t.Fatal(err)
	}
	if err := a.OpenOutbox(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Outbox.Close() })
}

func TestSendRich(t *testing.T) {
	a, db := testBridge(t)
	withFiles(t, a)
	j := types.NewJID("18005550056", types.DefaultUserServer)
	event(t, a, history(j, "orig", "museum tickets"))
	chat, id := ids(t, a, "orig")
	f := new(filesRemote)
	send := func(x link.Action) link.Result {
		t.Helper()
		before := f.calls
		res := a.apply(t.Context(), x, f)
		if !res.OK || res.ID == 0 || f.calls != before+1 {
			t.Fatalf("send %s failed %+v", x.Action, res)
		}
		return res
	}
	send(link.Action{Action: "forward", SourceChat: chat, Message: id, Chat: "self"})
	if m := f.last.GetExtendedTextMessage(); m.GetText() != "museum tickets" || !m.GetContextInfo().GetIsForwarded() || m.GetContextInfo().GetParticipant() != "" || !a.isSelf(f.to) {
		t.Fatal("wrong forward content")
	}
	send(link.Action{Action: "send_location", Chat: chat, Latitude: new(0.0), Longitude: new(-120.0), Name: "Point"})
	if f.last.GetLocationMessage().GetDegreesLongitude() != -120 {
		t.Fatal("location")
	}
	send(link.Action{Action: "send_contact", Chat: chat, Number: "+18005550999", Name: "Sample, Pat"})
	if !strings.Contains(f.last.GetContactMessage().GetVcard(), "FN:Sample\\, Pat") {
		t.Fatal("contact")
	}
	poll := send(link.Action{Action: "create_poll", Chat: chat, Text: "Tea?", Options: []string{"Yes", "No"}})
	if len(f.last.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Fatal("missing poll secret")
	}
	send(link.Action{Action: "vote", Chat: chat, Message: poll.ID, Selections: []int{2}})
	if len(f.choices) != 1 || f.choices[0] != "No" {
		t.Fatal("vote")
	}
	ref := fmt.Sprintf(`{"chatId":%q,"messageId":%d}`, chat, poll.ID)
	inspect(t, a, db, "poll", ref, 1, `"votesPerOption":[0,1]`)
	time.Sleep(2 * time.Millisecond)
	send(link.Action{Action: "retract_vote", Chat: chat, Message: poll.ID})
	inspect(t, a, db, "poll", ref, 0, `"votesPerOption":[0,0]`)
	data := []byte("file test bytes")
	file, err := a.StageLocal(t.Context(), "../../report.txt", "text/plain", bytes.NewReader(data))
	if err != nil || file.Name != "report.txt" {
		t.Fatal(file, err)
	}
	sent := send(link.Action{Action: "send_attachment", Chat: chat, File: file.ID, Text: "final"})
	if !bytes.Equal(f.uploaded, data) || f.uploadType != whatsmeow.MediaDocument || f.last.GetDocumentMessage().GetCaption() != "final" {
		t.Fatal("document")
	}
	inspect(t, a, db, "attachments", `{"filename":"report"}`, 1, `"filename":"report.txt"`)
	hash := sha256.Sum256(data)
	a.media.cachedHash = string(hash[:])
	a.media.cachedBytes = data
	send(link.Action{Action: "forward", SourceChat: chat, Message: sent.ID, Chat: "self"})
	if f.last.GetDocumentMessage().GetFileName() != file.Name || !f.last.GetDocumentMessage().GetContextInfo().GetIsForwarded() {
		t.Fatal("forwarded document")
	}
	for _, v := range []struct {
		kind, data string
		want       whatsmeow.MediaType
	}{
		{"image", "\x89PNG\r\n\x1a\nabc", whatsmeow.MediaImage},
		{"video", "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom", whatsmeow.MediaVideo},
	} {
		staged, err := a.StageLocal(t.Context(), "sample", "", strings.NewReader(v.data))
		if err != nil {
			t.Fatal(err)
		}
		send(link.Action{Action: "send_attachment", Chat: chat, Kind: v.kind, File: staged.ID})
		if f.uploadType != v.want {
			t.Fatal("wrong upload type")
		}
	}
	count := f.calls
	bad := []link.Action{
		{Action: "vote", Chat: chat, Message: poll.ID, Selections: []int{0}},
		{Action: "vote", Chat: "self", Message: poll.ID, Selections: []int{1}},
		{Action: "vote", Chat: chat, Message: poll.ID, Selections: []int{1, 2}},
		{Action: "create_poll", Chat: chat, Text: "question", Options: []string{"YES", "yes"}},
		{Action: "forward", Chat: chat, SourceChat: "self", Message: id},
		{Action: "send_location", Chat: chat, Latitude: new(91.0), Longitude: new(0.0)},
		{Action: "send_attachment", Chat: chat, Kind: "image", File: file.ID},
		{Action: "send_contact", Chat: chat, Name: "Joe\r\nEMAIL:no", Number: "+18005550123"},
		{Action: "send", Chat: chat, Text: "hello", File: file.ID},
		{Action: "send_attachment", Chat: chat, Phone: "+18005550123", File: file.ID},
	}
	for _, x := range bad {
		if a.apply(t.Context(), x, f).OK || count != f.calls {
			t.Fatal("accepted invalid request", x.Action)
		}
	}
	ready := true
	f.onUpload = func() { ready = false }
	x := link.Action{Action: "send_attachment", Chat: chat, File: file.ID}
	if a.checked(t.Context(), x, f, func() bool { return ready }).OK || count != f.calls {
		t.Fatal("pause did not invalidate pending send")
	}
	// Look up the exact WhatsApp ID, independent of how many fake actions preceded it.
	var mid string
	if err := a.DB.QueryRow("SELECT mid FROM records WHERE id=?", sent.ID).Scan(&mid); err != nil {
		t.Fatal(err)
	}
	f.onUpload = func() { event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: mid}) }
	if a.apply(t.Context(), link.Action{Action: "forward", SourceChat: chat, Message: sent.ID, Chat: "self"}, f).OK || count != f.calls {
		t.Fatal("revocation while forwarding")
	}
}

func TestStageInputLimits(t *testing.T) {
	for _, s := range []string{"http://files.oaiusercontent.com/x", "https://example.org/", "file:///tmp/x", "https://not-oaiusercontent.com/file", "https://files.oaiusercontent.com@localhost/file", "https://files.oaiusercontent.com:999/file", "https://chatgpt.com/logout", "https://169.254.169.254/meta"} {
		u, _ := url.Parse(s)
		if trustedFile(u) {
			t.Fatal("accepted bad file source")
		}
	}
	for _, s := range []string{"https://files.oaiusercontent.com/a?x=sample", "https://chatgpt.com/backend-api/files/a/download"} {
		u, _ := url.Parse(s)
		if !trustedFile(u) {
			t.Fatal("incorrectly blocked trusted source")
		}
	}
	for _, s := range []string{"127.0.0.1", "::1", "::ffff:10.1.1.1", "169.254.169.254", "fe80::a", "192.168.1.1", "100.65.0.4"} {
		if publicIP(netip.MustParseAddr(s)) {
			t.Fatal("private file address")
		}
	}
	a, _ := testBridge(t)
	withFiles(t, a)
	if _, err := a.StageLocal(t.Context(), "name", "", strings.NewReader("")); !errors.Is(err, badSize) {
		t.Fatal(err)
	}
}
