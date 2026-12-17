package main

import (
	"net/http/httptest"
	"testing"
)

func TestControlsRejectOtherClients(t *testing.T) {
	for _, host := range []string{"localhost:17848", "127.0.0.1:17848", "untrusted.example:17848"} {
		r := httptest.NewRequest("POST", "http://"+host+"/pair", nil)
		r.RemoteAddr = "127.0.0.1:4321"
		r.Header.Set("Origin", "https://untrusted.example")
		if permitted(r, "1001") {
			t.Fatal("cross-origin POST allowed")
		}
		r.Header.Del("Origin")
		if permitted(r, "1001") {
			t.Fatal("missing Origin accepted")
		}
		r.RemoteAddr = "192.0.2.1:4321"
		r.Header.Set("Origin", "http://"+host)
		if permitted(r, "1001") {
			t.Fatal("non-local client accepted")
		}
	}
}
