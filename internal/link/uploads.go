package link

import (
	"context"
	"errors"
)

// The four file properties and required set are part of ChatGPT's fileParams protocol.
type ChatFile struct {
	URL  string `json:"download_url"`
	ID   string `json:"file_id"`
	Name string `json:"file_name,omitempty"`
	MIME string `json:"mime_type,omitempty"`
}
type StageInput struct {
	File ChatFile `json:"file" jsonschema:"File explicitly selected by the user for this WhatsApp operation"`
}
type Staged struct {
	ID      string `json:"fileId"`
	Name    string `json:"filename"`
	MIME    string `json:"mimeType"`
	Size    int    `json:"sizeBytes"`
	SHA256  string `json:"sha256"`
	Expires string `json:"expiresAt"`
}
type StageRequest struct {
	Epoch string
	File  ChatFile
}
type StageResponse struct {
	Staged Staged
	Error  string
}

func (c *Client) Stage(ctx context.Context, in StageInput) (Staged, error) {
	st, err := c.Check(ctx)
	if err != nil {
		return Staged{}, err
	}
	var res StageResponse
	if c.call(ctx, "stage", StageRequest{st.Epoch, in.File}, &res) != nil {
		return Staged{}, errors.New("File staging unavailable. No message was sent.")
	}
	if res.Error != "" {
		return Staged{}, errors.New(res.Error)
	}
	if end, err := c.Check(ctx); err != nil || end.Epoch != st.Epoch || end.Index != st.Index {
		return Staged{}, Closed
	}
	return res.Staged, nil
}
