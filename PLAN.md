# WhatsApp MCP architecture

## 1 · Local execution and isolation — implemented

The current executable supports stdio and an inherited systemd Unix socket. Only the broker can query the in-memory fixture. Each execute call creates one worker, carries out up to 32 individual reads, returns a single bounded result and destroys that worker.

```text
MCP client ── stdio or Unix socket ──► wa-demo
                           │
                           ├── parameterized SELECTs ──► live snapshot or synthetic fixture
                           │
                           └── bounded JSON pipes ◄──► one wa-sandbox process
                                                       └── goja + bounded read methods
```

**Execution boundary.** The broker starts a transient user unit with [systemd-run](https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html). The source is passed over a pipe, never in the command line. [Bubblewrap](https://github.com/containers/bubblewrap) supplies separate user, PID, network, mount, IPC and UTS namespaces. It drops capabilities, prevents nested user namespaces and sets a read-only root containing just the static worker. The worker checks its root and environment before accepting input.

**Kernel restrictions.** The worker applies an x86-64 [seccomp](https://man7.org/linux/man-pages/man2/seccomp.2.html) allowlist synchronized across its Go threads. The filter allows Go runtime operations, existing pipe I/O and same-process thread creation. It denies file opens, socket creation, executable launches and new processes. The worker tests file reads, creation, and internet and Unix socket creation before every call. If any check fails it exits. There is no fallback to executing user code in the broker.

**Database boundary.** One private JavaScript closure translates the read methods to JSON. The broker rechecks operation names, arguments, allowed filters, page sizes, return size and cumulative budgets even if a worker sends hand-written protocol frames. It opens a query-only SQLite handle. In live mode the separate linked-device daemon owns the writer. The script never gets a path, raw SQL endpoint, Go object or WhatsApp key.

| Enforced at | Starting limits |
|---|---|
| MCP and broker | 8 KiB source, two simultaneous workers per broker, four-second total deadline |
| JavaScript | 1.5-second interrupt, 256 stack frames, no host timers, no source map loading |
| Linux unit | Three-second runtime, one CPU worth of quota, 96 MiB memory, no swap, 16 tasks |
| Query protocol | 4 KiB arguments, 32 reads, 500 delivered rows, 512 KiB cumulative query data, 128 KiB per frame |
| Tool answer | 16 KiB JSON value and at most 32 levels of nesting, plus MCP and result metadata |

The service manager's [runtime limit](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html) remains active when JavaScript execution is blocked in a native call. The [memory cgroup](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html) provides a hard stop independently of the Go heap target.

**Residual risk.** The sandbox shares the host kernel. The prototype passed the tests described in the test record. It has not undergone an independent security audit. An authorized script can return anything it is permitted to read, including private text. A response size cap cannot prevent repeated extraction. Message content can also influence the model after a result is returned. Keep the fixture in place until the next two stages pass.


## 2 · Private tunnel

The [NixOS deployment](DEPLOYMENT.md) separates the tunnel, broker, event and device accounts. OpenAI's tunnel client accepts commands from the configured personal organization and workspace. It connects to a private systemd socket. Only the tunnel account can use this socket without root privileges. The MCP broker has no external network. The tunnel can forward both read and write calls. It does not expose the pairing interface.

## 3 · Live reads

The broker checks the linked device state and obtains a per-connection epoch from the private bridge socket. It opens a read-only transaction on the matching SQLite WAL database and checks its owner. All JavaScript queries in a single call see that snapshot. Before returning a result the broker checks that the same device and epoch remain active. Pause, disconnect and logout invalidate the epoch. Two simultaneous sandboxes share the available slots. Unlinked devices cannot provide a live result. No fixture fallback is enabled.

The linked device processes history batches, incoming messages, companion activity, edits, revocations and deletion events. Duplicate history rows share a chat and WhatsApp message ID. The index maintains SQLite FTS5 using triggers. Tombstones prevent replay of a deleted message. Contact and group names are best effort. History and live events can arrive out of order. An incomplete sync, a phone number alias change or a missed removal event can leave incomplete, duplicate or stale records. The VPS stores a decrypted index and separate private device credentials. Both persist across NixOS upgrades.

## 4 · Actions

Each write tool sends a single validated command to wa-sync. It resolves a local chat ID, checks the message belongs to that chat and constructs the WhatsApp request. For a new direct message it can instead use an exact international number. JavaScript has no write method. The tool is marked destructive and open-world for ChatGPT. The server relies on the private tunnel and ChatGPT's tool permission settings for authorization. There is no per-user database, custom OAuth server or independent phone confirmation for individual actions.

## 5 · Operations

Review [service checks and shutdown](DEPLOYMENT.md) and [test results](TESTS.md). A NixOS rollback alone does not revoke a linked device or erase its archive. Pause access before changing tunnel membership or testing another account.


## 6 · Enrichment and queues

The [live tool guide](FEATURES.md) covers the additional reads and isolated write paths. Attachment context is resolved from current labels and chat-local neighbors at query time. Voice notes have a separate searchable transcript keyed to the source record. Explicit foreign keys and FTS triggers remove both on deletion. The broker cannot request arbitrary Codex runs or read file paths.

The voice consumer claims eligible rows atomically. The device verifies bytes and the original media digest before sending audio and its type through the private Unix socket. A fresh Codex app-server process runs one ephemeral turn using [the app-server protocol](https://developers.openai.com/codex/app-server/). Only the final answer of a successful matching turn can enter the index. The device rechecks visibility and epoch while processing and again on commit.

The outbox stores encrypted file data and schedule content separately from the query-only index. A dispatch claim is committed before the first send attempt. Duplicate live jobs are checked with a private keyed fingerprint. The queue checks pause, account, destination and lateness again after uploading. Missed and uncertain jobs require review.

## 7 · Message events

One `inbox` subscription includes direct and group messages regardless of mute or archive state. The device stores an opaque chat ID for each fast burst and uses one shared group queue for the remaining ten-minute digests. The next local deadline is the earliest across the queues. Each fast chat has its own delivery budget. A pending retry prevents reordering in its queue while other queues continue. The event worker sees only the batch ID, timestamp, count and attempt. The authenticated reader resolves current chat flags and bounded context. Dot decides what matters.

For an explicit [watch](PUSH.md), the device process inserts a reference in the same SQLite transaction as the first eligible inbound record. An in-process wake after commit releases the delivery worker's local wait. The queue retains only references and delivery state. The original archive remains the source for edits and deletions. The worker seals a batch when its timer or match is due, freezes its count, and leases an attempt. A bounded retry has the same body and event ID.

The callback worker owns separate private health and message registries. It can use the dedicated systemd Unix socket for validation, registration, reconciliation and delivery metadata. The broker reads a batch over the existing device bridge and checks that its lease still exists in the callback registry. The JavaScript sandbox has no new API or direct socket. The backend treats the personal tunnel as a single principal.

The WhatsApp account supplies live events. The OpenAI tunnel still maintains its normal outbound transport and the local health monitor runs independently. No agent needs to poll chat history for message watches.
