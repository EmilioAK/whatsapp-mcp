package link

import (
	"context"
	"errors"
)

type AttachmentInput struct {
	Chat    string `json:"chatId" jsonschema:"Exact live chat ID from execute"`
	Message int64  `json:"messageId" jsonschema:"Exact numeric live attachment message ID in that chat"`
	Mode    string `json:"mode,omitempty" jsonschema:"info (default) or download"`
	Offset  int    `json:"offset,omitempty" jsonschema:"Byte offset to resume a download"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Chunk size in bytes, up to 98304"`
}
type FileRequest struct {
	Epoch string
	Input AttachmentInput
}
type File struct {
	Name   string `json:"filename"`
	MIME   string `json:"mimeType"`
	Size   int    `json:"sizeBytes"`
	SHA256 string `json:"sha256"`
	Data   string `json:"dataBase64,omitempty"`
	Next   int    `json:"nextOffset,omitempty"`
}
type FileResponse struct {
	File  File
	Error string
}

func (c *Client) Attachment(ctx context.Context, in AttachmentInput) (File, error) {
	st, err := c.Check(ctx)
	if err != nil {
		return File{}, err
	}
	var res FileResponse
	if err = c.call(ctx, "attachment", FileRequest{st.Epoch, in}, &res); err != nil {
		return File{}, errors.New("Attachment service unavailable. Check the link or retry after phone synchronization.")
	}
	if res.Error != "" {
		return File{}, errors.New(res.Error)
	}
	if end, err := c.Check(ctx); err != nil || end.Epoch != st.Epoch || st.Index != end.Index {
		return File{}, Closed
	}
	return res.File, nil
}
