package archive

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"example.local/whatsapp-mcp/internal/wire"
)

type bounds struct {
	Since  string `json:"since"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}
type messageFilter struct {
	bounds
	ChatID        string `json:"chatId"`
	FromMe        *bool  `json:"fromMe"`
	Kind          string `json:"kind"`
	SkipReactions bool   `json:"skipReactions"`
}
type message struct {
	Transcript string          `json:"transcript,omitempty"`
	VoiceState string          `json:"transcriptStatus,omitempty"`
	Truncated  bool            `json:"transcriptTruncated,omitempty"`
	Filename   string          `json:"filename,omitempty"`
	Title      string          `json:"title,omitempty"`
	MIME       string          `json:"mimeType,omitempty"`
	Size       int64           `json:"sizeBytes,omitempty"`
	Receipt    string          `json:"receipt,omitempty"`
	Extra      json.RawMessage `json:"details,omitempty"`
	Match      int64           `json:"matchMessageId,omitempty"`
	Sender     string          `json:"sender,omitempty"`
	ReplyTo    int64           `json:"replyTo,omitempty"`
	ID         int64           `json:"id"`
	ChatID     string          `json:"chatId"`
	At         string          `json:"at"`
	FromMe     bool            `json:"fromMe"`
	Kind       string          `json:"kind"`
	Text       string          `json:"text"`
}
type chat struct {
	*chatFlags
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	Last string `json:"lastAt"`
}
type page[T any] struct {
	Items []T  `json:"items"`
	Next  *int `json:"nextOffset,omitempty"`
}

var invalid = errors.New("invalid parameters for read-only method")
var failed = errors.New("archive query failed")

func (b *bounds) normalize(asOf string) error {
	if b.Limit == 0 {
		b.Limit = 20
	}
	if b.Limit < 1 || b.Limit > 50 || b.Offset < 0 || b.Offset > 10000 {
		return invalid
	}
	if b.Since == "" {
		return nil
	}
	var t time.Time
	if strings.HasSuffix(b.Since, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(b.Since, "d"))
		if err != nil || n < 1 || n > 3660 {
			return invalid
		}
		t, _ = time.Parse(time.RFC3339, asOf)
		t = t.AddDate(0, 0, -n)
	} else {
		var err error
		t, err = time.Parse(time.RFC3339, b.Since)
		if err != nil {
			return invalid
		}
	}
	b.Since = t.UTC().Format(time.RFC3339)
	return nil
}

func finish[T any](items []T, b bounds) (json.RawMessage, int, error) {
	p := page[T]{Items: items}
	if len(items) > b.Limit {
		offset := b.Offset + b.Limit
		p.Next = &offset
		p.Items = items[:b.Limit]
	}
	data, err := json.Marshal(p)
	return data, len(p.Items), err
}

func validType(s string) bool { return s == "" || s == "direct" || s == "group" }

func (a *Archive) Query(ctx context.Context, op string, args []byte) (json.RawMessage, int, error) {
	switch op {
	case "transcript":
		return a.transcript(ctx, args)
	case "group":
		return a.group(ctx, args)
	case "receipts", "poll":
		return a.interaction(ctx, op, args)
	case "contacts":
		// Only surface numbers already present on this linked device. No remote
		// directory lookup, and no LID is ever represented as a phone number.
		var p struct {
			Name   string `json:"name"`
			Limit  int    `json:"limit"`
			Offset int    `json:"offset"`
		}
		if a.tx == nil || wire.Strict(args, &p) != nil || len(p.Name) > 80 {
			return nil, 0, invalid
		}
		b := bounds{Limit: p.Limit, Offset: p.Offset}
		if b.normalize(a.Now()) != nil {
			return nil, 0, invalid
		}
		rows, err := a.query(ctx, `
   WITH phones AS (
    SELECT addr FROM names WHERE addr LIKE '%@s.whatsapp.net'
    UNION SELECT addr FROM aliases WHERE addr LIKE '%@s.whatsapp.net'
   ), contacts AS (
    SELECT COALESCE(c.id,'') AS id,
      '+'||substr(p.addr,1,instr(p.addr,'@')-1) AS phone,
      COALESCE(n.value,c.name,'') AS label
    FROM phones p LEFT JOIN names n ON n.addr=p.addr
    LEFT JOIN aliases a ON a.addr=p.addr LEFT JOIN chats c ON c.id=a.chat
    WHERE COALESCE(c.deny,0)=0
   )
   SELECT id,phone,CASE WHEN label GLOB 'Contact ??????' OR label='' THEN phone ELSE label END AS display
    FROM contacts WHERE instr(lower(label),lower(?))>0 OR instr(phone,?)>0
    ORDER BY display COLLATE NOCASE,phone LIMIT ? OFFSET ?`, p.Name, p.Name, b.Limit+1, b.Offset)
		if err != nil {
			return nil, 0, failed
		}
		defer rows.Close()
		type person struct {
			ChatID string `json:"chatId,omitempty"`
			Phone  string `json:"phone"`
			Name   string `json:"name"`
		}
		list := make([]person, 0, b.Limit)
		for rows.Next() {
			var v person
			if rows.Scan(&v.ChatID, &v.Phone, &v.Name) != nil {
				return nil, 0, failed
			}
			list = append(list, v)
		}
		if rows.Err() != nil {
			return nil, 0, failed
		}
		return finish(list, b)
	case "chats":
		return a.chats(ctx, args)
	case "attachments":
		return a.attachments(ctx, args)
	case "messages", "search":
		var p messageFilter
		var phrase string
		var chatType string
		if op == "messages" {
			if wire.Strict(args, &p) != nil || p.ChatID == "" {
				return nil, 0, invalid
			}
		} else {
			var q struct {
				messageFilter
				AnyOf []string `json:"anyOf"`
				Type  string   `json:"type"`
			}
			if wire.Strict(args, &q) != nil || len(q.AnyOf) < 1 || len(q.AnyOf) > 8 || !validType(q.Type) {
				return nil, 0, invalid
			}
			var err error
			phrase, err = conditions(q.AnyOf)
			if err != nil {
				return nil, 0, err
			}
			p = q.messageFilter
			chatType = q.Type
		}
		if p.normalize(a.Now()) != nil || len(p.ChatID) > 64 || len(p.Kind) > 24 {
			return nil, 0, invalid
		}
		table := "messages"
		if a.tx != nil {
			table = "rich_messages"
		}
		query := "SELECT m.* FROM " + table + " m"
		var values []any
		if op == "search" {
			query += " JOIN chats c ON c.id=m.chat WHERE m.id IN (SELECT rowid FROM idx WHERE idx MATCH ?"
			values = append(values, phrase)
			if a.tx != nil {
				query += " UNION SELECT rowid FROM file_idx WHERE file_idx MATCH ? UNION SELECT rowid FROM voice_idx WHERE voice_idx MATCH ?"
				values = append(values, phrase, phrase)
			}
			query += ")"
			if chatType != "" {
				query += " AND c.type=?"
				values = append(values, chatType)
			}
		} else {
			query += " WHERE 1=1"
		}
		if p.ChatID != "" {
			query += " AND m.chat=?"
			values = append(values, p.ChatID)
		}
		if p.FromMe != nil {
			query += " AND m.mine=?"
			values = append(values, *p.FromMe)
		}
		if p.Kind != "" {
			query += " AND m.kind=?"
			values = append(values, p.Kind)
		}
		if p.SkipReactions {
			query += " AND m.kind!='reaction'"
		}
		query += " AND m.sent>=? ORDER BY m.sent DESC,m.id DESC LIMIT ? OFFSET ?"
		values = append(values, p.Since, p.Limit+1, p.Offset)
		return a.messages(ctx, p.bounds, query, values...)
	case "context":
		var p struct {
			ID     int64 `json:"id"`
			Before int   `json:"before"`
			After  int   `json:"after"`
		}
		if wire.Strict(args, &p) != nil || p.ID < 1 || p.Before < 0 || p.Before > 10 || p.After < 0 || p.After > 10 {
			return nil, 0, invalid
		}
		q := `
   WITH anchor AS (SELECT * FROM messages WHERE id=?),
   earlier AS (SELECT m.* FROM messages m JOIN anchor a ON m.chat=a.chat
     WHERE (m.sent,m.id)<(a.sent,a.id) ORDER BY m.sent DESC,m.id DESC LIMIT ?),
   later AS (SELECT m.* FROM messages m JOIN anchor a ON m.chat=a.chat
     WHERE (m.sent,m.id)>(a.sent,a.id) ORDER BY m.sent,m.id LIMIT ?)
   SELECT * FROM earlier UNION ALL SELECT * FROM anchor UNION ALL SELECT * FROM later ORDER BY sent,id`
		if a.tx != nil {
			q = strings.ReplaceAll(q, "FROM messages", "FROM rich_messages")
		}
		return a.messages(ctx, bounds{Limit: 21}, q, p.ID, p.Before, p.After)
	}
	return nil, 0, invalid
}

func (a *Archive) messages(ctx context.Context, b bounds, query string, params ...any) (json.RawMessage, int, error) {
	return a.scanMessages(ctx, b, false, query, params...)
}
func (a *Archive) scanMessages(ctx context.Context, b bounds, matched bool, query string, params ...any) (json.RawMessage, int, error) {
	rows, err := a.query(ctx, query, params...)
	if err != nil {
		return nil, 0, failed
	}
	defer rows.Close()
	messages := make([]message, 0, b.Limit)
	for rows.Next() {
		var m message
		var status int
		var extra string
		targets := []any{&m.ID, &m.ChatID, &m.At, &m.FromMe, &m.Kind, &m.Text}
		if a.tx != nil {
			targets = append(targets, &m.Sender, &m.ReplyTo, &m.Filename, &m.Title, &m.MIME, &m.Size, &status, &extra, &m.VoiceState, &m.Transcript, &m.Truncated)
			if matched {
				targets = append(targets, &m.Match)
			}
		}
		if rows.Scan(targets...) != nil {
			return nil, 0, failed
		}
		if extra != "" {
			m.Extra = json.RawMessage(extra)
		}
		if status >= 2 && status <= 5 {
			m.Receipt = []string{"", "", "sent", "delivered", "read", "played"}[status]
		}
		messages = append(messages, m)
	}
	if rows.Err() != nil {
		return nil, 0, failed
	}
	return finish(messages, b)
}
