package archive

import (
	"context"
	"encoding/json"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/wire"
)

type groupMember struct {
	ID    string `json:"memberId"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	Me    bool   `json:"isMe"`
	Chat  string `json:"chatId,omitempty"`
	Phone string `json:"phone,omitempty"`
}
type groupResponse struct {
	page[groupMember]
	Name        string `json:"name"`
	Description string `json:"description"`
	MemberCount int    `json:"memberCount"`
	AdminsEdit  bool   `json:"onlyAdminsEdit"`
	AdminsSend  bool   `json:"onlyAdminsSend"`
	AdminsAdd   bool   `json:"onlyAdminsAdd"`
	Approval    bool   `json:"joinApproval"`
	Updated     string `json:"updatedAt"`
}

func timeLabel(t int64) string {
	if t <= 0 {
		return ""
	}
	return time.Unix(t, 0).UTC().Format(time.RFC3339)
}
func (a *Archive) group(ctx context.Context, args []byte) (json.RawMessage, int, error) {
	var p struct {
		Chat   string `json:"chatId"`
		Admins bool   `json:"adminsOnly"`
		Name   string `json:"name"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if a.tx == nil || wire.Strict(args, &p) != nil || p.Chat == "" || len(p.Chat) > 64 || len(p.Name) > 100 {
		return nil, 0, invalid
	}
	b := bounds{Limit: p.Limit, Offset: p.Offset}
	if b.normalize(a.Now()) != nil {
		return nil, 0, invalid
	}
	var out groupResponse
	var updated int64
	if err := a.tx.QueryRowContext(ctx, `SELECT c.name,g.description,g.restricted,g.announcements,g.admin_add,g.approval,g.refreshed,
  (SELECT count(*) FROM group_members m WHERE m.chat=g.chat)
  FROM group_info g JOIN chats c ON c.id=g.chat AND c.deny=0 AND c.type='group' WHERE g.chat=?`, p.Chat).
		Scan(&out.Name, &out.Description, &out.AdminsEdit, &out.AdminsSend, &out.AdminsAdd, &out.Approval, &updated, &out.MemberCount); err != nil {
		return nil, 0, invalid
	}
	out.Updated = timeLabel(updated)
	rows, err := a.query(ctx, `WITH members AS (SELECT m.member,
 CASE WHEN m.self THEN 'Me' ELSE coalesce(n.value,n2.value,n3.value,nullif(m.label,''),'Group member') END label,
 m.role,m.self,coalesce((SELECT a.chat FROM aliases a JOIN chats c ON c.id=a.chat AND c.deny=0 WHERE a.addr IN (m.address,m.phone,m.lid) LIMIT 1),'') chat_id,
 CASE WHEN m.phone LIKE '%@s.whatsapp.net' THEN '+'||substr(m.phone,1,instr(m.phone,'@')-1) ELSE '' END number
 FROM group_members m LEFT JOIN names n ON n.addr=m.phone LEFT JOIN names n2 ON n2.addr=m.lid LEFT JOIN names n3 ON n3.addr=m.address
 WHERE m.chat=? AND (NOT ? OR m.role IN ('owner','admin')))
 SELECT * FROM members WHERE instr(lower(label),lower(?))>0 OR instr(number,?)>0
 ORDER BY (role='owner') DESC,(role='admin') DESC,label COLLATE NOCASE,member LIMIT ? OFFSET ?`,
		p.Chat, p.Admins, p.Name, p.Name, b.Limit+1, b.Offset)
	if err != nil {
		return nil, 0, failed
	}
	defer rows.Close()
	out.Items = []groupMember{}
	for rows.Next() {
		var m groupMember
		if rows.Scan(&m.ID, &m.Name, &m.Role, &m.Me, &m.Chat, &m.Phone) != nil {
			return nil, 0, failed
		}
		if len(out.Items) == b.Limit {
			out.Next = new(b.Offset + b.Limit)
			break
		}
		out.Items = append(out.Items, m)
	}
	if rows.Err() != nil {
		return nil, 0, failed
	}
	result, err := json.Marshal(out)
	return result, len(out.Items), err
}

