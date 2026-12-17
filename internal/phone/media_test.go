package phone

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestAttachmentHistoryReplay(t *testing.T) {
	a, _ := testBridge(t)
	ctx := t.Context()
	j := types.NewJID("18005550123", types.DefaultUserServer)
	h := history(j, "orig", "")
	file := []byte("synthetic workbook")
	hash := sha256.Sum256(file)
	key := bytes.Repeat([]byte{9}, 32)
	m := &e2e.Message{DocumentMessage: &e2e.DocumentMessage{
		FileName: new("../../example.xlsx"), FileLength: new(uint64(len(file))), Mimetype: new("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"),
		DirectPath: new("/fake/test"), MediaKey: key, FileSHA256: hash[:], FileEncSHA256: hash[:],
	}}
	h.Data.Conversations[0].Messages[0].Message.Message = m
	event(t, a, h) // Indexed before attachment support
	var x link.AttachmentInput
	if err := a.DB.QueryRow("SELECT id,chat FROM records WHERE mid='orig'").Scan(&x.Message, &x.Chat); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "media.key")
	if err := a.EnableMedia(path); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("bad key permissions")
	}
	event(t, a, h)
	v, err := a.lookup(ctx, x)
	if err != nil || len(v.sealed) == 0 || bytes.Contains(v.sealed, []byte("example")) || bytes.Contains(v.sealed, key) {
		t.Fatal("unprotected descriptor", err)
	}
	if err := a.EnableMedia(path); err != nil {
		t.Fatal(err)
	}
	info, err := a.Attachment(ctx, x)
	if err != nil || info.Name != "example.xlsx" || info.Size != len(file) || info.SHA256 != hex.EncodeToString(hash[:]) || info.Data != "" {
		t.Fatal(info, err)
	}
	a.media.cachedHash = string(hash[:])
	a.media.cachedBytes = file
	x.Mode = "download"
	x.Limit = 6
	var got []byte
	for {
		chunk, err := a.Attachment(ctx, x)
		if err != nil {
			t.Fatal(err)
		}
		b, err := base64.StdEncoding.DecodeString(chunk.Data)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, b...)
		if chunk.Next == 0 {
			break
		}
		if chunk.Next != len(got) {
			t.Fatal("offset mismatch")
		}
		x.Offset = chunk.Next
	}
	if !bytes.Equal(file, got) {
		t.Fatal("file mismatch")
	}
	for _, invalid := range []link.AttachmentInput{{Chat: "other", Message: x.Message}, {Chat: x.Chat, Message: x.Message, Limit: maxChunk + 1}, {Chat: x.Chat, Message: x.Message, Offset: -1}, {Chat: x.Chat, Message: x.Message, Mode: "download", Offset: len(file)}} {
		if _, err := a.Attachment(ctx, invalid); err == nil {
			t.Fatal("bad attachment input accepted")
		}
	}
	once := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: j}, ID: "once", Timestamp: time.Now()}, Message: m, IsViewOnce: true}
	event(t, a, once)
	if _, err := a.DB.Exec("UPDATE attachments SET sealed=zeroblob(32)"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Attachment(ctx, x); err == nil {
		t.Fatal("tampered descriptor accepted")
	}
	event(t, a, &events.DeleteForMe{ChatJID: j, MessageID: "orig"})
	event(t, a, h)
	if _, err := a.Attachment(ctx, x); err == nil {
		t.Fatal("revoked file returned")
	}
	var n int
	if err := a.DB.QueryRow("SELECT count(*) FROM attachments").Scan(&n); err != nil || n != 0 {
		t.Fatal("leaked descriptor", err, n)
	}
}
