package archive

import (
	"context"
	"encoding/json"

	"example.local/whatsapp-mcp/internal/wire"
)

// Paged by Unicode character so a long note fits in the Code Mode frame.
func (a *Archive) transcript(ctx context.Context, args []byte) (json.RawMessage, int, error) {
	var p struct {
		Chat   string `json:"chatId"`
		ID     int64  `json:"messageId"`
		Offset int    `json:"offset"`
	}
	if a.tx == nil || wire.Strict(args, &p) != nil || p.Chat == "" || len(p.Chat) > 64 || p.ID < 1 || p.Offset < 0 || p.Offset > 131072 {
		return nil, 0, invalid
	}
	var out struct {
		Text    string `json:"transcript,omitempty"`
		Status  string `json:"status"`
		Model   string `json:"model,omitempty"`
		Machine bool   `json:"machineGenerated"`
		Next    int    `json:"nextOffset,omitempty"`
	}
	const chunk = 3200
	var total int
	err := a.tx.QueryRowContext(ctx, `SELECT substr(v.transcript,?,?),length(v.transcript),v.state,v.model FROM voice_notes v
 JOIN records r ON r.id=v.record JOIN chats c ON c.id=r.chat WHERE c.deny=0 AND r.kind='audio' AND r.chat=? AND r.id=?`,
		p.Offset+1, chunk, p.Chat, p.ID).Scan(&out.Text, &total, &out.Status, &out.Model)
	if err != nil || p.Offset > total {
		return nil, 0, invalid
	}
	out.Machine = out.Status == "done"
	if p.Offset+chunk < total {
		out.Next = p.Offset + chunk
	}
	data, e := json.Marshal(out)
	return data, 1, e
}
