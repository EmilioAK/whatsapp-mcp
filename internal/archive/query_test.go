package archive

import (
	"encoding/json"
	"testing"
)

func TestReadOnly(t *testing.T) {
	a, err := New(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err = a.db.Exec("DELETE FROM messages"); err == nil {
		t.Fatal("database accepted a write")
	}
	for _, tc := range []struct {
		op, args string
		want     int
	}{
		{"chats", `{"type":"direct","since":"7d"}`, 4},
		{"chats", `{"name":"Sam"}`, 1},
		{"chats", `{"name":"x' OR 1=1 --"}`, 0},
		{"messages", `{"chatId":"c5","skipReactions":true}`, 1},
		{"search", `{"anyOf":["Tikkie","betaalverzoek"],"fromMe":false,"type":"direct"}`, 3},
		{"search", `{"anyOf":["Tikkie OR lunch"]}`, 0},
		{"search", `{"anyOf":["dinner"],"since":"2026-12-16T00:00:00Z"}`, 0},
		{"search", `{"anyOf":["dinner"],"fromMe":true}`, 0},
		{"context", `{"id":7,"before":1,"after":1}`, 3},
		{"context", `{"id":12345}`, 0},
		{"context", `{"id":7,"before":20}`, -1},
		{"search", `{"anyOf":["tikkie"],"sql":"SELECT 1"}`, -1},
		{"messages", `{}`, -1}, {"search", `{"anyOf":[]}`, -1},
		{"chats", `{"limit":51}`, -1}, {"chats", `{"since":"yesterday"}`, -1},
		{"send", `{}`, -1},
	} {
		_, n, err := a.Query(t.Context(), tc.op, []byte(tc.args))
		if (tc.want < 0) != (err != nil) || err == nil && n != tc.want {
			t.Errorf("%s %s got %d err %v", tc.op, tc.args, n, err)
		}
	}
	data, _, err := a.Query(t.Context(), "messages", []byte(`{"chatId":"c1","limit":1}`))
	var got page[message]
	if err != nil || json.Unmarshal(data, &got) != nil || len(got.Items) != 1 || got.Items[0].ID != 13 || got.Next == nil || *got.Next != 1 {
		t.Fatal("pagination or order", string(data), err)
	}
}
