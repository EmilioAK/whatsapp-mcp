package phone

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
)

func (a *Bridge) forward(ctx context.Context, wa remote, x link.Action, guard sendGuard) (*e2e.Message, error) {
	var kind, body, raw string
	var rev int64
	if a.DB.QueryRowContext(ctx, `SELECT r.kind,r.body,r.revision,coalesce(d.info,'') FROM records r
 JOIN chats c ON c.id=r.chat AND c.deny=0 LEFT JOIN record_details d ON d.record=r.id
 WHERE chat=? AND r.id=?`, x.SourceChat, x.Message).Scan(&kind, &body, &rev, &raw) != nil || len(body) > 16384 {
		return nil, badSource
	}
	var details link.Details
	if raw != "" && json.Unmarshal([]byte(raw), &details) != nil {
		return nil, badSource
	}
	ci := &e2e.ContextInfo{IsForwarded: new(true), ForwardingScore: new(uint32(1))}
	switch kind {
	case "text":
		return &e2e.Message{ExtendedTextMessage: &e2e.ExtendedTextMessage{Text: &body, ContextInfo: ci}}, nil
	case "location":
		if details.Location == nil {
			return nil, badSource
		}
		return makeLocation(*details.Location, ci), nil
	case "contact":
		if len(details.Contacts) != 1 {
			return nil, badSource
		}
		c := details.Contacts[0]
		if len(c.Phones) != 1 || !e164.MatchString(c.Phones[0]) || !textOK(c.Name, 160) || strings.ContainsAny(c.Name, "\r\n") {
			return nil, badSource
		}
		m := cardMessage(c.Name, c.Phones[0])
		m.ContactMessage.ContextInfo = ci
		return m, nil
	case "document", "image", "video", "sticker", "audio":
		var buf []byte
		file, err := a.readFile(ctx, link.AttachmentInput{Chat: x.SourceChat, Message: x.Message, Mode: "download"}, &buf)
		if err != nil {
			return nil, err
		}
		if body == "["+kind+"]" {
			body = ""
		}
		msg, err := upload(ctx, wa, kind, file.Name, file.MIME, body, buf, details, ci, guard)
		if err != nil {
			return nil, err
		}
		// Download and upload can take several seconds. Don't send if the
		// source was revoked, edited or restricted in the meantime.
		var ok bool
		if a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM records r JOIN chats c ON c.id=r.chat AND c.deny=0
   WHERE r.chat=? AND r.id=? AND r.revision=? AND r.kind=?)`, x.SourceChat, x.Message, rev, kind).Scan(&ok) != nil || !ok {
			return nil, badSource
		}
		return msg, nil
	}
	return nil, badSource
}

func upload(ctx context.Context, wa remote, kind, name, mimeType, caption string, buf []byte, details link.Details, ci *e2e.ContextInfo, guard sendGuard) (*e2e.Message, error) {
	if len(buf) < 1 || len(buf) > maxAttachment {
		return nil, badSize
	}
	if kind == "" {
		kind = "document"
	}
	mt := map[string]whatsmeow.MediaType{"document": whatsmeow.MediaDocument, "image": whatsmeow.MediaImage, "video": whatsmeow.MediaVideo, "sticker": whatsmeow.MediaImage, "audio": whatsmeow.MediaAudio}[kind]
	if mt == "" {
		return nil, invalidFile
	}
	if ci == nil {
		sniff := http.DetectContentType(buf)
		if (kind == "image" && sniff != "image/jpeg" && sniff != "image/png") || (kind == "video" && sniff != "video/mp4") {
			return nil, errors.New("Use a JPEG or PNG for an image and MP4 for a video, or send as a document.")
		}
	}
	if !guard.active(ctx) {
		return nil, link.Closed
	}
	u, err := wa.Upload(ctx, buf, mt)
	if err != nil || u.DirectPath == "" || u.FileLength != uint64(len(buf)) || len(u.MediaKey) != 32 || len(u.FileSHA256) != 32 || len(u.FileEncSHA256) != 32 {
		return nil, errors.New("WhatsApp media upload failed. No message was sent.")
	}
	at := time.Now().Unix()
	var msg e2e.Message
	switch kind {
	case "document":
		msg.DocumentMessage = &e2e.DocumentMessage{FileName: &name, Title: &name, Mimetype: &mimeType, Caption: &caption, ContextInfo: ci, URL: &u.URL, DirectPath: &u.DirectPath, MediaKey: u.MediaKey, MediaKeyTimestamp: &at, FileLength: &u.FileLength, FileSHA256: u.FileSHA256, FileEncSHA256: u.FileEncSHA256}
	case "image":
		msg.ImageMessage = &e2e.ImageMessage{Mimetype: &mimeType, Caption: &caption, ContextInfo: ci, URL: &u.URL, DirectPath: &u.DirectPath, MediaKey: u.MediaKey, MediaKeyTimestamp: &at, FileLength: &u.FileLength, FileSHA256: u.FileSHA256, FileEncSHA256: u.FileEncSHA256}
	case "video":
		msg.VideoMessage = &e2e.VideoMessage{Mimetype: &mimeType, Caption: &caption, ContextInfo: ci, Seconds: &details.Seconds, URL: &u.URL, DirectPath: &u.DirectPath, MediaKey: u.MediaKey, MediaKeyTimestamp: &at, FileLength: &u.FileLength, FileSHA256: u.FileSHA256, FileEncSHA256: u.FileEncSHA256}
	case "audio":
		msg.AudioMessage = &e2e.AudioMessage{Mimetype: &mimeType, ContextInfo: ci, Seconds: &details.Seconds, PTT: &details.Voice, URL: &u.URL, DirectPath: &u.DirectPath, MediaKey: u.MediaKey, MediaKeyTimestamp: &at, FileLength: &u.FileLength, FileSHA256: u.FileSHA256, FileEncSHA256: u.FileEncSHA256}
	case "sticker":
		msg.StickerMessage = &e2e.StickerMessage{Mimetype: &mimeType, ContextInfo: ci, URL: &u.URL, DirectPath: &u.DirectPath, MediaKey: u.MediaKey, MediaKeyTimestamp: &at, FileLength: &u.FileLength, FileSHA256: u.FileSHA256, FileEncSHA256: u.FileEncSHA256}
	}
	return &msg, nil
}
