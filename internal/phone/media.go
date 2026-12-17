package phone

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/outbox"
	"go.mau.fi/whatsmeow"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
)

const maxAttachment = outbox.MaxFile
const maxChunk = 96 << 10

type mediaStore struct {
	slots       chan struct{}
	cache       sync.Mutex
	recovery    time.Time
	box         cipher.AEAD
	mu          sync.Mutex
	last        map[int64]time.Time
	cachedHash  string
	cachedBytes []byte
	clear       *time.Timer
}
type descriptor struct {
	Name, MIME, Path   string
	Size               uint64
	Key, Hash, EncHash []byte
}
type mediaProto interface {
	whatsmeow.DownloadableMessage
	GetMimetype() string
	GetFileLength() uint64
}

func (a *Index) EnableMedia(path string) error {
	k, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		k = make([]byte, 32)
		if _, err = rand.Read(k); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(k)
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	} else if err != nil {
		return err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	a.media = &mediaStore{box: box, slots: make(chan struct{}, 5), last: make(map[int64]time.Time)}
	return nil
}
func cleanLabel(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return -1
		}
		return r
	}, name)
	return trim(name, 200)
}
func safeName(raw, kind, contentType string) string {
	name := cleanLabel(filepath.Base(strings.ReplaceAll(raw, "\\", "/")))
	if name != "" && name != "." && name != ".." && name != "/" {
		return name
	}
	ext := map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "video/mp4": ".mp4", "audio/ogg": ".ogg", "image/webp": ".webp", "application/pdf": ".pdf", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": ".xlsx"}[contentType]
	return kind + ext
}
func binding(owner, chat, mid, kind string) []byte {
	return []byte(owner + "\x00" + chat + "\x00" + mid + "\x00" + kind)
}

// Only the linked device can unseal media keys. The broker reads a separate,
// limited view of messages. Never retain the whole protobuf or any thumbnail.
func (b *Batch) retainMedia(r entry, m *e2e.Message) {
	if b.err != nil {
		return
	}
	var v mediaProto
	var name string
	switch r.kind {
	case "document":
		v = m.GetDocumentMessage()
		name = m.GetDocumentMessage().GetFileName()
	case "image":
		v = m.GetImageMessage()
	case "audio":
		v = m.GetAudioMessage()
	case "video":
		v = m.GetVideoMessage()
	case "sticker":
		v = m.GetStickerMessage()
	default:
		return
	}
	mimeType, _, err := mime.ParseMediaType(v.GetMimetype())
	if err != nil || len(mimeType) > 192 {
		mimeType = "application/octet-stream"
	}
	d := descriptor{Name: safeName(name, r.kind, mimeType), MIME: mimeType, Path: v.GetDirectPath(), Size: v.GetFileLength(), Key: v.GetMediaKey(), Hash: v.GetFileSHA256(), EncHash: v.GetFileEncSHA256()}
	b.fileInfo(r, d, m.GetDocumentMessage().GetTitle())
	b.queueVoice(r, d, m.GetAudioMessage().GetPTT())
	if b.media == nil || !d.valid() {
		return
	}
	data, err := json.Marshal(d)
	if err != nil {
		b.err = err
		return
	}
	sealed := b.media.box.Seal(nil, nil, data, binding(b.owner, r.chat, r.mid, r.kind))
	b.exec(`INSERT INTO attachments(record,sealed)
 SELECT id,? FROM records WHERE chat=? AND mid=? AND kind=? AND mine=? AND revision<=? AND (mine=1 OR sender=? OR EXISTS (SELECT 1 FROM chats c WHERE c.id=records.chat AND c.type='direct'))
 ON CONFLICT(record) DO UPDATE SET sealed=excluded.sealed`, sealed, r.chat, r.mid, r.kind, r.mine, r.revision, r.sender)
}
func (d descriptor) valid() bool {
	return strings.HasPrefix(d.Path, "/") && len(d.Path) < 8192 && len(d.Key) == 32 && len(d.Hash) == 32 && len(d.EncHash) == 32 && d.Size > 0 && d.Size <= 1<<42
}

var mediaBusy = errors.New("An attachment is already loading. Try again shortly.")
var noAttachment = errors.New("No eligible attachment with this message ID in this chat.")
var unavailable = errors.New("Waiting for the original media information. Keep WhatsApp online on your phone and try again shortly.")

