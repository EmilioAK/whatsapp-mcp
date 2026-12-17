package phone

import (
	"context"
	"testing"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type fakeGroups struct {
	g      *types.GroupInfo
	ops    int
	reset  bool
	change whatsmeow.ParticipantChange
	target types.JID
}

func (f *fakeGroups) CreateGroup(_ context.Context, req whatsmeow.ReqCreateGroup) (*types.GroupInfo, error) {
	f.ops++
	f.g = &types.GroupInfo{JID: types.NewJID("13579", types.GroupServer), GroupName: types.GroupName{Name: req.Name}}
	for _, j := range req.Participants {
		f.g.Participants = append(f.g.Participants, types.GroupParticipant{JID: j})
	}
	return f.g, nil
}
func (f *fakeGroups) GetGroupInfo(context.Context, types.JID) (*types.GroupInfo, error) {
	return f.g, nil
}
func (f *fakeGroups) GetGroupInviteLink(_ context.Context, _ types.JID, reset bool) (string, error) {
	f.ops++
	f.reset = reset
	return "https://chat.whatsapp.com/ABCDEFGHIJKLMNOPQRSTUV", nil
}
func (f *fakeGroups) JoinGroupWithLink(context.Context, string) (types.JID, error) {
	f.ops++
	return f.g.JID, nil
}
func (f *fakeGroups) SetGroupLocked(_ context.Context, _ types.JID, v bool) error {
	f.ops++
	f.g.IsLocked = v
	return nil
}
func (f *fakeGroups) SetGroupAnnounce(_ context.Context, _ types.JID, v bool) error {
	f.ops++
	f.g.IsAnnounce = v
	return nil
}
func (f *fakeGroups) SetGroupJoinApprovalMode(_ context.Context, _ types.JID, v bool) error {
	f.ops++
	f.g.IsJoinApprovalRequired = v
	return nil
}
func (f *fakeGroups) SetGroupMemberAddMode(_ context.Context, _ types.JID, v types.GroupMemberAddMode) error {
	f.ops++
	f.g.MemberAddMode = v
	return nil
}
func (f *fakeGroups) UpdateGroupParticipants(_ context.Context, _ types.JID, list []types.JID, op whatsmeow.ParticipantChange) ([]types.GroupParticipant, error) {
	f.ops++
	f.change = op
	f.target = list[0]
	var result []types.GroupParticipant
	for i, j := range list {
		p := types.GroupParticipant{JID: j}
		if i > 0 {
			p.Error = 403
		}
		result = append(result, p)
	}
	return result, nil
}
func TestScopedGroups(t *testing.T) {
	a, _ := testBridge(t)
	f := &fakeGroups{}
	run := func(x link.GroupCommand) link.GroupResult {
		t.Helper()
		n := f.ops
		res := a.group(t.Context(), x, f, nil)
		if !res.OK || res.Chat == "" || f.ops != n+1 {
			t.Fatalf("%v: %+v", x.Action, res)
		}
		return res
	}
	created := run(link.GroupCommand{Action: "create", Name: "Trials", Participants: []string{"+18005550123"}})
	group := created.Chat
	var member string
	if err := a.DB.QueryRow("SELECT member FROM group_members WHERE chat=?", group).Scan(&member); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"admins_send", "admins_edit", "admins_add", "join_approval"} {
		run(link.GroupCommand{Action: op, Chat: group, Enabled: new(true)})
	}
	for _, op := range []string{"promote", "demote", "remove"} {
		run(link.GroupCommand{Action: op, Chat: group, Participants: []string{member}})
		if f.target.User != "18005550123" || string(f.change) != op {
			t.Fatal("mismatched participant")
		}
	}
	run(link.GroupCommand{Action: "add", Chat: group, Participants: []string{"+18005550200"}})
	invited := run(link.GroupCommand{Action: "get_invite", Chat: group})
	if f.reset || invited.Invite == "" {
		t.Fatal("rotated link on read")
	}
	run(link.GroupCommand{Action: "reset_invite", Chat: group})
	if !f.reset {
		t.Fatal("did not request rotation")
	}
	run(link.GroupCommand{Action: "join", Invite: invited.Invite})
	partial := a.group(t.Context(), link.GroupCommand{Action: "add", Chat: group, Participants: []string{"+18005550200", "+18005550300"}}, f, nil)
	if partial.OK || len(partial.Failed) != 1 || partial.Failed[0] != 2 || partial.Note == "" {
		t.Fatal("partial success reported as complete")
	}
	n := f.ops
	for _, x := range []link.GroupCommand{
		{Action: "create", Name: "Trials", Participants: []string{"+18005550123", "+18005550123"}},
		{Action: "create", Name: "Trials", Participants: []string{"+18005550000"}},
		{Action: "add", Chat: "self", Participants: []string{"+18005550123"}},
		{Action: "remove", Chat: group, Participants: []string{"+18005550123"}},
		{Action: "promote", Chat: group, Participants: []string{"wrong_group_member"}},
		{Action: "join", Invite: "https://not-chat.whatsapp.com/ABCDEFGHIJKLMNOPQRSTUV"},
		{Action: "join", Invite: "https://chat.whatsapp.com/ABCDEFGHIJKLMNOPQRSTUV/../"},
		{Action: "get_invite", Chat: group, Name: "test"},
		{Action: "admins_add", Chat: group},
	} {
		if a.group(t.Context(), x, f, nil).OK || f.ops != n {
			t.Fatal("accepted invalid group arguments", x.Action)
		}
	}
	if a.group(t.Context(), link.GroupCommand{Action: "reset_invite", Chat: group}, f, func() bool { return false }).OK || f.ops != n {
		t.Fatal("operation after pause")
	}
}
