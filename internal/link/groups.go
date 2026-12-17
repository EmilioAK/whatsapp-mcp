package link

import (
	"context"
	"errors"
)

type GroupCommand struct {
	Action       string   `json:"action" jsonschema:"One group operation"`
	Chat         string   `json:"chatId,omitempty" jsonschema:"Exact target group chat ID, except create and join"`
	Name         string   `json:"name,omitempty" jsonschema:"New group name (up to 25 characters)"`
	Participants []string `json:"participants,omitempty" jsonschema:"For add or create, direct chat IDs or international +phone numbers. For remove, promote or demote, use memberIds from wa.group for this exact group."`
	Invite       string   `json:"inviteLink,omitempty" jsonschema:"WhatsApp chat invite link for join"`
	Enabled      *bool    `json:"enabled,omitempty" jsonschema:"Required true or false for group settings"`
}
type GroupRequest struct {
	Epoch   string
	Command GroupCommand
}
type GroupResult struct {
	OK     bool   `json:"ok"`
	Action string `json:"action"`
	Error  string `json:"error,omitempty"`
	Chat   string `json:"chatId,omitempty"`
	Invite string `json:"inviteLink,omitempty"`
	Failed []int  `json:"failedParticipantNumbers,omitempty"`
	Note   string `json:"note,omitempty"`
}

func (c *Client) Group(ctx context.Context, in GroupCommand) (GroupResult, error) {
	st, err := c.Check(ctx)
	if err != nil {
		return GroupResult{}, err
	}
	var res GroupResult
	if c.call(ctx, "group", GroupRequest{st.Epoch, in}, &res) != nil {
		return GroupResult{}, errors.New("Outcome uncertain. Check the group before attempting another change.")
	}
	if !res.OK && res.Error != "" {
		return GroupResult{}, errors.New(res.Error)
	}
	return res, nil
}