type target struct {
	mid, kind, addr, sender, sent string
	mine                          bool
	sealed                        []byte
}

func (a *Bridge) lookup(ctx context.Context, x link.AttachmentInput) (target, error) {
	var t target
	err := a.DB.QueryRowContext(ctx, `SELECT r.mid,r.kind,c.addr,r.sender,r.sent,r.mine,a.sealed
 FROM records r JOIN chats c ON c.id=r.chat LEFT JOIN attachments a ON a.record=r.id
 WHERE r.chat=? AND r.id=? AND c.deny=0 AND r.kind IN ('document','video','image','sticker','audio')`, x.Chat, x.Message).Scan(&t.mid, &t.kind, &t.addr, &t.sender, &t.sent, &t.mine, &t.sealed)
	if err != nil {
		return target{}, noAttachment
	}
	return t, nil
}

// For records indexed before file support, ask our own phone for the original
// immediately before the next message. This is a linked-device protocol request,
// never a user-visible message to the contact.
func (a *Bridge) requestOriginal(ctx context.Context, x link.AttachmentInput, t target) error {
	return a.requestWindow(ctx, x, t, 1)
}
func (a *Bridge) requestWindow(ctx context.Context, x link.AttachmentInput, t target, count int) error {
	media := a.media
	current := time.Now()
	for id, last := range media.last {
		if current.Sub(last) > 2*time.Minute {
			delete(media.last, id)
		}
	}
	if previous := media.last[x.Message]; current.Sub(previous) < 25*time.Second {
		return nil
	}
	if len(media.last) >= 12 {
		return unavailable
	}
	request, err := a.recoveryMessage(ctx, x, t, count, media.last[x.Message].IsZero())
	if err != nil {
		return err
	}
	media.last[x.Message] = current
	sendCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	_, err = a.Client.SendPeerMessage(sendCtx, request)
	if err != nil {
		return unavailable
	}
	return nil
}

type boundedFile struct {
	file *os.File
	max  int64
}

func (f boundedFile) Read(p []byte) (int, error)            { return f.file.Read(p) }
func (f boundedFile) ReadAt(p []byte, n int64) (int, error) { return f.file.ReadAt(p, n) }
func (f boundedFile) Seek(n int64, w int) (int64, error)    { return f.file.Seek(n, w) }
func (f boundedFile) Stat() (os.FileInfo, error)            { return f.file.Stat() }
func (f boundedFile) Truncate(n int64) error {
	if n < 0 || n > f.max {
		return io.ErrShortWrite
	}
	return f.file.Truncate(n)
}
func (f boundedFile) WriteAt(p []byte, n int64) (int, error) {
	if n < 0 || n > f.max-int64(len(p)) {
		return 0, io.ErrShortWrite
	}
	return f.file.WriteAt(p, n)
}
func (f boundedFile) Write(p []byte) (int, error) {
	n, err := f.file.Seek(0, io.SeekCurrent)
	if err != nil || n > f.max-int64(len(p)) {
		return 0, io.ErrShortWrite
	}
	return f.file.Write(p)
}

