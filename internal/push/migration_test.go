package push

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// A 0.6 lease already waiting for delivery must keep its exact identity,
// membership and retry counter across a migration and a second startup.
func TestPendingMigration(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA foreign_keys=ON;
 CREATE TABLE chats(id TEXT PRIMARY KEY,deny INTEGER,type TEXT);
 CREATE TABLE chat_state(chat TEXT PRIMARY KEY,archived INTEGER,muted_until INTEGER);
 CREATE TABLE records(id INTEGER PRIMARY KEY,chat TEXT,mine INTEGER,kind TEXT);
 INSERT INTO chats VALUES('chat',0,'direct');
 INSERT INTO records VALUES(1,'chat',0,'text');` + schema + `
 CREATE VIEW push_visible AS SELECT seq,token,record,arrived,batch,0 muted FROM push_ref;
 CREATE TRIGGER push_hide AFTER UPDATE OF archived ON chat_state BEGIN DELETE FROM push_ref; END;
 CREATE TRIGGER push_locked AFTER UPDATE OF deny ON chats BEGIN DELETE FROM push_ref; END;`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := "watch_" + strings.Repeat("1", 40)
	batch := "evt_" + strings.Repeat("2", 40)
	if _, err = db.Exec("INSERT INTO push_watch(token,mode,chat,expires) VALUES(?,'burst','chat',?)", token, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO push_batch(id,token,sealed,n,attempts) VALUES(?,?,?,1,1)", batch, token, now.Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO push_ref(token,record,arrived,batch) VALUES(?,1,?,?)", token, now.Add(-time.Minute).UnixMilli(), batch); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var q *Store
	for range 2 {
		if q, err = Open(ctx, db, func() time.Time { return now }); err != nil {
			t.Fatal(err)
		}
		st, err := q.Stats(ctx)
		if err != nil || st.Watches != 1 || st.Pending != 1 || st.InboxWatches != 0 {
			t.Fatal("changed existing leases", st, err)
		}
	}
	n, err := q.Next(ctx, token)
	if err != nil || n.ID != batch || n.Attempt != 2 || n.Count != 1 {
		t.Fatal("lost retry", n, err)
	}
	if _, err = db.Exec("INSERT INTO push_batch(id,token,sealed,n) VALUES('duplicate',?,?,1)", token, now.UnixMilli()); err == nil {
		t.Fatal("accepted duplicate in-flight batch")
	}
	if err = q.Forget(ctx, token); err != nil {
		t.Fatal(err)
	}
	if st, err := q.Stats(ctx); err != nil || st.Pending+st.Watches != 0 {
		t.Fatal("broken foreign keys")
	}
}
