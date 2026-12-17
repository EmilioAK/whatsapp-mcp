package phone

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (a *Bridge) saveGroup(ctx context.Context, b *Batch, g *types.GroupInfo) string {
	if g == nil || g.JID.Server != types.GroupServer || !valid(g.JID) {
		return ""
	}
	id := a.channel(ctx, b, g.JID, types.EmptyJID, g.Name)
	if id == "" {
		return ""
	}
	if g.IsEphemeral {
		b.block(id)
		return ""
	}
	b.name(g.JID, g.Name, 3)
	b.exec(`INSERT INTO group_info(chat,description,restricted,announcements,approval,admin_add,refreshed)
 SELECT id,?,?,?,?,?,? FROM chats WHERE id=? AND deny=0
 ON CONFLICT(chat) DO UPDATE SET description=excluded.description,restricted=excluded.restricted,
 announcements=excluded.announcements,approval=excluded.approval,admin_add=excluded.admin_add,refreshed=excluded.refreshed`,
		trim(g.Topic, 4096), g.IsLocked, g.IsAnnounce, g.IsJoinApprovalRequired, g.MemberAddMode == types.GroupMemberAddModeAdmin, time.Now().Unix(), id)
	b.exec("DELETE FROM group_members WHERE chat=?", id)
	for _, p := range g.Participants {
		if p.Error == 0 {
			a.member(b, id, p)
		}
	}
	return id
}

func (a *Bridge) member(b *Batch, id string, p types.GroupParticipant) {
	if !valid(p.JID) || p.JID.Server == types.GroupServer {
		return
	}
	addr := p.JID.ToNonAD().String()
	var pn, lid string
	if p.JID.Server == types.DefaultUserServer {
		pn = addr
	} else {
		lid = addr
	}
	if valid(p.PhoneNumber) && p.PhoneNumber.Server == types.DefaultUserServer {
		pn = p.PhoneNumber.ToNonAD().String()
	}
	if valid(p.LID) && p.LID.Server == types.HiddenUserServer {
		lid = p.LID.ToNonAD().String()
	}
	role := "member"
	if p.IsSuperAdmin {
		role = "owner"
	} else if p.IsAdmin {
		role = "admin"
	}
	key := "u" + digest(b.owner + "/" + id + "/" + addr)[:20]
	self := a.isSelf(p.JID) || a.isSelf(p.PhoneNumber) || a.isSelf(p.LID)
	b.exec(`INSERT INTO group_members(chat,member,address,phone,lid,label,role,self)
 SELECT chat,?,?,?,?,?,?,? FROM group_info WHERE chat=?
 ON CONFLICT(chat,member) DO UPDATE SET role=excluded.role,self=excluded.self`,
		key, addr, pn, lid, first(p.DisplayName), role, self, id)
}

func (a *Bridge) groupChanged(ctx context.Context, b *Batch, e *events.GroupInfo) {
	if e.JID.Server != types.GroupServer || !valid(e.JID) {
		return
	}
	id := a.channel(ctx, b, e.JID, types.EmptyJID, "")
	if e.Ephemeral != nil && e.Ephemeral.IsEphemeral {
		b.block(id)
		return
	}
	if e.Delete != nil {
		b.exec("DELETE FROM group_info WHERE chat=?", id)
		return
	}
	if e.Name != nil {
		b.name(e.JID, e.Name.Name, 3)
	}
	if e.Topic != nil {
		b.exec("UPDATE group_info SET description=? WHERE chat=?", trim(e.Topic.Topic, 4096), id)
	}
	if e.Locked != nil {
		b.exec("UPDATE group_info SET restricted=? WHERE chat=?", e.Locked.IsLocked, id)
	}
	if e.Announce != nil {
		b.exec("UPDATE group_info SET announcements=? WHERE chat=?", e.Announce.IsAnnounce, id)
	}
	if e.MembershipApprovalMode != nil {
		b.exec("UPDATE group_info SET approval=? WHERE chat=?", e.MembershipApprovalMode.IsJoinApprovalRequired, id)
	}
	for _, j := range e.Leave {
		if a.isSelf(j) {
			b.exec("DELETE FROM group_info WHERE chat=?", id)
			return
		}
		b.exec("DELETE FROM group_members WHERE chat=? AND ? IN(address,phone,lid)", id, j.ToNonAD().String())
	}
	for _, j := range e.Join {
		p := types.GroupParticipant{JID: j}
		if a.Client.Store.LIDs != nil {
			other, _ := a.Client.Store.GetAltJID(ctx, j.ToNonAD())
			if j.Server == types.DefaultUserServer {
				p.LID = other
			} else {
				p.PhoneNumber = other
			}
		}
		a.member(b, id, p)
	}
	for _, j := range e.Promote {
		b.exec("UPDATE group_members SET role='admin' WHERE chat=? AND ? IN(address,phone,lid) AND role!='owner'", id, j.ToNonAD().String())
	}
	for _, j := range e.Demote {
		b.exec("UPDATE group_members SET role='member' WHERE chat=? AND ? IN(address,phone,lid) AND role!='owner'", id, j.ToNonAD().String())
	}
	b.exec("UPDATE group_info SET refreshed=? WHERE chat=?", time.Now().Unix(), id)
}
