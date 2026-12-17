package archive

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"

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
	SkipReactions bool   `json:"skipReactions"`
}
type message struct {
	Sender  string `json:"sender,omitempty"`
	ReplyTo int64  `json:"replyTo,omitempty"`
	ID      int64  `json:"id"`
	ChatID  string `json:"chatId"`
	At      string `json:"at"`
	FromMe  bool   `json:"fromMe"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
}
type chat struct {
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
		var p struct {
			bounds
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if wire.Strict(args, &p) != nil || !validType(p.Type) || p.normalize(a.Now()) != nil || len(p.Name) > 80 {
			return nil, 0, invalid
		}
		rows, err := a.query(ctx, `
   WITH activity AS (
     SELECT c.id,c.name,c.type,
       (SELECT sent FROM messages WHERE chat=c.id ORDER BY sent DESC,id DESC LIMIT 1) last
     FROM chats c WHERE (?='' OR c.type=?) AND instr(lower(c.name),lower(?))>0
   )
   SELECT * FROM activity WHERE last>=? ORDER BY last DESC,id LIMIT ? OFFSET ?`, p.Type, p.Type, p.Name, p.Since, p.Limit+1, p.Offset)
		if err != nil {
			return nil, 0, failed
		}
		defer rows.Close()
		chats := make([]chat, 0, p.Limit)
		for rows.Next() {
			var c chat
			if rows.Scan(&c.ID, &c.Name, &c.Type, &c.Last) != nil {
				return nil, 0, failed
			}
			chats = append(chats, c)
		}
		if rows.Err() != nil {
			return nil, 0, failed
		}
		return finish(chats, p.bounds)
	case "messages", "search":
		var p messageFilter
		var phrases []string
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
			for _, term := range q.AnyOf {
				if len(term) > 80 || strings.ContainsRune(term, 0) || strings.IndexFunc(term, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
					return nil, 0, invalid
				}
				// FTS5 treats punctuation inside a quoted phrase as separators. Operators
				// are always literal tokens and cannot introduce another FTS expression.
				phrases = append(phrases, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
			}
			p = q.messageFilter
			chatType = q.Type
		}
		if p.normalize(a.Now()) != nil || len(p.ChatID) > 64 {
			return nil, 0, invalid
		}
		query := "SELECT m.* FROM messages m"
		var values []any
		if op == "search" {
			query += " JOIN idx ON idx.rowid=m.id JOIN chats c ON c.id=m.chat WHERE idx MATCH ?"
			values = append(values, strings.Join(phrases, " OR "))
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
		return a.messages(ctx, bounds{Limit: 21}, `
   WITH anchor AS (SELECT * FROM messages WHERE id=?),
   earlier AS (SELECT m.* FROM messages m JOIN anchor a ON m.chat=a.chat
     WHERE (m.sent,m.id)<(a.sent,a.id) ORDER BY m.sent DESC,m.id DESC LIMIT ?),
   later AS (SELECT m.* FROM messages m JOIN anchor a ON m.chat=a.chat
     WHERE (m.sent,m.id)>(a.sent,a.id) ORDER BY m.sent,m.id LIMIT ?)
   SELECT * FROM earlier UNION ALL SELECT * FROM anchor UNION ALL SELECT * FROM later ORDER BY sent,id`,
			p.ID, p.Before, p.After)
	}
	return nil, 0, invalid
}

func (a *Archive) messages(ctx context.Context, b bounds, query string, params ...any) (json.RawMessage, int, error) {
	rows, err := a.query(ctx, query, params...)
	if err != nil {
		return nil, 0, failed
	}
	defer rows.Close()
	messages := make([]message, 0, b.Limit)
	for rows.Next() {
		var m message
		targets := []any{&m.ID, &m.ChatID, &m.At, &m.FromMe, &m.Kind, &m.Text}
		if a.tx != nil {
			targets = append(targets, &m.Sender, &m.ReplyTo)
		}
		if rows.Scan(targets...) != nil {
			return nil, 0, failed
		}
		messages = append(messages, m)
	}
	if rows.Err() != nil {
		return nil, 0, failed
	}
	return finish(messages, b)
}
