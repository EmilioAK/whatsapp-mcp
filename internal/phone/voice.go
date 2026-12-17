package phone

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/voice"
)

// The message FK is the retention policy. No free-standing transcript cache,
// and no copy of message data in a separate worker-owned database.
const voiceSchema = `
CREATE TABLE IF NOT EXISTS voice_notes(
 record INTEGER PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,
 digest TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'queued', attempts INTEGER NOT NULL DEFAULT 0,
 due INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '', transcript TEXT NOT NULL DEFAULT '',
 updated INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS voice_due ON voice_notes(state,due);
CREATE TABLE IF NOT EXISTS voice_reasons(
 record INTEGER PRIMARY KEY REFERENCES voice_notes(record) ON DELETE CASCADE,
 reason TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS voice_worker(
 id INTEGER PRIMARY KEY, error TEXT NOT NULL DEFAULT '', retry INTEGER NOT NULL DEFAULT 0);
INSERT OR IGNORE INTO voice_worker(id) VALUES(1);
CREATE VIRTUAL TABLE IF NOT EXISTS voice_idx USING fts5(transcript,content='voice_notes',content_rowid='record');
CREATE TRIGGER IF NOT EXISTS voice_insert AFTER INSERT ON voice_notes BEGIN
 INSERT INTO voice_idx(rowid,transcript) VALUES(new.record,new.transcript); END;
CREATE TRIGGER IF NOT EXISTS voice_delete AFTER DELETE ON voice_notes BEGIN
 INSERT INTO voice_idx(voice_idx,rowid,transcript) VALUES('delete',old.record,old.transcript); END;
CREATE TRIGGER IF NOT EXISTS voice_update AFTER UPDATE OF transcript ON voice_notes BEGIN
 INSERT INTO voice_idx(voice_idx,rowid,transcript) VALUES('delete',old.record,old.transcript);
 INSERT INTO voice_idx(rowid,transcript) VALUES(new.record,new.transcript); END;
CREATE TRIGGER IF NOT EXISTS replace_media AFTER UPDATE OF kind ON records WHEN old.kind!=new.kind BEGIN
 DELETE FROM voice_notes WHERE record=old.id;
 DELETE FROM file_info WHERE record=old.id;
 DELETE FROM attachments WHERE record=old.id;
 DELETE FROM record_details WHERE record=old.id;
 DELETE FROM poll_ballots WHERE record=old.id;
END;
UPDATE voice_notes SET state='queued',due=0 WHERE state='working';
`

func (b *Batch) queueVoice(r entry, d descriptor, ptt bool) {
	if r.kind != "audio" || b.err != nil {
		return
	}
	id := b.recordID(r)
	if id == 0 {
		return
	}
	hash := hex.EncodeToString(d.Hash)
	if !ptt {
		b.exec("DELETE FROM voice_notes WHERE record=? AND digest!=?", id, hash)
		return
	}
	state := "queued"
	if d.Size > voice.MaxAudio {
		state = "unsupported"
	}
	// An identical message replay may update download keys but must not
	// overwrite a completed transcript or start another paid turn.
	b.exec(`INSERT INTO voice_notes(record,digest,state) VALUES(?,?,?)
 ON CONFLICT(record) DO UPDATE SET digest=excluded.digest,state=excluded.state,attempts=0,due=0,transcript='',model='',updated=0
 WHERE voice_notes.digest!=excluded.digest AND excluded.digest!=''`, id, hash, state)
}

type voiceJob struct {
	id           int64
	chat, digest string
	attempts     int
}
type VoiceReport struct {
	Queued, Done, Unavailable int
	Issue                     string
}

