package link

import (
	"context"

	"example.local/whatsapp-mcp/internal/push"
)

type BatchRequest struct {
	Epoch string
	Input push.ReadInput
}
type BatchResponse struct {
	Token string
	Page  push.Page
}

func (c *Client) ReadBatch(ctx context.Context, in push.ReadInput, authorized func(context.Context, string) bool) (push.Page, error) {
	if !push.ValidBatch(in.BatchID) || len(in.PageToken) > 96 {
		return push.Page{}, push.ErrUnavailable
	}
	st, err := c.Check(ctx)
	if err != nil {
		return push.Page{}, err
	}
	var res BatchResponse
	if c.call(ctx, "message-batch", BatchRequest{Epoch: st.Epoch, Input: in}, &res) != nil || !push.ValidToken(res.Token) ||
		!authorized(ctx, res.Token) {
		return push.Page{}, push.ErrUnavailable
	}
	end, err := c.Check(ctx)
	if err != nil || end.Index != st.Index || end.Epoch != st.Epoch {
		return push.Page{}, Closed
	}
	return res.Page, nil
}
