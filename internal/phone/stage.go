package phone

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/outbox"
)

func (a *Index) OpenOutbox(ctx context.Context, dir string) error {
	if a.media == nil {
		return errors.New("media key unavailable")
	}
	var err error
	a.Outbox, err = outbox.Open(ctx, dir, a.Owner, a.media.box)
	return err
}

var invalidUpload = errors.New("Use a valid ChatGPT file reference or stage a local file on the VPS.")
var fetchFailed = errors.New("Could not retrieve this file from ChatGPT. Select it again or stage it on the VPS.")
var badSize = errors.New("A file must be nonempty and no larger than 25 MiB.")

// Never turn a caller-supplied path or URL into a general-purpose fetch.
// Only the file reference hosts can be reached, including on redirects.
func trustedFile(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" ||
		(u.Port() != "" && u.Port() != "443") || u.Path == "" || u.Path == "/" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "chatgpt.com" {
		return strings.HasPrefix(u.Path, "/backend-api/files/") && !strings.Contains(u.Path, "..")
	}
	return host == "files.openai.com" || host == "oaiusercontent.com" || strings.HasSuffix(host, ".oaiusercontent.com")
}

func publicIP(addr netip.Addr) bool {
	ip := addr.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("0.0.0.0/8").Contains(ip) &&
		!netip.MustParsePrefix("198.18.0.0/15").Contains(ip) && !netip.MustParsePrefix("240.0.0.0/4").Contains(ip) &&
		!netip.MustParsePrefix("64:ff9b::/96").Contains(ip)
}
func dialFile(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port != "443" {
		return nil, invalidUpload
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, fetchFailed
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return nil, invalidUpload
		}
	}
	dialer := net.Dialer{Timeout: 4 * time.Second}
	for _, ip := range ips {
		// Connect directly to one of the checked addresses, preserving TLS SNI.
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, fetchFailed
}
func (a *Bridge) StageRemote(ctx context.Context, file link.ChatFile) (link.Staged, error) {
	if strings.TrimSpace(file.ID) == "" || len(file.ID) > 512 || len(file.URL) > 16384 {
		return link.Staged{}, invalidUpload
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil || !trustedFile(req.URL) {
		return link.Staged{}, invalidUpload
	}
	client := http.Client{Timeout: 18 * time.Second, Transport: &http.Transport{DialContext: dialFile, DisableCompression: true, DisableKeepAlives: true, TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 32768},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 3 || !trustedFile(r.URL) {
				return invalidUpload
			}
			r.Header.Del("Referer")
			return nil
		}}
	response, err := client.Do(req)
	if err != nil {
		return link.Staged{}, fetchFailed
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Encoding") != "" {
		return link.Staged{}, fetchFailed
	}
	if response.ContentLength > maxAttachment {
		return link.Staged{}, badSize
	}
	if file.Name == "" {
		_, attrs, _ := mime.ParseMediaType(response.Header.Get("Content-Disposition"))
		file.Name = attrs["filename"]
	}
	if file.MIME == "" {
		file.MIME = response.Header.Get("Content-Type")
	}
	return a.StageLocal(ctx, file.Name, file.MIME, response.Body)
}

func inferType(name, hint string, buf []byte) string {
	sniff := http.DetectContentType(buf)
	switch sniff {
	case "image/png", "image/jpeg", "video/mp4", "image/webp", "audio/ogg", "application/pdf":
		return sniff
	}
	if hint != "" {
		t, _, err := mime.ParseMediaType(hint)
		if err == nil && len(t) <= 128 && t != "application/octet-stream" && !strings.HasPrefix(t, "image/") && !strings.HasPrefix(t, "video/") {
			return t
		}
	}
	ext := strings.ToLower(filepath.Ext(name))
	if m := map[string]string{".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation", ".csv": "text/csv", ".txt": "text/plain"}[ext]; m != "" {
		return m
	}
	if t, _, err := mime.ParseMediaType(sniff); err == nil {
		return t
	}
	return "application/octet-stream"
}
func (a *Bridge) StageLocal(ctx context.Context, name, hint string, r io.Reader) (link.Staged, error) {
	if a.Outbox == nil {
		return link.Staged{}, invalidUpload
	}
	buf, err := io.ReadAll(io.LimitReader(r, maxAttachment+1))
	if err != nil || len(buf) < 1 || len(buf) > maxAttachment {
		return link.Staged{}, badSize
	}
	mimeType := inferType(name, hint, buf)
	name = safeName(name, "attachment", mimeType)
	result, err := a.Outbox.Stage(ctx, time.Now(), name, mimeType, buf)
	if errors.Is(err, outbox.ErrQuota) {
		return link.Staged{}, err
	}
	if err != nil {
		return link.Staged{}, errors.New("Could not stage this file. No message was sent.")
	}
	return result, nil
}