type recordRef struct {
	Chat   string `json:"chatId"`
	ID     int64  `json:"messageId"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}
type receiptInfo struct {
	Member    string `json:"memberId,omitempty"`
	Name      string `json:"name"`
	Delivered string `json:"deliveredAt,omitempty"`
	Read      string `json:"readAt,omitempty"`
	Played    string `json:"playedAt,omitempty"`
}
type ballot struct {
	Name    string `json:"name,omitempty"`
	Member  string `json:"memberId,omitempty"`
	Me      bool   `json:"fromMe"`
	Picks   []int  `json:"selections"`
	Updated string `json:"updatedAt"`
}
type pollResponse struct {
	page[ballot]
	link.Poll
	Question string `json:"question"`
	Counts   []int  `json:"votesPerOption"`
	Voters   int    `json:"voters"`
}

func (a *Archive) interaction(ctx context.Context, op string, args []byte) (json.RawMessage, int, error) {
	var p recordRef
	if a.tx == nil || wire.Strict(args, &p) != nil || p.Chat == "" || len(p.Chat) > 64 || p.ID < 1 {
		return nil, 0, invalid
	}
	b := bounds{Limit: p.Limit, Offset: p.Offset}
	if b.normalize(a.Now()) != nil {
		return nil, 0, invalid
	}
	if op == "receipts" {
		rows, err := a.query(ctx, `SELECT coalesce(g.member,''),coalesce(n.value,nullif(g.label,''),CASE WHEN c.type='direct' THEN c.name ELSE 'Group member' END),
  t.delivered,t.read_at,t.played FROM receipts t JOIN records r ON r.id=t.record AND r.mine=1
  JOIN chats c ON c.id=r.chat AND c.deny=0 LEFT JOIN names n ON n.addr=t.participant
  LEFT JOIN group_members g ON g.chat=r.chat AND t.participant IN(g.address,g.lid,g.phone)
  WHERE r.chat=? AND r.id=? ORDER BY max(t.delivered,t.read_at,t.played) DESC,t.participant LIMIT ? OFFSET ?`, p.Chat, p.ID, b.Limit+1, b.Offset)
		if err != nil {
			return nil, 0, failed
		}
		defer rows.Close()
		list := []receiptInfo{}
		for rows.Next() {
			var item receiptInfo
			var d, r, v int64
			if rows.Scan(&item.Member, &item.Name, &d, &r, &v) != nil {
				return nil, 0, failed
			}
			item.Delivered = timeLabel(d)
			item.Read = timeLabel(r)
			item.Played = timeLabel(v)
			list = append(list, item)
		}
		if rows.Err() != nil {
			return nil, 0, failed
		}
		return finish(list, b)
	}
	var out pollResponse
	var raw string
	var det link.Details
	err := a.tx.QueryRowContext(ctx, `SELECT m.body,d.info FROM messages m JOIN record_details d ON d.record=m.id
 WHERE m.chat=? AND m.id=? AND m.kind='poll'`, p.Chat, p.ID).Scan(&out.Question, &raw)
	if err != nil || json.Unmarshal([]byte(raw), &det) != nil || det.Poll == nil {
		return nil, 0, invalid
	}
	out.Poll = *det.Poll
	out.Counts = make([]int, len(out.Options))
	out.Items = []ballot{}
	rows, err := a.query(ctx, `SELECT x.value,count(*) FROM poll_ballots p,json_each(p.hash_list) x WHERE p.record=? GROUP BY x.value`, p.ID)
	if err != nil {
		return nil, 0, failed
	}
	for rows.Next() {
		var num, n int
		if rows.Scan(&num, &n) != nil || num <= 0 || num > len(out.Counts) {
			rows.Close()
			return nil, 0, failed
		}
		out.Counts[num-1] = n
	}
	if rows.Close() != nil || rows.Err() != nil {
		return nil, 0, failed
	}
	if a.tx.QueryRowContext(ctx, `SELECT count(*) FROM poll_ballots WHERE record=? AND hash_list!='[]'`, p.ID).Scan(&out.Voters) != nil {
		return nil, 0, failed
	}
	rows, err = a.query(ctx, `SELECT (v.voter='self'),coalesce(g.member,''),coalesce(n.value,nullif(g.label,''),CASE WHEN c.type='direct' THEN c.name ELSE 'Group member' END),v.hash_list,v.updated
  FROM poll_ballots v JOIN chats c ON c.id=? AND c.deny=0
  LEFT JOIN group_members g ON g.chat=c.id AND v.voter IN(g.address,g.phone,g.lid)
  LEFT JOIN names n ON n.addr=v.voter WHERE v.record=? AND v.hash_list!='[]' AND (NOT ? OR v.voter='self')
  ORDER BY v.updated DESC,v.voter LIMIT ? OFFSET ?`, p.Chat, p.ID, out.Anonymous, b.Limit+1, b.Offset)
	if err != nil {
		return nil, 0, failed
	}
	defer rows.Close()
	for rows.Next() {
		var v ballot
		var t int64
		if rows.Scan(&v.Me, &v.Member, &v.Name, &raw, &t) != nil || json.Unmarshal([]byte(raw), &v.Picks) != nil {
			return nil, 0, failed
		}
		if len(out.Items) == b.Limit {
			out.Next = new(b.Offset + b.Limit)
			break
		}
		if v.Me {
			v.Name = "Me"
		}
		v.Updated = time.UnixMilli(t).UTC().Format(time.RFC3339)
		out.Items = append(out.Items, v)
	}
	if rows.Err() != nil {
		return nil, 0, failed
	}
	data, err := json.Marshal(out)
	return data, len(out.Items), err
}
