package phone

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	e2e "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func validPoint(lat, lon float64) bool {
	return !math.IsNaN(lat) && !math.IsNaN(lon) && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

func parseCard(c *e2e.ContactMessage) link.ContactCard {
	// Project the name and telephone fields only. Never fetch URI properties,
	// save contact photos, or interpret calendar/other embedded data.
	card := link.ContactCard{Name: cleanLabel(c.GetDisplayName()), Phones: []string{}}
	raw := c.GetVcard()
	if len(raw) > 256<<10 {
		return card
	}
	raw = strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(raw)
	for line := range strings.SplitSeq(raw, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		key, _, _ = strings.Cut(strings.ToUpper(key), ";")
		key = key[strings.LastIndexByte(key, '.')+1:]
		switch key {
		case "FN":
			if card.Name == "" {
				card.Name = cleanLabel(val)
			}
		case "TEL":
			if len(card.Phones) >= 8 {
				continue
			}
			val = strings.TrimSpace(strings.TrimPrefix(val, "tel:"))
			if len(val) > 64 || len(val) < 3 {
				continue
			}
			val = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", "\u00a0", "").Replace(val)
			if strings.Trim(strings.TrimPrefix(val, "+"), "0123456789") != "" || len(val) < 3 || len(val) > 24 || slices.Contains(card.Phones, val) {
				continue
			}
			card.Phones = append(card.Phones, val)
		}
	}
	return card
}

func pollBody(m *e2e.Message) *e2e.PollCreationMessage {
	for _, v := range []*e2e.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6(), m.GetPollCreationMessageV4().GetMessage().GetPollCreationMessage()} {
		if v != nil {
			return v
		}
	}
	return nil
}

func richRecord(r *entry, details *link.Details, m *e2e.Message) (*e2e.ContextInfo, bool) {
	if loc := m.GetLocationMessage(); loc != nil {
		lat, lon := loc.GetDegreesLatitude(), loc.GetDegreesLongitude()
		if loc.GetIsLive() || loc.DegreesLatitude == nil || loc.DegreesLongitude == nil || !validPoint(lat, lon) {
			return nil, false
		}
		details.Location = &link.Location{Latitude: lat, Longitude: lon, Name: cleanLabel(loc.GetName()), Address: trim(loc.GetAddress(), 512)}
		r.kind = "location"
		r.text = strings.TrimSpace(details.Location.Name + " " + details.Location.Address)
		return loc.GetContextInfo(), true
	}
	if p := pollBody(m); p != nil {
		if len(p.GetOptions()) < 2 || len(p.GetOptions()) > 64 || len(p.GetName()) > 4096 {
			return nil, false
		}
		info := &link.Poll{Max: int(p.GetSelectableOptionsCount()), Anonymous: p.GetHideParticipantName()}
		for _, o := range p.GetOptions() {
			name := o.GetOptionName()
			if name == "" || len(name) > 512 || slices.Contains(info.Options, name) {
				return nil, false
			}
			info.Options = append(info.Options, name)
		}
		if info.Max == 0 || info.Max > len(info.Options) {
			info.Max = len(info.Options)
		}
		r.kind = "poll"
		r.text = p.GetName()
		details.Poll = info
		return p.GetContextInfo(), true
	}
	var cards []*e2e.ContactMessage
	var ci *e2e.ContextInfo
	if c := m.GetContactMessage(); c != nil {
		cards = []*e2e.ContactMessage{c}
		ci = c.GetContextInfo()
	} else if c := m.GetContactsArrayMessage(); c != nil {
		cards = c.GetContacts()
		ci = c.GetContextInfo()
	}
	if len(cards) == 0 || len(cards) > 32 {
		return nil, false
	}
	r.kind = "contact"
	var names []string
	for _, c := range cards {
		if c == nil || c.GetContextInfo().GetExpiration() != 0 || c.GetContextInfo().GetAfterReadDuration() != 0 {
			return nil, false
		}
		card := parseCard(c)
		details.Contacts = append(details.Contacts, card)
		names = append(names, card.Name)
	}
	r.text = strings.TrimSpace(strings.Join(names, ", "))
	return ci, true
}