func (a *Index) VoiceReport(ctx context.Context) (v VoiceReport, err error) {
	err = a.DB.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE state IN('queued','working')),count(*) FILTER(WHERE state='done'),
 count(*) FILTER(WHERE state IN ('unavailable','unsupported','empty','unsafe')),
 (SELECT error FROM voice_worker WHERE id=1) FROM voice_notes`).Scan(&v.Queued, &v.Done, &v.Unavailable, &v.Issue)
	return
}

func (a *Bridge) claimVoice(ctx context.Context, now time.Time) (*voiceJob, error) {
	var j voiceJob
	// Single UPDATE with RETURNING protects against concurrent consumers.
	err := a.DB.QueryRowContext(ctx, `UPDATE voice_notes SET state='working',updated=?
 WHERE record=(SELECT v.record FROM voice_notes v JOIN records r ON r.id=v.record JOIN chats c ON c.id=r.chat
 WHERE v.state='queued' AND c.deny=0 AND r.kind='audio' AND v.due<=?
 AND (SELECT retry FROM voice_worker WHERE id=1)<=? ORDER BY r.sent DESC,r.id DESC LIMIT 1)
 RETURNING record,(SELECT chat FROM records WHERE id=voice_notes.record),digest,attempts`, now.Unix(), now.Unix(), now.Unix()).Scan(&j.id, &j.chat, &j.digest, &j.attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}
func (a *Bridge) voiceAllowed(ctx context.Context, j *voiceJob) bool {
	var ok bool
	return a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM voice_notes v JOIN records r ON r.id=v.record
 JOIN chats c ON c.id=r.chat WHERE v.record=? AND r.chat=? AND c.deny=0 AND r.kind='audio'
 AND v.digest=? AND v.state='working')`, j.id, j.chat, j.digest).Scan(&ok) == nil && ok
}
func (a *Bridge) finishVoice(ctx context.Context, j *voiceJob, result voice.Result, ready func() bool) error {
	now := time.Now().Unix()
	return a.Write(ctx, func(b *Batch) {
		if !ready() {
			result = voice.Fail("revoked")
		}
		state := "queued"
		var text, model, issue string
		var delay, hold int64
		attempts := j.attempts
		switch result.State {
		case "done":
			if result.Valid() {
				state = "done"
				model = result.Model
				text = result.Text
			} else {
				state = "empty"
			}
		case "empty", "unsupported", "unsafe":
			state = result.State
		case "revoked":
			delay = 5
		case "busy":
			delay = 10
		case "login", "model", "limit", "worker":
			issue = result.State
			hold = now + int64(max(result.Retry, 300))
			if issue == "login" || issue == "model" {
				hold = now + 3600
			}
		default:
			attempts++
			if attempts >= 5 {
				state = "unavailable"
			} else {
				delay = int64(30 << (attempts - 1))
			}
		}
		// SQL rechecks identity and visibility in the same commit that indexes it.
		b.exec(`UPDATE voice_notes SET state=?,attempts=?,due=?,model=?,transcript=?,updated=?
   WHERE record=? AND digest=? AND state='working' AND EXISTS(SELECT 1 FROM records r JOIN chats c ON c.id=r.chat
   WHERE r.id=? AND r.chat=? AND c.deny=0 AND r.kind='audio')`,
			state, attempts, now+delay, model, text, now, j.id, j.digest, j.id, j.chat)
		if text != "" {
			b.exec("DELETE FROM voice_reasons WHERE record=?", j.id)
		} else if result.State != "revoked" {
			b.exec(`INSERT INTO voice_reasons(record,reason) SELECT record,? FROM voice_notes WHERE record=? AND digest=? AND state=?
    ON CONFLICT(record) DO UPDATE SET reason=excluded.reason`, result.State, j.id, j.digest, state)
		}
		if issue != "" || state == "done" || state == "empty" {
			// A concurrent success must not remove another worker's cooldown.
			b.exec("UPDATE voice_worker SET error=?,retry=? WHERE id=1 AND (retry<=? OR retry<?)", issue, hold, now, hold)
		}
	})
}

// RunVoice processes at most one note. Network calls and inference take place
// outside write transactions. Login and capacity failures back off the whole
// queue. The cancellation watcher also runs while waiting for OpenAI.
func (a *Bridge) RunVoice(ctx context.Context, ready func() bool, worker func(context.Context, voice.Request) voice.Result) (bool, error) {
	if !ready() {
		return false, nil
	}
	j, err := a.claimVoice(ctx, time.Now())
	if err != nil || j == nil {
		return false, err
	}
	result := a.processVoice(ctx, j, ready, worker)
	end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return true, a.finishVoice(end, j, result, ready)
}
func (a *Bridge) processVoice(parent context.Context, j *voiceJob, ready func() bool, worker func(context.Context, voice.Request) voice.Result) voice.Result {
	ctx, cancel := context.WithTimeout(parent, voice.Deadline+30*time.Second)
	defer cancel()
	allowed := func() bool { return ctx.Err() == nil && ready() && a.voiceAllowed(ctx, j) }
	if !allowed() {
		return voice.Fail("revoked")
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !allowed() {
					cancel()
					return
				}
			}
		}
	}()
	var buf []byte
	download, done := context.WithTimeout(ctx, 25*time.Second)
	var f link.File
	var err error
	for {
		f, err = a.readFile(download, link.AttachmentInput{Chat: j.chat, Message: j.id, Mode: "download"}, &buf)
		if !errors.Is(err, mediaBusy) || download.Err() != nil {
			break
		}
		select {
		case <-download.Done():
		case <-time.After(200 * time.Millisecond):
		}
		if download.Err() != nil {
			break
		}
	}
	done()
	if !allowed() {
		return voice.Fail("revoked")
	}
	if errors.Is(err, mediaBusy) {
		return voice.Fail("busy")
	}
	if errors.Is(err, mediaExpired) {
		return voice.Fail("expired")
	}
	if err != nil || f.SHA256 != j.digest || len(buf) != f.Size {
		return voice.Fail("media")
	}
	result := worker(ctx, voice.Request{Audio: buf, MIME: f.MIME})
	if !allowed() {
		return voice.Fail("revoked")
	}
	return result
}
