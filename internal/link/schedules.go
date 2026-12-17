package link

import (
	"context"
	"errors"
)

type ScheduleCommand struct {
	Action string  `json:"action" jsonschema:"create, edit, pause, resume or cancel"`
	ID     string  `json:"scheduleId,omitempty" jsonschema:"Required except when creating a schedule"`
	Chat   string  `json:"chatId,omitempty" jsonschema:"Exact existing chat ID or self. Create only. A scheduled recipient cannot change."`
	Text   *string `json:"text,omitempty" jsonschema:"Exact message or optional file caption. Omit to keep existing value during edit."`
	File   *string `json:"fileId,omitempty" jsonschema:"Staged file ID. Empty string removes an attachment when editing."`
	Kind   string  `json:"as,omitempty" jsonschema:"document (default), image or video"`
	At     string  `json:"at,omitempty" jsonschema:"Future local date and time YYYY-MM-DDTHH:MM or RFC3339 with explicit offset"`
	Zone   string  `json:"timeZone,omitempty" jsonschema:"IANA zone. Defaults to Europe/Amsterdam."`
	Repeat string  `json:"repeat,omitempty" jsonschema:"once (default), minutes, hourly, daily, weekly, monthly or yearly"`
	Every  int     `json:"every,omitempty" jsonschema:"Positive recurrence interval. E.g. 2 with weekly or 30 with minutes."`
	Until  *string `json:"until,omitempty" jsonschema:"Optional inclusive ending time. Empty string clears the end."`
}

type ListInput struct {
	ID     string `json:"scheduleId,omitempty" jsonschema:"Exact schedule ID to retrieve full text"`
	Chat   string `json:"chatId,omitempty"`
	State  string `json:"status,omitempty" jsonschema:"pending, paused, sending, missed, failed, uncertain, cancelled or sent"`
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

type Schedule struct {
	ID          string `json:"scheduleId"`
	Chat        string `json:"chatId"`
	State       string `json:"status"`
	At          string `json:"at"`
	Zone        string `json:"timeZone"`
	Repeat      string `json:"repeat"`
	Every       int    `json:"every,omitempty"`
	Until       string `json:"until,omitempty"`
	Text        string `json:"text,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
	File        string `json:"fileId,omitempty"`
	Filename    string `json:"filename,omitempty"`
	Kind        string `json:"as,omitempty"`
	Occurrences int    `json:"sentCount"`
	LastSent    string `json:"lastSentAt,omitempty"`
	Reason      string `json:"reason,omitempty"`
}
type ScheduleResponse struct {
	Items []Schedule `json:"items"`
	Next  int        `json:"nextOffset,omitempty"`
	Error string     `json:"error,omitempty"`
}
type ScheduleRequest struct {
	Epoch   string
	Command ScheduleCommand
}
type ListRequest struct {
	Epoch string
	Input ListInput
}

func (c *Client) Schedule(ctx context.Context, in ScheduleCommand) (ScheduleResponse, error) {
	st, err := c.Check(ctx)
	if err != nil {
		return ScheduleResponse{}, err
	}
	var res ScheduleResponse
	if c.call(ctx, "schedule", ScheduleRequest{st.Epoch, in}, &res) != nil {
		return ScheduleResponse{}, errors.New("Schedule outcome unknown. Check list_schedules before trying again.")
	}
	if res.Error != "" {
		return ScheduleResponse{}, errors.New(res.Error)
	}
	return res, nil
}
func (c *Client) ListSchedules(ctx context.Context, in ListInput) (ScheduleResponse, error) {
	st, err := c.Check(ctx)
	if err != nil {
		return ScheduleResponse{}, err
	}
	var res ScheduleResponse
	if c.call(ctx, "schedules", ListRequest{st.Epoch, in}, &res) != nil {
		return ScheduleResponse{}, Closed
	}
	if res.Error != "" {
		return ScheduleResponse{}, errors.New(res.Error)
	}
	return res, nil
}
