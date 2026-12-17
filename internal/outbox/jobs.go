package outbox

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"example.local/whatsapp-mcp/internal/link"
)

var (
	errInput     = errors.New("Check the schedule action, ID and fields. Only create takes a chatId. Supply exact text or a staged file.")
	errState     = errors.New("This schedule is missing or cannot be changed in its current state. Check list_schedules first.")
	errDuplicate = errors.New("A matching live schedule already exists. Check list_schedules before making changes.")
	errLimit     = errors.New("The active schedule limit has been reached.")
	errQueue     = errors.New("Schedule store unavailable. Check list_schedules before retrying.")
)

type spec struct {
	Chat, Destination, Text string
	File, Kind, Filename    string
	Anchor                  int64
	Zone, Repeat            string
	Every                   int
	Until                   int64
}
type job struct {
	id, state, reason string
	due, last         int64
	count             int
	spec
}

const columns = "id,state,due,spec,reason,last_sent,occurrences"

func (s *Store) read(r interface{ Scan(...any) error }) (j job, err error) {
	var raw []byte
	if err = r.Scan(&j.id, &j.state, &j.due, &raw, &j.reason, &j.last, &j.count); err != nil {
		return
	}
	err = s.decode("spec", j.id, raw, &j.spec)
	return
}

func (j job) public(full bool) link.Schedule {
	l, err := zone(j.Zone)
	if err != nil {
		l = time.UTC
	}
	render := func(t int64) string {
		if t == 0 {
			return ""
		}
		return time.Unix(t, 0).In(l).Format(time.RFC3339)
	}
	out := link.Schedule{ID: j.id, Chat: j.Chat, Text: j.Text, File: j.File, Filename: j.Filename, Kind: j.Kind, State: j.state, At: render(j.due), Zone: j.Zone, Repeat: j.Repeat, Every: j.Every, Until: render(j.Until), LastSent: render(j.last), Occurrences: j.count, Reason: j.reason}
	if !full && utf8.RuneCountInString(out.Text) > 240 {
		out.Text = string([]rune(out.Text)[:240])
		out.Truncated = true
	}
	return out
}

func (s *Store) List(ctx context.Context, in link.ListInput) (link.ScheduleResponse, error) {
	var res = link.ScheduleResponse{Items: []link.Schedule{}}
	if in.Limit == 0 {
		in.Limit = 20
	}
	if in.Offset < 0 || in.Offset > 100000 || in.Limit < 1 || in.Limit > 50 || len(in.ID) > 64 || len(in.Chat) > 64 {
		return res, errInput
	}
	switch in.State {
	case "", "pending", "paused", "sending", "sent", "cancelled", "failed", "uncertain", "missed":
	default:
		return res, errInput
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+columns+" FROM jobs WHERE (?='' OR id=?) AND (?='' OR state=?) ORDER BY state IN ('cancelled','sent'),due,id", in.ID, in.ID, in.State, in.State)
	if err != nil {
		return res, errQueue
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		j, e := s.read(rows)
		if e != nil {
			return link.ScheduleResponse{}, errQueue
		}
		if in.Chat != "" && j.Chat != in.Chat {
			continue
		}
		seen++
		if seen <= in.Offset {
			continue
		}
		if len(res.Items) == in.Limit {
			res.Next = seen - 1
			break
		}
		res.Items = append(res.Items, j.public(in.ID != ""))
	}
	if rows.Err() != nil {
		return link.ScheduleResponse{}, errQueue
	}
	return res, nil
}

func (s *Store) initKey(ctx context.Context) error {
	var key [32]byte
	rand.Read(key[:])
	wrapped, err := s.encode("fingerprint", "v1", key)
	if err != nil {
		return err
	}
	if _, err = s.db.ExecContext(ctx, "INSERT OR IGNORE INTO dedup(id,secret) VALUES(1,?)", wrapped); err != nil {
		return err
	}
	if err = s.db.QueryRowContext(ctx, "SELECT secret FROM dedup WHERE id=1").Scan(&wrapped); err != nil {
		return err
	}
	return s.decode("fingerprint", "v1", wrapped, &s.key)
}

