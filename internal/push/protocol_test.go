package push

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStrictScopes(t *testing.T) {
	chat := "w" + strings.Repeat("a", 20)
	for _, tc := range []struct {
		args string
		want Filter
	}{
		{`{"chatId":"@chat"}`, Filter{Mode: "burst", Chat: chat}},
		{`{"mode":"next","chatId":"@chat"}`, Filter{Mode: "next", Chat: chat}},
		{`{"mode":"reply","messageId":1,"chatId":"@chat"}`, Filter{Mode: "reply", Chat: chat, Message: 1}},
		{`{"mode":"group","chatId":"@chat"}`, Filter{Mode: "group", Chat: chat}},
		{`{"mode":"hourly"}`, Filter{Mode: "hourly"}},
		{`{"mode":"inbox"}`, Filter{Mode: "inbox"}},
		{`{"mode":"inbox","chatId":"@chat"}`, Filter{}},
		{`{"mode":"inbox","messageId":3}`, Filter{}},
		{`{"mode":"inbox","chatId":""}`, Filter{}},
		{`{"mode":"inbox","includeLocked":true}`, Filter{}},
		{`{}`, Filter{}},
		{`{"mode":"hourly","chatId":"@chat"}`, Filter{}},
		{`{"mode":"hourly","chatId":""}`, Filter{}},
		{`{"mode":"next","chatId":"*"}`, Filter{}},
		{`{"chatId":"self"}`, Filter{}},
		{`{"mode":"group"}`, Filter{}},
		{`{"mode":"reply","chatId":"@chat"}`, Filter{}},
		{`{"mode":"reply","chatId":"@chat","messageId":9007199254740992}`, Filter{}},
		{`{"mode":"reply","chatId":"@chat","messageId":"14"}`, Filter{}},
		{`{"chatId":"@chat","messageId":0}`, Filter{}},
		{`{"chatId":"@chat","mode":null}`, Filter{}},
		{`{"chatId":"@chat","includeMuted":true}`, Filter{}},
		{`{"mode":"all","chatId":"@chat"}`, Filter{}},
	} {
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(strings.ReplaceAll(tc.args, "@chat", chat)), &args); err != nil {
			t.Fatal(err)
		}
		f, err := Parse(args)
		if (err == nil) != tc.want.Valid() || f != tc.want {
			t.Errorf("%s: %+v %v", tc.args, f, err)
		}
	}
}

func TestCursorsBoundToLeaseAndBatch(t *testing.T) {
	c := cursor{seq: 17, offset: 320, revision: 992}
	key := "watch_" + strings.Repeat("a", 40)
	batch := "evt_" + strings.Repeat("1", 40)
	raw := c.encode(key, batch)
	if end, err := decode(key, batch, raw); err != nil || c != end {
		t.Fatal("cursor did not round-trip")
	}
	for _, q := range [][3]string{{"other", batch, raw}, {key, "other", raw}, {key, batch, "A" + raw[1:12] + "$" + raw[13:]}, {key, batch, raw[:10]}} {
		if _, err := decode(q[0], q[1], q[2]); err == nil {
			t.Fatal("invalid cursor accepted")
		}
	}
}
