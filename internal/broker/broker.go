// Package broker owns the database capability and the per-execution budgets.
// The child has no database handle. Every request is validated here and in the
// archive, even if the child has stopped following the JavaScript API.
package broker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"example.local/whatsapp-mcp/internal/wire"
)

type Reader interface {
	Query(context.Context, string, []byte) (data json.RawMessage, rows int, err error)
}

type Result struct {
	Value   json.RawMessage `json:"value"`
	Queries int             `json:"queries"`
	Rows    int             `json:"rows"`
}

type Broker struct {
	reader Reader
	runner string
	slots  chan struct{}
}

func New(reader Reader, runner string) *Broker {
	return &Broker{reader, runner, make(chan struct{}, 2)}
}

func worker(ctx context.Context, runner string) (*exec.Cmd, error) {
	// This is the only execution path. No fallback to running in the host process.
	bwrap, err := exec.LookPath("bwrap")
	if err != nil || !filepath.IsAbs(bwrap) || !filepath.IsAbs(runner) {
		return nil, errors.New("missing absolute sandbox paths")
	}
	args := []string{
		"--user", "--pipe", "--collect", "--wait", "--quiet", "--service-type=exec", "--expand-environment=no",
		"-p", "RuntimeMaxSec=3s", "-p", "TimeoutStopSec=200ms", "-p", "KillMode=control-group",
		"-p", "MemoryMax=96M", "-p", "MemorySwapMax=0", "-p", "OOMPolicy=kill",
		"-p", "CPUQuota=100%", "-p", "TasksMax=16", "-p", "LimitCORE=0",
		"-p", "MemoryDenyWriteExecute=yes", "-p", "NoNewPrivileges=yes", "-p", "LockPersonality=yes",
		"-p", "SystemCallArchitectures=native", "-p", "RestrictSUIDSGID=yes",
		"-p", "SystemCallFilter=~@keyring @reboot @swap @module @clock @debug @obsolete io_uring_setup io_uring_enter io_uring_register",
		"--", bwrap, "--unshare-all", "--unshare-user", "--disable-userns", "--assert-userns-disabled",
		"--cap-drop", "ALL", "--clearenv", "--setenv", "GOMAXPROCS", "1", "--setenv", "GOMEMLIMIT", "48MiB",
		"--new-session", "--die-with-parent", "--ro-bind", runner, "/worker", "--remount-ro", "/", "--chdir", "/", "--", "/worker",
	}
	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	cmd.Env = []string{"XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR")}
	if addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); addr != "" {
		cmd.Env = append(cmd.Env, "DBUS_SESSION_BUS_ADDRESS="+addr)
	}
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd, nil
}

func (b *Broker) Execute(parent context.Context, code string) (Result, error) {
	if len(code) > wire.MaxCode || strings.TrimSpace(code) == "" {
		return Result{}, errors.New("supply 1 to 8192 bytes of JavaScript")
	}
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	default:
		return Result{}, errors.New("two sandbox jobs are already running")
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	cmd, err := worker(ctx, b.runner)
	if err != nil {
		return Result{}, err
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return Result{}, err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	defer output.Close()
	if err = cmd.Start(); err != nil {
		return Result{}, errors.New("sandbox start failed")
	}
	// systemd-run passes the pipe FDs to another process. Explicitly close them
	// on cancellation rather than waiting for that process to exit.
	stop := context.AfterFunc(ctx, func() { input.Close(); output.Close() })
	defer stop()
	result, exchangeErr := b.exchange(ctx, input, output, code)
	input.Close()
	output.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if exchangeErr != nil && !errors.Is(exchangeErr, wire.ErrFrame) {
		return Result{}, exchangeErr
	}
	if waitErr != nil {
		if cmd.ProcessState != nil {
			return Result{}, fmt.Errorf("sandbox stopped (exit %d), check isolation or resource limits", cmd.ProcessState.ExitCode())
		}
		return Result{}, errors.New("sandbox stopped")
	}
	return result, exchangeErr
}

func (b *Broker) exchange(ctx context.Context, input io.Writer, output io.Reader, code string) (Result, error) {
	if err := wire.Write(input, "run", code); err != nil {
		return Result{}, wire.ErrFrame
	}
	r := bufio.NewReaderSize(output, wire.MaxFrame)
	var result Result
	total := 0
	for {
		frame, err := wire.Read(r)
		if err != nil {
			return Result{}, err
		}
		switch frame.Op {
		case "done":
			if len(frame.Data) > wire.MaxResult || !shallow(frame.Data) {
				return Result{}, errors.New("result exceeds 16 KiB or nesting limit")
			}
			result.Value = frame.Data
			return result, nil
		case "error":
			var s string
			if wire.Strict(frame.Data, &s) == nil {
				switch s {
				case "result exceeds 16 KiB", "execution timed out", "JavaScript failed or promise did not settle",
					"invalid JavaScript or runtime error", "return a JSON value", "expected a function such as () => wa.chats()":
					return Result{}, errors.New(s)
				}
			}
			return Result{}, errors.New("execution failed")
		case "chats", "contacts", "messages", "search", "context", "attachments", "receipts", "group", "poll", "transcript":
			result.Queries++
			if result.Queries > wire.MaxQueries {
				return Result{}, errors.New("query limit exceeded (32)")
			}
			if len(frame.Data) > wire.MaxArgs || !bytes.HasPrefix(bytes.TrimSpace(frame.Data), []byte("{")) || !shallow(frame.Data) {
				return Result{}, errors.New("invalid or oversized query")
			}
			data, n, err := b.reader.Query(ctx, frame.Op, frame.Data)
			if err != nil {
				return Result{}, err
			}
			total += len(data)
			result.Rows += n
			if result.Rows > wire.MaxRows || total > wire.MaxBytes {
				return Result{}, errors.New("intermediate data limit exceeded (500 rows or 512 KiB)")
			}
			if err = wire.Write(input, "result", data); err != nil {
				return Result{}, errors.New("query page too large, reduce limit")
			}
		default:
			return Result{}, errors.New("unauthorized method")
		}
	}
}

func shallow(data []byte) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	for level := 0; ; {
		t, err := d.Token()
		if err == io.EOF {
			return level == 0
		}
		if err != nil {
			return false
		}
		if c, ok := t.(json.Delim); ok {
			if c == '{' || c == '[' {
				level++
			} else {
				level--
			}
			if level > 32 {
				return false
			}
		}
	}
}