func (s *Store) fingerprint(sp spec) string {
	mac := hmac.New(sha256.New, s.key[:])
	_ = json.NewEncoder(mac).Encode(sp)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Store) prepare(ctx context.Context, tx *sql.Tx, j *job, in link.ScheduleCommand, now time.Time) error {
	if in.Zone != "" {
		if in.At == "" && in.Zone != j.Zone {
			return ErrTime
		}
		j.Zone = in.Zone
	}
	loc, e := zone(j.Zone)
	if e != nil {
		return e
	}
	if in.At != "" {
		if j.Anchor, e = parseAt(in.At, loc); e != nil {
			return e
		}
		j.due = j.Anchor
	}
	if j.due <= now.Unix() {
		return ErrTime
	}
	if in.Repeat != "" {
		j.Repeat = in.Repeat
		j.Every = 1
		if j.Repeat == "once" {
			j.Every = 0
			j.Until = 0
		}
	}
	if in.Every != 0 {
		j.Every = in.Every
	}
	if in.Until != nil {
		j.Until = 0
		if *in.Until != "" {
			if j.Until, e = parseAt(*in.Until, loc); e != nil {
				return e
			}
		}
	}
	if !j.validRepeat() || j.Until != 0 && j.Until < j.due {
		return ErrRepeat
	}
	if in.At == "" && (in.Repeat != "" || in.Every != 0) {
		j.Anchor = j.due
	}
	if in.Text != nil {
		j.Text = *in.Text
	}
	prev := j.File
	if in.File != nil {
		j.File = *in.File
		if j.File != prev {
			j.Filename = ""
			j.Kind = ""
		}
	}
	if in.Kind != "" {
		j.Kind = in.Kind
	}
	if !utf8.ValidString(j.Text) || strings.ContainsRune(j.Text, 0) {
		return errInput
	}
	if j.File == "" {
		if strings.TrimSpace(j.Text) == "" || len(j.Text) > 16384 || j.Kind != "" {
			return errInput
		}
		return nil
	}
	if len(j.Text) > 4096 {
		return errInput
	}
	var raw []byte
	var f link.Staged
	if tx.QueryRowContext(ctx, "SELECT info FROM files WHERE id=? AND (expires>? OR id=?)", j.File, now.Unix(), prev).Scan(&raw) != nil || s.decode("metadata", j.File, raw, &f) != nil || f.ID != j.File {
		return ErrFile
	}
	j.Filename = f.Name
	switch j.Kind {
	case "", "document":
		j.Kind = "document"
	case "image":
		if f.MIME != "image/jpeg" && f.MIME != "image/png" {
			return ErrFile
		}
	case "video":
		if f.MIME != "video/mp4" {
			return ErrFile
		}
	default:
		return errInput
	}
	return nil
}

func (s *Store) Change(ctx context.Context, now time.Time, in link.ScheduleCommand, destination string) (link.ScheduleResponse, error) {
	var out link.ScheduleResponse
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, errQueue
	}
	defer tx.Rollback()
	edit := in.At != "" || in.Text != nil || in.File != nil || in.Kind != "" || in.Zone != "" || in.Repeat != "" || in.Every != 0 || in.Until != nil
	var j job
	if in.Action == "create" {
		if in.ID != "" || in.Chat == "" || destination == "" || in.At == "" {
			return out, errInput
		}
		j = job{id: token("sch_"), state: "pending", spec: spec{Chat: in.Chat, Destination: destination, Zone: DefaultZone, Repeat: "once"}}
		if err = s.prepare(ctx, tx, &j, in, now); err != nil {
			return out, err
		}
	} else {
		if in.Chat != "" || destination != "" || in.ID == "" || edit != (in.Action == "edit") {
			return out, errInput
		}
		j, err = s.read(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", in.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return out, errState
		}
		if err != nil {
			return out, errQueue
		}
		if j.state == "sent" || j.state == "cancelled" || j.state == "sending" {
			return out, errState
		}
		switch in.Action {
		case "edit":
			if (j.state == "missed" || j.state == "uncertain" || j.state == "failed") && in.At == "" {
				return out, ErrTime
			}
			if err = s.prepare(ctx, tx, &j, in, now); err != nil {
				return out, err
			}
			// Previously failed sends need explicit resumption after editing.
			if j.state != "pending" {
				j.state = "paused"
			}
		case "pause":
			if j.state != "pending" {
				return out, errState
			}
			j.state = "paused"
		case "resume":
			if j.state != "paused" {
				return out, errState
			}
			if j.due <= now.Unix() {
				j.due = j.next(now.Unix())
				if j.due == 0 {
					return out, ErrTime
				}
			}
			j.state = "pending"
		case "cancel":
			j.state = "cancelled"
		default:
			return out, errInput
		}
		j.reason = ""
	}
	fp := s.fingerprint(j.spec)
	var active int
	var duplicate bool
	if err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(max(fingerprint=?),0) FROM jobs WHERE id!=? AND state NOT IN('cancelled','sent')`, fp, j.id).Scan(&active, &duplicate); err != nil {
		return out, errQueue
	}
	if j.state != "cancelled" && duplicate {
		return out, errDuplicate
	}
	if active >= 1024 && in.Action == "create" {
		return out, errLimit
	}
	raw, err := s.encode("spec", j.id, j.spec)
	if err != nil {
		return out, errQueue
	}
	var file any
	if j.File != "" && j.state != "cancelled" {
		file = j.File
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs(id,state,due,changed,file,spec,fingerprint) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET state=excluded.state,due=excluded.due,changed=excluded.changed,
 file=excluded.file,spec=excluded.spec,fingerprint=excluded.fingerprint,reason=''`, j.id, j.state, j.due, now.Unix(), file, raw, fp)
	if err != nil || tx.Commit() != nil {
		return out, errQueue
	}
	out.Items = []link.Schedule{j.public(true)}
	return out, nil
}