func (b *Batch) detail(r entry, details link.Details, e *events.Message) {
	id := b.recordID(r)
	if id == 0 {
		return
	}
	raw, err := json.Marshal(details)
	if err != nil || len(raw) > 32768 {
		return
	}
	b.exec(`INSERT INTO record_details(record,info) VALUES(?,?) ON CONFLICT(record) DO UPDATE SET info=excluded.info`, id, string(raw))
	if details.Poll == nil {
		return
	}
	for _, u := range e.SourceWebMsg.GetPollUpdates() {
		if u.GetVote() == nil {
			continue
		}
		k := u.GetPollUpdateMessageKey()
		voter := jid(k.GetParticipant())
		if !valid(voter) && !e.Info.IsGroup && e.Info.Chat.Server != types.GroupServer {
			voter = e.Info.Chat
		}
		b.ballot(id, details.Poll, voter, k.GetFromMe(), u.GetVote().GetSelectedOptions(), max(u.GetSenderTimestampMS(), u.GetServerTimestampMS()))
	}
}
func (b *Batch) ballot(id int64, info *link.Poll, who types.JID, mine bool, hashes [][]byte, updated int64) {
	if id == 0 || info == nil || updated <= 0 || updated > time.Now().Add(24*time.Hour).UnixMilli() || len(hashes) > info.Max {
		return
	}
	voter := who.ToNonAD().String()
	if mine {
		voter = "self"
	} else if !valid(who) || who.Server == types.GroupServer {
		return
	}
	if info.Anonymous && !mine {
		voter = "anonymous:" + digest(b.owner+"/"+voter)
	}
	picks := make([]int, 0, len(hashes))
	for _, h := range hashes {
		number := 0
		for i, v := range info.Options {
			sum := sha256.Sum256([]byte(v))
			if slices.Equal(h, sum[:]) {
				number = i + 1
				break
			}
		}
		if number == 0 || slices.Contains(picks, number) {
			return
		}
		picks = append(picks, number)
	}
	raw, _ := json.Marshal(picks)
	// An empty ballot is a retraction. Keep its timestamp to prevent old
	// history from reviving a previous vote.
	b.exec(`INSERT INTO poll_ballots(record,voter,hash_list,updated) VALUES(?,?,?,?)
 ON CONFLICT(record,voter) DO UPDATE SET hash_list=excluded.hash_list,updated=excluded.updated
 WHERE excluded.updated>poll_ballots.updated`, id, voter, string(raw), updated)
}

func (b *Batch) vote(chat, mid string, voter types.JID, mine bool, hashes [][]byte, updated int64) {
	var id int64
	var raw string
	err := b.tx.QueryRow(`SELECT r.id,d.info FROM records r JOIN record_details d ON d.record=r.id
 JOIN chats c ON c.id=r.chat AND c.deny=0 WHERE chat=? AND mid=? AND kind='poll'`, chat, mid).Scan(&id, &raw)
	if err != nil {
		if err != sql.ErrNoRows {
			b.err = err
		}
		return
	}
	var det link.Details
	if json.Unmarshal([]byte(raw), &det) == nil {
		b.ballot(id, det.Poll, voter, mine, hashes, updated)
	}
}

func (a *Bridge) receivedVote(ctx context.Context, b *Batch, chat string, e *events.Message) {
	p := e.Message.GetPollUpdateMessage()
	if p == nil || e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension ||
		e.SourceWebMsg.GetEphemeralDuration() != 0 || e.SourceWebMsg.GetEphemeralExpirationTimestamp() != 0 ||
		e.Message.GetMessageContextInfo().GetLimitSharing().GetSharingLimited() ||
		e.Message.GetMessageContextInfo().GetLimitSharingV2().GetSharingLimited() || a.Client.Store.MsgSecrets == nil {
		return
	}
	if key := p.GetPollCreationMessageKey(); key == nil || key.GetID() == "" {
		return
	}
	vote, err := a.Client.DecryptPollVote(ctx, e)
	if err != nil || vote == nil {
		return
	}
	stamp := p.GetSenderTimestampMS()
	if stamp == 0 {
		stamp = e.Info.Timestamp.UnixMilli()
	}
	b.vote(chat, p.GetPollCreationMessageKey().GetID(), e.Info.Sender, e.Info.IsFromMe, vote.GetSelectedOptions(), stamp)
}
