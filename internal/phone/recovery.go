package phone

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// Local row IDs follow insertion order. An album (or a batch of files) may
// have arrived newest-first with the same second on every item. Use an anchor
// strictly after that second, and cover both ends of a timestamp tie.
func (a *Bridge) recoveryMessage(ctx context.Context, x link.AttachmentInput, t target, count int, first bool) (*e2e.Message, error) {
	to := jid(t.addr)
	if !valid(to) || count < 1 || count > 50 {
		return nil, noAttachment
	}
	var next types.MessageInfo
	var sent string
	err := a.DB.QueryRowContext(ctx, `SELECT mid,sent,mine FROM records WHERE chat=? AND kind!='reaction'
 AND sent>? ORDER BY sent,id LIMIT 1`, x.Chat, t.sent).Scan(&next.ID, &sent, &next.IsFromMe)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, noAttachment
	}
	if first && errors.Is(err, sql.ErrNoRows) {
		// At the head of the chat there is no real "next" ID. Ask for the
		// newest window of *this chat* using the protocol's reverse mode.
		// Older phones can fall back to the exact-message request below.
		var width int
		if a.DB.QueryRowContext(ctx, `SELECT count(*) FROM records WHERE chat=? AND kind!='reaction' AND sent=?`, x.Chat, t.sent).Scan(&width) != nil {
			return nil, noAttachment
		}
		return &e2e.Message{ProtocolMessage: &e2e.ProtocolMessage{
			Type: e2e.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &e2e.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType: e2e.PeerDataOperationRequestType_HISTORY_SYNC_ON_DEMAND.Enum(),
				HistorySyncOnDemandRequest: &e2e.PeerDataOperationRequestMessage_HistorySyncOnDemandRequest{
					ChatJID:          new(to.String()),
					Mode:             e2e.PeerDataOperationRequestMessage_HistorySyncOnDemandRequest_INITIAL_REVERSE_HISTORY.Enum(),
					OnDemandMsgCount: new(int32(min(50, max(width, count)))),
				},
			},
		}}, nil
	}
	if first {
		next.Chat = to
		next.Timestamp, err = time.Parse(time.RFC3339, sent)
		if err != nil {
			return nil, noAttachment
		}
		if count < 50 {
			var width int
			if a.DB.QueryRowContext(ctx, `SELECT count(*)-1 FROM records WHERE chat=? AND kind!='reaction'
 AND sent IN (?,?)`, x.Chat, t.sent, sent).Scan(&width) != nil {
				return nil, noAttachment
			}
			count = min(50, max(width, count))
		}
		return a.Client.BuildHistorySyncRequest(&next, count), nil
	}
	sender := jid(t.sender)
	if t.mine {
		sender = types.EmptyJID
	}
	return a.Client.BuildUnavailableMessageRequest(to, sender, t.mid), nil
}

// Used only from the login user's local controls. A single scoped linked-phone
// request can restore labels for many neighboring messages. Never download
// document bodies during recovery. PTT notes follow the voice sync policy.
type Recovery struct {
	Status  string `json:"status"`
	Missing int    `json:"missing"`
	Total   int    `json:"total"`
}

func (a *Bridge) Recover(ctx context.Context, kind string, probe bool, ready func() bool) (Recovery, error) {
	return a.recover(ctx, kind, probe, ready, a.requestWindow)
}

func (a *Bridge) recover(ctx context.Context, kind string, probe bool, ready func() bool, request func(context.Context, link.AttachmentInput, target, int) error) (Recovery, error) {
	var res Recovery
	var filter string
	switch kind {
	case "documents":
		filter = "r.kind='document'"
	case "audio":
		filter = "r.kind='audio'"
	case "media":
		filter = "r.kind IN ('video','image','sticker')"
	default:
		return res, noAttachment
	}
	if !ready() {
		return res, link.Closed
	}
	from := " FROM records r JOIN chats c ON c.id=r.chat LEFT JOIN file_info f ON f.record=r.id WHERE c.deny=0 AND " + filter
	if e := a.DB.QueryRowContext(ctx, "SELECT count(*),count(*) FILTER(WHERE f.record IS NULL)"+from).Scan(&res.Total, &res.Missing); e != nil {
		return res, e
	}
	res.Status = "complete"
	if res.Missing == 0 {
		return res, nil
	}
	if probe {
		res.Status = "pending"
		return res, nil
	}
	res.Status = "wait"
	if a.media == nil || !a.media.mu.TryLock() {
		return res, nil
	}
	defer a.media.mu.Unlock()
	now := time.Now()
	if now.Sub(a.media.recovery) < 10*time.Second {
		return res, nil
	}
	var in link.AttachmentInput
	e := a.DB.QueryRowContext(ctx, "SELECT r.id,r.chat"+from+` AND f.record IS NULL AND NOT EXISTS
 (SELECT 1 FROM recovery_attempts b WHERE b.record=r.id AND b.attempted>?) ORDER BY r.sent DESC,r.id DESC LIMIT 1`,
		now.Add(-12*time.Hour).Unix()).Scan(&in.Message, &in.Chat)
	if errors.Is(e, sql.ErrNoRows) {
		res.Status = "exhausted"
		return res, nil
	}
	if e != nil {
		return res, e
	}
	t, e := a.lookup(ctx, in)
	if e != nil || !ready() {
		return res, link.Closed
	}
	a.media.recovery = now
	e = request(ctx, in, t, 50)
	if errors.Is(e, unavailable) {
		return res, nil
	}
	if e != nil {
		return res, e
	}
	_, e = a.DB.ExecContext(ctx, `INSERT INTO recovery_attempts(record,attempted) SELECT id,? FROM records WHERE id=?
 ON CONFLICT(record) DO UPDATE SET attempted=excluded.attempted`, now.Unix(), in.Message)
	res.Status = "requested"
	return res, e
}

// RetryVoices is an explicit local operation. Only transient failures are
// eligible. It cannot reset a successful note or a service-wide rate limit.
func (a *Bridge) RetryVoices(ctx context.Context, probe bool, ready func() bool) (Recovery, error) {
	if !ready() {
		return Recovery{}, link.Closed
	}
	const eligible = ` state='unavailable' AND transcript='' AND record IN (
 SELECT v.record FROM voice_reasons v JOIN records r ON r.id=v.record JOIN chats c ON c.id=r.chat
 WHERE c.deny=0 AND r.kind='audio' AND v.reason IN ('expired','media','temporary'))`
	var res Recovery
	if err := a.DB.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(*) FILTER(WHERE "+eligible+") FROM voice_notes").Scan(&res.Total, &res.Missing); err != nil {
		return res, err
	}
	if res.Missing == 0 {
		res.Status = "complete"
		return res, nil
	}
	res.Status = "pending"
	if probe {
		return res, nil
	}
	if !ready() {
		return Recovery{}, link.Closed
	}
	_, err := a.DB.ExecContext(ctx, "UPDATE voice_notes SET state='queued',due=0,attempts=0 WHERE "+eligible)
	res.Status = "queued"
	return res, err
}
