// Package alerts handles signed events for the personal tunnel. Its
// process has no access to the message index or WhatsApp / tunnel credentials.
package alerts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func randomID(prefix string) string {
	var b [20]byte
	rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}
func key(secret string) []byte {
	if !strings.HasPrefix(secret, "whsec_") {
		return nil
	}
	s := strings.TrimPrefix(secret, "whsec_")
	k, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil {
		k, err = base64.RawStdEncoding.Strict().DecodeString(s)
	}
	if err != nil || len(k) < 24 || len(k) > 64 {
		return nil
	}
	return k
}
func signature(secret, id, ts string, body []byte) string {
	mac := hmac.New(sha256.New, key(secret))
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
func allowedHost(host string) bool {
	h := strings.ToLower(host)
	return h == "chatgpt.com" || h == "openai.com" || strings.HasSuffix(h, ".chatgpt.com") || strings.HasSuffix(h, ".openai.com")
}
func allowedURL(raw string) bool {
	u, err := url.Parse(raw)
	return len(raw) < 4096 && err == nil && u.Scheme == "https" && u.User == nil && u.Fragment == "" && u.Opaque == "" &&
		(u.Port() == "" || u.Port() == "443") && allowedHost(u.Hostname())
}

var special = []netip.Prefix{}

func init() {
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		special = append(special, netip.MustParsePrefix(s))
	}
}
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, prefix := range special {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

var denied = errors.New("callback destination denied")

func dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" || !allowedHost(host) {
		return nil, denied
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, denied
	}
	for _, ip := range ips {
		if !public(ip) {
			return nil, denied
		}
	}
	// Connect to the checked addresses, preserving the original TLS SNI and
	// certificate verification. Never resolve a second time or follow redirects.
	for _, ip := range ips {
		conn, err := (&net.Dialer{Timeout: 2300 * time.Millisecond}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("callback unreachable")
}

var client = &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{DialContext: dial, Proxy: nil, DisableKeepAlives: true, TLSHandshakeTimeout: 4 * time.Second, MaxResponseHeaderBytes: 32768}}

type sendFunc func(context.Context, subscription, string, []byte) (int, []byte)

func send(ctx context.Context, s subscription, id string, body []byte) (int, []byte) {
	return sendVia(ctx, client, s, id, body)
}

func sendVia(ctx context.Context, transport *http.Client, s subscription, id string, body []byte) (int, []byte) {
	if !allowedURL(s.URL) || key(s.Secret) == nil || len(body) > 256*1024 {
		return 400, nil
	}
	req, err := http.NewRequestWithContext(ctx, "POST", s.URL, bytes.NewReader(body))
	if err != nil {
		return 400, nil
	}
	now := time.Now()
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := signature(s.Secret, id, ts, body)
	if now.Before(s.OldUntil) && key(s.OldSecret) != nil {
		sig += " " + signature(s.OldSecret, id, ts, body)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", sig)
	req.Header.Set("X-MCP-Subscription-Id", s.ID)
	res, err := transport.Do(req)
	if err != nil {
		return 0, nil
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	return res.StatusCode, data
}
func verify(ctx context.Context, s subscription, deliver sendFunc) string {
	challenge := randomID("verify_")
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	code, b := deliver(ctx, s, randomID("msg_"), body)
	var reply struct {
		Challenge string `json:"challenge"`
	}
	if code == 0 {
		return "timeout"
	}
	if code/100 != 2 || json.Unmarshal(b, &reply) != nil || !hmac.Equal([]byte(reply.Challenge), []byte(challenge)) {
		return "challenge_failed"
	}
	return ""
}
