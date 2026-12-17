package phone

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"example.local/whatsapp-mcp/internal/link"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type groupRemote interface {
	CreateGroup(context.Context, whatsmeow.ReqCreateGroup) (*types.GroupInfo, error)
	GetGroupInfo(context.Context, types.JID) (*types.GroupInfo, error)
	GetGroupInviteLink(context.Context, types.JID, bool) (string, error)
	JoinGroupWithLink(context.Context, string) (types.JID, error)
	SetGroupLocked(context.Context, types.JID, bool) error
	SetGroupAnnounce(context.Context, types.JID, bool) error
	SetGroupJoinApprovalMode(context.Context, types.JID, bool) error
	SetGroupMemberAddMode(context.Context, types.JID, types.GroupMemberAddMode) error
	UpdateGroupParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantChange) ([]types.GroupParticipant, error)
}

var invitePattern = regexp.MustCompile(`^https://chat\.whatsapp\.com/([a-zA-Z0-9_-]{16,64})/?(?:\?mode=[a-zA-Z0-9_-]{1,24})?$`)

func (a *Bridge) Group(ctx context.Context, x link.GroupCommand, ready func() bool) link.GroupResult {
	return a.group(ctx, x, a.Client, ready)
}
func (a *Bridge) groupTarget(ctx context.Context, token string) (types.JID, bool) {
	var addr string
	if len(token) > 64 || a.DB.QueryRowContext(ctx, "SELECT addr FROM chats WHERE id=? AND type='group' AND deny=0", token).Scan(&addr) != nil {
		return types.EmptyJID, false
	}
	g := jid(addr)
	return g, g.Server == types.GroupServer && valid(g)
}
func (a *Bridge) memberTarget(ctx context.Context, group, token string, existing bool) (types.JID, bool) {
	var j types.JID
	if existing {
		var addr, role string
		err := a.DB.QueryRowContext(ctx, `SELECT address,role FROM group_members WHERE chat=? AND member=? AND self=0`, group, token).Scan(&addr, &role)
		if err != nil || role == "owner" {
			return j, false
		}
		j = jid(addr)
	} else if e164.MatchString(token) {
		j = types.NewJID(token[1:], types.DefaultUserServer)
		var denied bool
		if a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aliases a JOIN chats c ON c.id=a.chat AND c.deny=1 WHERE a.addr=?)`, j.String()).Scan(&denied) != nil || denied {
			return j, false
		}
	} else {
		var addr string
		if a.DB.QueryRowContext(ctx, "SELECT addr FROM chats WHERE id=? AND type='direct' AND deny=0", token).Scan(&addr) != nil {
			return j, false
		}
		j = jid(addr)
	}
	return j, valid(j) && j.Server != types.GroupServer && !a.isSelf(j)
}

func (a *Bridge) group(ctx context.Context, x link.GroupCommand, wa groupRemote, ready func() bool) link.GroupResult {
	bad := link.GroupResult{Error: "Invalid group action, target or arguments. Check the exact group, member IDs and settings."}
	unknown := link.GroupResult{Error: "WhatsApp did not confirm the requested group operation. Check your permissions and the current group before retrying."}
	out := link.GroupResult{OK: true, Action: x.Action, Chat: x.Chat}
	isCreate := x.Action == "create"
	isJoin := x.Action == "join"
	existing := x.Action == "remove" || x.Action == "demote" || x.Action == "promote"
	change := existing || x.Action == "add"
	setting := x.Action == "admins_edit" || x.Action == "admins_send" || x.Action == "admins_add" || x.Action == "join_approval"
	if !isCreate && !isJoin && !change && !setting && x.Action != "get_invite" && x.Action != "reset_invite" && x.Action != "refresh" {
		return bad
	}
	if (isCreate || isJoin) != (x.Chat == "") || isJoin != (x.Invite != "") || isCreate != (x.Name != "") ||
		(change || isCreate) != (len(x.Participants) > 0) || len(x.Participants) > 32 || setting != (x.Enabled != nil) {
		return bad
	}
	if isCreate && (!textOK(x.Name, 128) || utf8.RuneCountInString(x.Name) > 25 || strings.ContainsAny(x.Name, "\r\n")) {
		return bad
	}
	var target types.JID
	if x.Chat != "" {
		var ok bool
		if target, ok = a.groupTarget(ctx, x.Chat); !ok {
			return bad
		}
	}
	var users []types.JID
	seen := map[types.JID]bool{}
	for _, token := range x.Participants {
		j, ok := a.memberTarget(ctx, x.Chat, token, existing)
		if !ok || seen[j] {
			return bad
		}
		seen[j] = true
		if a.Client.Store.LIDs != nil {
			if alt, _ := a.Client.Store.GetAltJID(ctx, j); valid(alt) {
				seen[alt] = true
			}
		}
		users = append(users, j)
	}
	if (ready != nil && !ready()) || ctx.Err() != nil {
		return link.GroupResult{Error: link.Closed.Error()}
	}
	var info *types.GroupInfo
	var err error
	switch x.Action {
	case "create":
		info, err = wa.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: x.Name, Participants: users})
		if err != nil || info == nil || !valid(info.JID) || info.JID.Server != types.GroupServer {
			return unknown
		}
		target = info.JID
		checkParticipants(&out, users, info.Participants)
	case "join":
		m := invitePattern.FindStringSubmatch(x.Invite)
		if len(m) != 2 {
			return bad
		}
		target, err = wa.JoinGroupWithLink(ctx, m[1])
		if err != nil {
			return unknown
		}
		if !valid(target) || target.Server != types.GroupServer {
			out.Note = "Join request submitted. Verify approval in WhatsApp."
			return out
		}
	case "get_invite", "reset_invite":
		out.Invite, err = wa.GetGroupInviteLink(ctx, target, x.Action == "reset_invite")
		if err != nil || !invitePattern.MatchString(out.Invite) {
			return unknown
		}
		return out
	case "admins_edit":
		err = wa.SetGroupLocked(ctx, target, *x.Enabled)
	case "admins_send":
		err = wa.SetGroupAnnounce(ctx, target, *x.Enabled)
	case "join_approval":
		err = wa.SetGroupJoinApprovalMode(ctx, target, *x.Enabled)
	case "admins_add":
		mode := types.GroupMemberAddModeAllMember
		if *x.Enabled {
			mode = types.GroupMemberAddModeAdmin
		}
		err = wa.SetGroupMemberAddMode(ctx, target, mode)
	case "add", "remove", "promote", "demote":
		var statuses []types.GroupParticipant
		statuses, err = wa.UpdateGroupParticipants(ctx, target, users, whatsmeow.ParticipantChange(x.Action))
		if err == nil {
			checkParticipants(&out, users, statuses)
		}
	}
	if err != nil {
		return unknown
	}
	if info == nil {
		info, err = wa.GetGroupInfo(ctx, target)
	}
	if err != nil || info == nil || info.JID != target {
		if x.Action == "refresh" {
			return unknown
		}
		if isJoin {
			out.Note = "Join request submitted. Membership may require administrator approval."
		} else {
			out.Note += " Refresh the group to verify current membership and settings. Do not retry the change."
		}
		return out
	}
	local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err = a.Write(local, func(b *Batch) { out.Chat = a.saveGroup(local, b, info) }); err != nil || out.Chat == "" {
		out.Note += " Local group details are unavailable. Do not repeat this action."
	}
	return out
}

func checkParticipants(out *link.GroupResult, users []types.JID, status []types.GroupParticipant) {
	for i, j := range users {
		ok := false
		for _, p := range status {
			if same(j, p.JID) || same(j, p.PhoneNumber) || same(j, p.LID) {
				ok = p.Error == 0 && p.AddRequest == nil
				break
			}
		}
		if !ok {
			out.Failed = append(out.Failed, i+1)
		}
	}
	if len(out.Failed) > 0 {
		out.OK = false
		out.Note = "Some participants failed or were not confirmed. Positions are one-based. Check membership before another change."
	}
}
