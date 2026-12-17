// wa-voice serves one verified PTT recording per private systemd Accept
// connection. Only this process uses the signed-in, standalone Codex CLI.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"example.local/whatsapp-mcp/internal/voice"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), voice.Deadline-5*time.Second)
	defer cancel()
	in := bufio.NewReader(os.Stdin)
	dec := json.NewDecoder(io.LimitReader(in, voice.MaxAudio*4/3+8192))
	dec.DisallowUnknownFields()
	var req voice.Request
	if dec.Decode(&req) != nil {
		return
	}
	// The bridge closes its connection if access is paused or the note revoked.
	go func() { _, _ = io.Copy(io.Discard, in); cancel() }()
	result := transcribe(ctx, req, os.Getenv("WA_CODEX"), os.Getenv("WA_AUTH"))
	_ = json.NewEncoder(os.Stdout).Encode(result)
}

// Only admit audio-only containers that can be consumed without launching a
// converter. The pinned transcriber independently verifies the header.
func supported(r voice.Request) bool {
	a := r.Audio
	if len(a) < 12 || len(a) > voice.MaxAudio {
		return false
	}
	switch r.MIME {
	case "audio/ogg", "audio/opus", "application/ogg":
		return bytes.HasPrefix(a, []byte("OggS")) && bytes.Contains(a[:min(512, len(a))], []byte("OpusHead"))
	case "audio/mpeg", "audio/mp3":
		return bytes.HasPrefix(a, []byte("ID3")) || a[0] == 0xff && a[1]&0xe0 == 0xe0
	case "audio/mp4", "audio/x-m4a":
		return string(a[4:8]) == "ftyp" && (string(a[8:12]) == "M4A " || string(a[8:12]) == "M4B ")
	case "audio/wav", "audio/x-wav":
		return string(a[:4]) == "RIFF" && string(a[8:12]) == "WAVE"
	case "audio/webm":
		return bytes.HasPrefix(a, []byte{0x1a, 0x45, 0xdf, 0xa3}) && bytes.Contains(a[:min(len(a), 4096)], []byte("A_OPUS"))
	}
	return false
}

func transcribe(ctx context.Context, r voice.Request, bin, auth string) voice.Result {
	if r.Check && (len(r.Audio) > 0 || r.MIME != "") || !r.Check && !supported(r) {
		return voice.Fail("unsupported")
	}
	root, e := os.MkdirTemp("", "voice-*")
	if e != nil {
		return voice.Fail("worker")
	}
	defer os.RemoveAll(root)
	home := filepath.Join(root, "cli")
	wd := filepath.Join(root, "empty")
	for _, d := range []string{home, wd} {
		if os.Mkdir(d, 0700) != nil {
			return voice.Fail("worker")
		}
	}
	if !filepath.IsAbs(auth) {
		return voice.Fail("login")
	}
	if _, err := os.Stat(auth); err != nil || os.Symlink(auth, filepath.Join(home, "auth.json")) != nil {
		return voice.Fail("login")
	}
	python, script := os.Getenv("WA_PYTHON"), os.Getenv("WA_TRANSCRIBE")
	if !filepath.IsAbs(bin) || !filepath.IsAbs(python) || !filepath.IsAbs(script) {
		return voice.Fail("worker")
	}
	mode := "-"
	if r.Check {
		mode = "--check"
	}
	proc := exec.CommandContext(ctx, python, "-I", "-B", script, mode, "--json", "--model", voice.Model, "--timeout", "225")
	proc.Dir = wd
	// Bind-mounts expose only the current standalone package and login. PATH
	// contains no shell. No inherited keys, agents, proxies or shared settings.
	proc.Env = []string{"HOME=" + root, "CODEX_HOME=" + home, "TMPDIR=" + root, "LANG=C.UTF-8", "PATH=" + filepath.Dir(bin), "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "RUST_LOG=off"}
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	proc.Stdin = bytes.NewReader(r.Audio)
	var stdout, stderr bytes.Buffer
	proc.Stdout = &stdout
	proc.Stderr = &stderr
	proc.WaitDelay = 2 * time.Second
	// Kill the entire app-server process group on access loss, including the
	// Python adapter's child process. The unit cgroup also dies on exit.
	proc.Cancel = func() error { return syscall.Kill(-proc.Process.Pid, syscall.SIGKILL) }
	err := proc.Run()
	if ctx.Err() != nil {
		return voice.Fail("temporary")
	}
	if err != nil {
		return classify(stderr.String())
	}
	return parse(stdout.Bytes(), r.Check)
}

func parse(raw []byte, check bool) voice.Result {
	var v struct{ Model, Transcript, Login string }
	if len(raw) > voice.MaxText*6+1024 || json.Unmarshal(raw, &v) != nil || v.Model != voice.Model {
		return voice.Fail("worker")
	}
	if check {
		if v.Login != "chatgpt" || v.Transcript != "" {
			return voice.Fail("login")
		}
		return voice.Result{State: "ready", Model: v.Model}
	}
	r := voice.Result{State: "done", Text: strings.TrimSpace(v.Transcript), Model: v.Model}
	if !r.Valid() || r.Text == "[NO_SPEECH]" {
		return voice.Fail("empty")
	}
	return r
}

// Map the pinned client's closed error vocabulary to metadata-only states.
// Never put raw stderr, prompts or recordings in service responses or logs.
func classify(detail string) voice.Result {
	switch {
	case strings.Contains(detail, "authentication failed"), strings.Contains(detail, "ChatGPT login is required"):
		return voice.Fail("login")
	case strings.Contains(detail, "usage limit reached"):
		return voice.Result{State: "limit", Retry: 3600}
	case strings.Contains(detail, "audio-capable model"), strings.Contains(detail, "model lacks"):
		return voice.Fail("model")
	case strings.Contains(detail, "No intelligible speech"):
		return voice.Fail("empty")
	case strings.Contains(detail, "Unexpected tool"), strings.Contains(detail, "interactive action"):
		return voice.Fail("unsafe")
	case strings.Contains(detail, "rejected the input size"), strings.Contains(detail, "Unrecognized audio"), strings.Contains(detail, "rejected the audio"):
		return voice.Fail("unsupported")
	case strings.Contains(detail, "could not complete"), strings.Contains(detail, "timed out"):
		return voice.Fail("temporary")
	default:
		return voice.Fail("worker")
	}
}
