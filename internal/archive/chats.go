package archive

import (
	"context"
	"encoding/json"
	"example.local/whatsapp-mcp/internal/wire"
)

type chatFlags struct {
	Unread      bool `json:"unread"`
	UnreadCount int  `json:"unreadCount"`
	UnreadKnown bool `json:"unreadKnown"`
	Marked      bool `json:"markedUnread"`
	Pinned      bool `json:"pinned"`
	Archived    bool `json:"archived"`
	Muted       bool `json:"muted"`
}

func (a *Archive) chats(ctx context.Context, args []byte) (json.RawMessage, int, error) {
	var p struct {
		bounds
		Type     string `json:"type"`
		Name     string `json:"name"`
		Pinned   *bool  `json:"pinned"`
		Archived *bool  `json:"archived"`
		Muted    *bool  `json:"muted"`
		Unread   *bool  `json:"unread"`
	}
	if wire.Strict(args, &p) != nil || !validType(p.Type) || p.normalize(a.Now()) != nil || len(p.Name) > 80 {
		return nil, 0, invalid
	}
	var inputs []any
	query := `WITH activity AS (SELECT c.id,c.name,c.type,
 (SELECT sent FROM messages WHERE chat=c.id ORDER BY sent DESC,id DESC LIMIT 1) last
 FROM chats c WHERE (?='' OR c.type=?) AND instr(lower(c.name),lower(?))>0)
 SELECT * FROM activity WHERE last>=?`
	if a.tx != nil {
		query = `WITH activity AS (SELECT c.id,c.name,c.type, COALESCE(
   (SELECT sent FROM records WHERE chat=c.id ORDER BY sent DESC,id DESC LIMIT 1),'') last,
   (SELECT count(*) FROM unread_messages u WHERE u.chat=c.id) unread_count,
   coalesce(s.unread_known,0) unread_known, coalesce(s.marked,0) marked,
   coalesce(s.pinned,0) pinned, coalesce(s.archived,0) archived,
   (coalesce(s.muted_until,0)>?) muted
   FROM chats c LEFT JOIN chat_state s ON c.id=s.chat
   WHERE c.deny=0 AND (?='' OR c.type=?) AND instr(lower(c.name),lower(?))>0)
   SELECT * FROM activity WHERE last>=? AND (last!='' OR EXISTS(SELECT 1 FROM group_info g WHERE g.chat=activity.id))`
		inputs = append(inputs, a.clock.Unix())
	}
	inputs = append(inputs, p.Type, p.Type, p.Name, p.Since)
	for _, f := range []struct {
		value *bool
		field string
	}{{p.Pinned, "pinned"}, {p.Archived, "archived"}, {p.Muted, "muted"}, {p.Unread, "(marked OR unread_count>0)"}} {
		if f.value != nil {
			if a.tx == nil {
				return nil, 0, invalid
			}
			query += " AND " + f.field + "=?"
			inputs = append(inputs, *f.value)
		}
	}
	query += " ORDER BY last DESC,id LIMIT ? OFFSET ?"
	rows, err := a.query(ctx, query, append(inputs, p.Limit+1, p.Offset)...)
	if err != nil {
		return nil, 0, failed
	}
	defer rows.Close()
	items := make([]chat, 0, p.Limit)
	for rows.Next() {
		var c chat
		fields := []any{&c.ID, &c.Name, &c.Type, &c.Last}
		if a.tx != nil {
			c.chatFlags = &chatFlags{}
			fields = append(fields, &c.UnreadCount, &c.UnreadKnown, &c.Marked, &c.Pinned, &c.Archived, &c.Muted)
		}
		if rows.Scan(fields...) != nil {
			return nil, 0, failed
		}
		if c.chatFlags != nil {
			c.Unread = c.Marked || c.UnreadCount > 0
		}
		items = append(items, c)
	}
	if rows.Err() != nil {
		return nil, 0, failed
	}
	return finish(items, p.bounds)
}
