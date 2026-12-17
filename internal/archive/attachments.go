package archive

import (
	"context"
	"encoding/json"
	"strings"
	"unicode"

	"example.local/whatsapp-mcp/internal/wire"
)

func conditions(terms []string) (string, error) {
	if len(terms) < 1 || len(terms) > 8 {
		return "", invalid
	}
	var phrases []string
	for _, term := range terms {
		if len(term) > 80 || strings.ContainsRune(term, 0) || strings.IndexFunc(term, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
			return "", invalid
		}
		// Only literal phrases, never operators or arbitrary MATCH queries.
		phrases = append(phrases, "\""+strings.ReplaceAll(term, "\"", "\"\"")+"\"")
	}
	return strings.Join(phrases, " OR "), nil
}

func mediaKind(k string) bool {
	switch k {
	case "document", "image", "audio", "video", "sticker":
		return true
	}
	return false
}

// A hit is an indexed label, caption, text or transcript in a bounded window.
// Re-evaluate the links in the pinned snapshot to reflect edits, revocations,
// out-of-order history sync, and deletes. Never duplicate neighboring text.
const attachmentHits = `WITH hits AS MATERIALIZED (
 SELECT rowid AS id FROM idx WHERE idx MATCH ?
 UNION SELECT rowid AS id FROM file_idx WHERE file_idx MATCH ?
 UNION SELECT rowid AS id FROM voice_idx WHERE voice_idx MATCH ?
), matches AS MATERIALIZED (
 SELECT m.id AS target,CASE WHEN m.id IN (SELECT id FROM hits) THEN m.id ELSE COALESCE(
   (SELECT id FROM (SELECT n.id FROM records n
     WHERE n.chat=m.chat AND n.kind!='reaction' AND (n.sent,n.id)<(m.sent,m.id)
       AND n.sent>=strftime('%Y-%m-%dT%H:%M:%SZ',m.sent,'-1 day')
     ORDER BY n.sent DESC,n.id DESC LIMIT 3) AS earlier WHERE id IN (SELECT id FROM hits) LIMIT 1),
   (SELECT id FROM (SELECT n.id FROM records n
     WHERE n.chat=m.chat AND n.kind!='reaction' AND (n.sent,n.id)>(m.sent,m.id)
       AND n.sent<=strftime('%Y-%m-%dT%H:%M:%SZ',m.sent,'+1 day')
     ORDER BY n.sent,n.id LIMIT 3) AS later WHERE id IN (SELECT id FROM hits) LIMIT 1)
 ) END AS matched FROM records m JOIN chats c ON c.id=m.chat AND c.deny=0
 WHERE m.kind IN ('document','image','audio','video','sticker')
 AND m.sent>=? AND (?='' OR m.chat=?)
) `

func (a *Archive) attachments(ctx context.Context, args []byte) (json.RawMessage, int, error) {
	var p struct {
		bounds
		Chat      string `json:"chatId"`
		Kind      string `json:"kind"`
		Filename  string `json:"filename"`
		Extension string `json:"extension"`
		Sender    string `json:"sender"`
		FromMe    *bool  `json:"fromMe"`
		Until     string `json:"until"`
		Query     string `json:"query"`
	}
	if a.tx == nil || wire.Strict(args, &p) != nil || p.normalize(a.Now()) != nil || len(p.Chat) > 64 || len(p.Filename) > 200 || len(p.Extension) > 24 || len(p.Sender) > 100 ||
		(p.Kind != "" && !mediaKind(p.Kind)) || strings.ContainsRune(p.Filename+p.Extension+p.Sender, 0) {
		return nil, 0, invalid
	}
	var argsSQL []any
	query := "SELECT m.*,0 FROM rich_messages m"
	if p.Query != "" {
		term, err := conditions([]string{p.Query})
		if err != nil {
			return nil, 0, invalid
		}
		query = attachmentHits + "SELECT m.*,matches.matched FROM rich_messages m JOIN matches ON matches.target=m.id AND matches.matched IS NOT NULL"
		argsSQL = append(argsSQL, term, term, term, p.Since, p.Chat, p.Chat)
	}
	query += " LEFT JOIN file_info f ON m.id=f.record WHERE m.kind IN ('document','image','audio','video','sticker') AND m.sent>=?"
	argsSQL = append(argsSQL, p.Since)
	if p.Chat != "" {
		query += " AND m.chat=?"
		argsSQL = append(argsSQL, p.Chat)
	}
	if p.Kind != "" {
		query += " AND m.kind=?"
		argsSQL = append(argsSQL, p.Kind)
	}
	if p.Filename != "" {
		query += " AND instr(f.folded,?)>0"
		argsSQL = append(argsSQL, strings.ToLower(p.Filename))
	}
	if p.Extension != "" {
		ext := "." + strings.ToLower(strings.TrimPrefix(p.Extension, "."))
		if len(ext) < 2 {
			return nil, 0, invalid
		}
		query += " AND substr(f.folded,-length(?))=?"
		argsSQL = append(argsSQL, ext, ext)
	}
	if p.Sender != "" {
		query += " AND instr(lower(m.sender),lower(?))>0"
		argsSQL = append(argsSQL, p.Sender)
	}
	if p.FromMe != nil {
		query += " AND m.mine=?"
		argsSQL = append(argsSQL, *p.FromMe)
	}
	if p.Until != "" {
		u := bounds{Since: p.Until}
		if u.normalize(a.Now()) != nil {
			return nil, 0, invalid
		}
		query += " AND m.sent<?"
		argsSQL = append(argsSQL, u.Since)
	}
	query += " ORDER BY m.sent DESC,m.id DESC LIMIT ? OFFSET ?"
	argsSQL = append(argsSQL, p.Limit+1, p.Offset)
	return a.scanMessages(ctx, p.bounds, true, query, argsSQL...)
}
