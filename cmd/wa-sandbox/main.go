// A single-use interpreter. This binary must be started by the broker inside
// bubblewrap. It never imports SQLite, MCP, WhatsApp, or the database package.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
	"golang.org/x/sys/unix"

	"example.local/whatsapp-mcp/internal/wire"
)

func main() {
	// Fail closed on an accidental invocation outside the minimal mount.
	files, err := os.ReadDir("/")
	if err != nil || len(files) != 1 || files[0].Name() != "worker" {
		os.Exit(41)
	}
	for _, e := range os.Environ() {
		if e != "GOMAXPROCS=1" && e != "GOMEMLIMIT=48MiB" && e != "PWD=/" {
			os.Exit(42)
		}
	}
	if err = lockDown(); err != nil {
		os.Exit(43)
	}
	// Check kernel enforcement before allowing any code through, even for probes.
	if _, e := unix.Open("/worker", unix.O_RDONLY, 0); !errors.Is(e, unix.EPERM) {
		os.Exit(44)
	}
	if _, e := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0); !errors.Is(e, unix.EPERM) {
		os.Exit(45)
	}
	if _, e := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0); !errors.Is(e, unix.EPERM) {
		os.Exit(46)
	}
	if _, e := unix.Open("/test", unix.O_WRONLY|unix.O_CREAT, 0600); !errors.Is(e, unix.EPERM) {
		os.Exit(47)
	}
	in := bufio.NewReaderSize(os.Stdin, wire.MaxFrame)
	frame, err := wire.Read(in)
	var source string
	if err != nil || frame.Op != "run" || wire.Strict(frame.Data, &source) != nil || len(source) > wire.MaxCode {
		os.Exit(48)
	}
	value, problem := evaluate(in, source)
	if problem != "" {
		_ = wire.Write(os.Stdout, "error", problem)
		return
	}
	if wire.Write(os.Stdout, "done", json.RawMessage(value)) != nil {
		os.Exit(49)
	}
}

// The only native callback accepts and returns JSON strings. Never export Go
// objects into the VM. Native callback failures abort the whole request.
func evaluate(in *bufio.Reader, source string) (string, string) {
	vm := goja.New()
	vm.SetMaxCallStackSize(256)
	vm.SetParserOptions(parser.WithDisableSourceMaps)
	timer := time.AfterFunc(1500*time.Millisecond, func() { vm.Interrupt("timeout") })
	defer timer.Stop()
	callback := func(call goja.FunctionCall) goja.Value {
		op, args := call.Argument(0).String(), call.Argument(1).String()
		if len(args) > wire.MaxArgs || wire.Write(os.Stdout, op, json.RawMessage(args)) != nil {
			os.Exit(50)
		}
		frame, err := wire.Read(in)
		if err != nil || frame.Op != "result" {
			os.Exit(51)
		}
		return vm.ToValue(string(frame.Data))
	}
	// Capture JSON functions and the callback in a private closure before any
	// untrusted source is evaluated. Promise jobs settle synchronously in goja.
	factory, err := vm.RunString(`(host => {
  const parse = JSON.parse, stringify = JSON.stringify;
  const method = name => (params = {}) => parse(host(name, stringify(params)));
  const api = Object.freeze({
   chats: method("chats"), contacts: method("contacts"), messages: method("messages"),
   search: method("search"), context: method("context"),
   attachments: method("attachments"), group: method("group"),
   receipts: method("receipts"), poll: method("poll"), transcript: method("transcript")
  });
  Object.defineProperty(globalThis,"wa",{value:api});
  return async fn => stringify(await fn(api));
 })`)
	if err != nil {
		return "", "initialization failed"
	}
	setup, _ := goja.AssertFunction(factory)
	run, err := setup(goja.Undefined(), vm.ToValue(callback))
	if err != nil {
		return "", "initialization failed"
	}
	fn, err := vm.RunString("\"use strict\"; (\n" + source + "\n)")
	if err != nil {
		return "", problemFor(err)
	}
	if _, ok := goja.AssertFunction(fn); !ok {
		return "", "expected a function such as () => wa.chats()"
	}
	invoke, _ := goja.AssertFunction(run)
	result, err := invoke(goja.Undefined(), fn)
	if err != nil {
		return "", problemFor(err)
	}
	promise, ok := result.Export().(*goja.Promise)
	if !ok || promise.State() != goja.PromiseStateFulfilled {
		return "", "JavaScript failed or promise did not settle"
	}
	if goja.IsUndefined(promise.Result()) {
		return "", "return a JSON value"
	}
	data := promise.Result().String()
	if len(data) > wire.MaxResult {
		return "", "result exceeds 16 KiB"
	}
	if strings.TrimSpace(data) == "" || !json.Valid([]byte(data)) {
		return "", "invalid JSON result"
	}
	return data, ""
}

func problemFor(err error) string {
	var interrupt *goja.InterruptedError
	if errors.As(err, &interrupt) {
		return "execution timed out"
	}
	return "invalid JavaScript or runtime error"
}