func (a *Bridge) fetch(ctx context.Context, d descriptor, kind string) ([]byte, error) {
	if d.Size > maxAttachment {
		return nil, errors.New("Attachment exceeds the 25 MiB limit.")
	}
	a.media.cache.Lock()
	if a.media.cachedHash == string(d.Hash) && uint64(len(a.media.cachedBytes)) == d.Size {
		data := a.media.cachedBytes
		a.media.cache.Unlock()
		return data, nil
	}
	a.media.cache.Unlock()
	mt := map[string]whatsmeow.MediaType{"document": whatsmeow.MediaDocument, "image": whatsmeow.MediaImage, "video": whatsmeow.MediaVideo, "audio": whatsmeow.MediaAudio, "sticker": whatsmeow.MediaImage}[kind]
	if mt == "" {
		return nil, noAttachment
	}
	if kind == "sticker" {
		kind = "image"
	}
	f, err := os.CreateTemp("", "wa-attachment-*")
	if err != nil {
		return nil, errors.New("Private temporary file unavailable.")
	}
	defer f.Close()
	if os.Remove(f.Name()) != nil {
		return nil, errors.New("Temporary file privacy check failed.")
	}
	out := boundedFile{file: f, max: int64(d.Size) + 65536}
	err = a.Client.DownloadMediaWithPathToFile(ctx, d.Path, d.EncHash, d.Hash, d.Key, mt, kind, false, out)
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) {
		return nil, mediaExpired
	}
	if err != nil {
		return nil, errors.New("WhatsApp could not return a verified copy. The media may have expired.")
	}
	buf, err := io.ReadAll(io.NewSectionReader(f, 0, int64(d.Size)+1))
	sum := sha256.Sum256(buf)
	if err != nil || uint64(len(buf)) != d.Size || !bytes.Equal(sum[:], d.Hash) {
		return nil, errors.New("Attachment size or hash verification failed.")
	}
	a.media.cache.Lock()
	defer a.media.cache.Unlock()
	a.media.cachedHash = string(d.Hash)
	a.media.cachedBytes = buf
	if a.media.clear != nil {
		a.media.clear.Stop()
	}
	a.media.clear = time.AfterFunc(2*time.Minute, func() {
		a.media.cache.Lock()
		defer a.media.cache.Unlock()
		if a.media.cachedHash == string(sum[:]) {
			a.media.cachedHash = ""
			a.media.cachedBytes = nil
		}
	})
	return buf, nil
}
func (a *Bridge) Attachment(ctx context.Context, x link.AttachmentInput) (link.File, error) {
	return a.readFile(ctx, x, nil)
}
func (a *Bridge) readFile(ctx context.Context, x link.AttachmentInput, whole *[]byte) (link.File, error) {
	if a.media == nil || x.Chat == "" || x.Message <= 0 || x.Offset < 0 || x.Limit < 0 || x.Limit > maxChunk ||
		(x.Mode != "download" && x.Mode != "info" && x.Mode != "") {
		return link.File{}, noAttachment
	}
	select {
	case a.media.slots <- struct{}{}:
		defer func() { <-a.media.slots }()
	default:
		return link.File{}, mediaBusy
	}
	t, err := a.lookup(ctx, x)
	if err != nil {
		return link.File{}, err
	}
	if len(t.sealed) == 0 {
		if !a.media.mu.TryLock() {
			return link.File{}, mediaBusy
		}
		err = a.requestOriginal(ctx, x, t)
		a.media.mu.Unlock()
		if err != nil {
			return link.File{}, err
		}
		ticker := time.NewTicker(350 * time.Millisecond)
		defer ticker.Stop()
		timer := time.NewTimer(7 * time.Second)
		defer timer.Stop()
		for len(t.sealed) == 0 {
			select {
			case <-timer.C:
				return link.File{}, unavailable
			case <-ctx.Done():
				return link.File{}, unavailable
			case <-ticker.C:
			}
			t, err = a.lookup(ctx, x)
			if err != nil {
				return link.File{}, err
			}
		}
	}
	data, err := a.media.box.Open(nil, nil, t.sealed, binding(a.Owner, x.Chat, t.mid, t.kind))
	var d descriptor
	if err != nil || json.Unmarshal(data, &d) != nil || !d.valid() {
		return link.File{}, noAttachment
	}
	result := link.File{Name: d.Name, MIME: d.MIME, Size: int(d.Size), SHA256: hex.EncodeToString(d.Hash)}
	if x.Mode != "download" {
		return result, nil
	}
	if x.Limit == 0 {
		x.Limit = maxChunk
	}
	if x.Offset >= result.Size {
		return link.File{}, fmt.Errorf("Offset outside attachment.")
	}
	buf, err := a.fetch(ctx, d, t.kind)
	if errors.Is(err, mediaExpired) && a.requestReupload(ctx, x, t, d) {
		t, d, err = a.waitReupload(ctx, x, t, d)
		if err == nil {
			buf, err = a.fetch(ctx, d, t.kind)
		}
	}
	if err != nil {
		return link.File{}, err
	}
	current, err := a.lookup(ctx, x)
	if err != nil || !bytes.Equal(current.sealed, t.sealed) {
		return link.File{}, noAttachment
	}
	if whole != nil {
		*whole = buf
		return result, nil
	}
	end := min(x.Offset+x.Limit, len(buf))
	result.Data = base64.StdEncoding.EncodeToString(buf[x.Offset:end])
	if end < len(buf) {
		result.Next = end
	}
	return result, nil
}
