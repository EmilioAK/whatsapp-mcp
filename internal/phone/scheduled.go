package phone

import (
	"context"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/outbox"
)

// A schedule is bound to the exact device, chat and destination selected at
// creation. Never silently retarget a send after a merge or address change.
func (a *Bridge) available(ctx context.Context, chat, dest string) bool {
	var ok bool
	err := a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chats c WHERE id=? AND deny=0 AND addr=?
 AND (type='direct' OR EXISTS(SELECT 1 FROM group_info g JOIN group_members m ON g.chat=m.chat
 WHERE g.chat=c.id AND m.self=1 AND (g.announcements=0 OR m.role IN ('admin','owner')))))`, chat, dest).Scan(&ok)
	return err == nil && ok
}

func (a *Bridge) Schedule(ctx context.Context, now time.Time, in link.ScheduleCommand) (link.ScheduleResponse, error) {
	var dest string
	if in.Action == "create" {
		id, to, err := a.recipient(ctx, in.Chat, "")
		if err != nil || !a.available(ctx, id, to.String()) {
			return link.ScheduleResponse{}, invalidTarget
		}
		in.Chat = id
		dest = to.String()
	}
	return a.Outbox.Change(ctx, now, in, dest)
}

func (a *Bridge) Dispatch(ctx context.Context, ready func() bool) (bool, error) {
	return a.dispatch(ctx, ready, a.Client, time.Now)
}

func (a *Bridge) dispatch(ctx context.Context, ready func() bool, wa remote, now func() time.Time) (bool, error) {
	if !ready() || ctx.Err() != nil {
		return false, nil
	}
	d, review, err := a.Outbox.Claim(ctx, now())
	if err != nil || d == nil {
		return review, err
	}
	started := false
	expired := func() bool { return now().Add(-outbox.Grace).Unix() > d.Due }
	valid := func() bool {
		return ready() && !expired() && now().Unix() >= d.Due && a.available(ctx, d.Action.Chat, d.Destination)
	}
	status, reason := "failed", "target_unavailable"
	if valid() {
		guard := sendGuard{ready: valid, job: d.ID, messageID: a.Client.GenerateMessageID(), started: &started}
		result := a.sendRich(ctx, d.Action, wa, guard)
		switch {
		case result.OK:
			status, reason = "sent", ""
		case started:
			status, reason = "uncertain", "send_unconfirmed"
		case expired():
			status, reason = "missed", "outside_grace"
		case !valid():
			reason = "access_changed"
		default:
			reason = "preparation_failed"
		}
	} else if expired() {
		status, reason = "missed", "outside_grace"
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return review || status != "sent", a.Outbox.Complete(finish, d, now(), status, reason)
}
