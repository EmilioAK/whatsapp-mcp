// Package outbox owns a separate, device-bound queue. Only the linked-device
// service can open it. File bodies and all user-entered values are sealed.
package outbox

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	_ "modernc.org/sqlite"
)

const MaxFile = 25 << 20
const maxStaged = 256 << 20

const schema = `
CREATE TABLE IF NOT EXISTS identity(owner TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS dedup(id INTEGER PRIMARY KEY,secret BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS files (
 id TEXT PRIMARY KEY, expires INTEGER NOT NULL, bytes INTEGER NOT NULL,
 info BLOB NOT NULL, body BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS jobs (
 id TEXT PRIMARY KEY, state TEXT NOT NULL, due INTEGER NOT NULL, changed INTEGER NOT NULL,
 file TEXT REFERENCES files(id), spec BLOB NOT NULL, fingerprint TEXT NOT NULL,
 reason TEXT NOT NULL DEFAULT '', last_sent INTEGER NOT NULL DEFAULT 0, occurrences INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS deadlines ON jobs(state,due);
CREATE UNIQUE INDEX IF NOT EXISTS unique_live_job ON jobs(fingerprint) WHERE state NOT IN('cancelled','sent');
`

type Store struct {
	key   [32]byte
	db    *sql.DB
	owner string
	seal  cipher.AEAD
}

func Open(ctx context.Context, dir, owner string, box cipher.AEAD) (*Store, error) {
	if box == nil || owner == "" || filepath.Base(owner) != owner {
		return nil, errors.New("outbox identity unavailable")
	}
	path := filepath.Join(dir, "outbox-"+owner+".db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=temp_store(memory)&_pragma=secure_delete(1)&_pragma=synchronous(FULL)&_txlock=immediate"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	if _, err = db.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	if _, err = db.ExecContext(ctx, "INSERT OR IGNORE INTO identity(owner) SELECT ? WHERE NOT EXISTS(SELECT 1 FROM identity)", owner); err != nil {
		return nil, err
	}
	var same bool
	if db.QueryRowContext(ctx, "SELECT COUNT(*)=1 AND MIN(owner)=? FROM identity", owner).Scan(&same) != nil || !same {
		return nil, errors.New("outbox account mismatch")
	}
	// A process might have crashed after WhatsApp accepted the send. Never
	// replay this occurrence automatically, even if it is still within grace.
	if _, err = db.ExecContext(ctx, `UPDATE jobs SET state='uncertain',reason='interrupted',changed=unixepoch() WHERE state='sending'`); err != nil {
		return nil, err
	}
	s := &Store{db: db, owner: owner, seal: box}
	if err = s.initKey(ctx); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }
func (s *Store) ad(kind, id string) []byte {
	return []byte("outbox\x00" + s.owner + "\x00" + kind + "\x00" + id)
}
func (s *Store) encode(kind, id string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return s.seal.Seal(nil, nil, raw, s.ad(kind, id)), nil
}
func (s *Store) decode(kind, id string, raw []byte, v any) error {
	data, err := s.seal.Open(nil, nil, raw, s.ad(kind, id))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
func token(prefix string) string {
	var x [16]byte
	rand.Read(x[:])
	return prefix + hex.EncodeToString(x[:])
}

var ErrFile = errors.New("Staged file is missing, expired or invalid. Stage it again.")
var ErrQuota = errors.New("Staging storage limit reached. Wait for old files to expire or cancel unused schedules.")

func (s *Store) Stage(ctx context.Context, now time.Time, name, mimeType string, data []byte) (link.Staged, error) {
	if name == "" || mimeType == "" || len(data) == 0 || len(data) > MaxFile {
		return link.Staged{}, ErrFile
	}
	id := token("file_")
	sum := sha256.Sum256(data)
	end := now.Add(24 * time.Hour).UTC().Truncate(time.Second)
	info := link.Staged{ID: id, Name: name, MIME: mimeType, Size: len(data), SHA256: hex.EncodeToString(sum[:]), Expires: end.Format(time.RFC3339)}
	raw, err := s.encode("metadata", id, info)
	if err != nil {
		return link.Staged{}, err
	}
	body := s.seal.Seal(nil, nil, data, s.ad("body", id))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return link.Staged{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, expireFiles, now.Unix()); err != nil {
		return link.Staged{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO files(id,expires,bytes,info,body) SELECT ?,?,?,?,?
 WHERE (SELECT coalesce(sum(bytes),0) FROM files)<=? AND (SELECT count(*) FROM files)<256`, id, end.Unix(), len(data), raw, body, maxStaged-len(data))
	if err != nil {
		return link.Staged{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return link.Staged{}, ErrQuota
	}
	return info, tx.Commit()
}

const expireFiles = `DELETE FROM files WHERE expires<=? AND NOT EXISTS (SELECT 1 FROM jobs WHERE file=files.id)`

func (s *Store) Cleanup(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM jobs WHERE state IN ('cancelled','sent') AND changed<?`, now.AddDate(0, 0, -30).Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, expireFiles, now.Unix())
	return err
}

// Expired files are readable only by the exact job holding the reference
// while it is claimed. They cannot be reused for new sends.
func (s *Store) File(ctx context.Context, now time.Time, id, job string) (link.Staged, []byte, error) {
	var info link.Staged
	var raw, encrypted []byte
	err := s.db.QueryRowContext(ctx, `SELECT info,body FROM files WHERE id=? AND
 (expires>? OR EXISTS (SELECT 1 FROM jobs WHERE id=? AND state='sending' AND file=files.id))`, id, now.Unix(), job).Scan(&raw, &encrypted)
	if err != nil || s.decode("metadata", id, raw, &info) != nil || info.ID != id {
		return link.Staged{}, nil, ErrFile
	}
	data, err := s.seal.Open(nil, nil, encrypted, s.ad("body", id))
	if err != nil || len(data) != info.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != info.SHA256 {
		return link.Staged{}, nil, ErrFile
	}
	return info, data, nil
}
