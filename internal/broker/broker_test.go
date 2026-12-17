package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.local/whatsapp-mcp/internal/wire"
)

type fake struct {
	rows  int
	data  json.RawMessage
	calls int
}

func (f *fake) Query(context.Context, string, []byte) (json.RawMessage, int, error) {
	f.calls++
	return f.data, f.rows, nil
}

func TestRejectUntrustedWorkerFrames(t *testing.T) {
	for _, test := range []struct{ name, reply string }{
		{"send", `{"op":"send","data":{}}`}, {"rawSQL", `{"op":"sql","data":{}}`},
		{"badPayload", `{"op":"messages","data":"x"}`},
		{"unknownField", `{"op":"chats","data":{},"who":"x"}`},
		{"oversized", strings.Repeat("x", wire.MaxFrame+1)},
		{"oversizedArgs", `{"op":"chats","data":{"name":"` + strings.Repeat("s", wire.MaxArgs) + `"}}`},
		{"oversizedResult", `{"op":"done","data":"` + strings.Repeat("s", wire.MaxResult) + `"}`},
		{"deepResult", `{"op":"done","data":` + strings.Repeat("[", 33) + strings.Repeat("]", 33) + "}"},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := new(fake)
			_, err := New(source, "").exchange(t.Context(), io.Discard, strings.NewReader(test.reply+"\n"), "() => 1")
			if err == nil || source.calls > 0 {
				t.Fatal("untrusted request reached reader or returned success")
			}
		})
	}
}

func TestCumulativeBudgets(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		size, rows, expectedCalls int
	}{
		{"queries", 1, 1, 32}, {"rows", 1, 50, 11}, {"bytes", 100000, 1, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream bytes.Buffer
			for i := 0; i < 34; i++ {
				if err := wire.Write(&stream, "chats", struct{}{}); err != nil {
					t.Fatal(err)
				}
			}
			source := &fake{data: json.RawMessage(`"` + strings.Repeat("x", tc.size) + `"`), rows: tc.rows}
			_, err := New(source, "").exchange(t.Context(), io.Discard, &stream, "() => 0")
			if err == nil || !strings.Contains(err.Error(), "limit exceeded") || source.calls != tc.expectedCalls {
				t.Fatalf("%v %d", err, source.calls)
			}
		})
	}
}

func TestMissingIsolationFailsClosed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := New(new(fake), "/missing").Execute(t.Context(), "() => 1")
	if err == nil {
		t.Fatal("unsafe fallback")
	}
}

func TestConcurrencyCap(t *testing.T) {
	b := New(new(fake), "/missing")
	b.slots <- struct{}{}
	b.slots <- struct{}{}
	_, err := b.Execute(t.Context(), "() => 1")
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatal(err)
	}
}

// Leave the pipe open without sending a frame. The interpreter timer never
// starts. Only the outer service manager should end this worker at three seconds.
func TestOuterDeadline(t *testing.T) {
	demo := os.Getenv("WA_DEMO_BIN")
	if demo == "" {
		t.Skip("scripts/check supplies a compiled Linux worker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	cmd, err := worker(ctx, filepath.Join(filepath.Dir(demo), "wa-sandbox"))
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	start := time.Now()
	err = cmd.Run()
	elapsed := time.Since(start)
	if err == nil || ctx.Err() != nil || elapsed < 2800*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("expected the service runtime limit, got %v after %v", err, elapsed)
	}
	t.Logf("blocked worker stopped after %v", elapsed.Round(time.Millisecond))
}
