# Code Mode test record

## December 17, 2026 · 0.7.0

`WA_TEST_MEMORY=1 ./scripts/check` passed Go module verification, vet, 62 top-level tests and 53 subtests. The optional external voice API fixture test skipped because its audio clips were absent. All ten tested command and internal packages passed the race detector. The NixOS package tests passed.

- New synthetic tests covered muted and archived direct and group chats, changes during a pending burst, mentions, same-chat quotes, unrelated groups, overlapping watch scopes, digest boundaries, per-chat budgets and retries. They also checked that a lock or deletion cuts off access. Captions and existing voice transcripts stayed bounded and their continuation tokens respected revisions.
- An upgrade test reopened a 0.6 lease twice and verified that an outstanding retry retained its batch identity, count and attempt number. The live migration was rehearsed on a protected copy, including private routing checks after simulated mute, archive and lock changes. The live index passed integrity and foreign-key checks after activation. The temporary backup was removed.
- `./scripts/check-inbox` exercised registration, real-time batching and a signed callback for seven synthetic messages in a muted and archived chat. Two runs delivered one notice each after 30.05 and 30.01 seconds. The MCP client read six items and then one. Reads failed after cancellation. No real messages went to the test receiver.
- NixOS generation 16 is active and selected for boot. `./scripts/check-service --features` and `./scripts/check-push` passed. The actual plugin returned healthy 0.7.0 status and ran a constant read with zero rows. The transport temporarily missed keepalives and recovered without a service restart. The independent outage subscription survived the change.

After the plugin refresh, ChatGPT discovered the new tools and events. On 17 December the server verified the signed callback for one whole-inbox subscription. Both the local and remote health reports showed `phone.messagePush.inboxWatches` equal to 1. See [message watches](PUSH.md#start-continuous-inbox-triage) for delivery and read checks.

## December 17, 2026 · 0.6.0

`WA_TEST_MEMORY=1 ./scripts/check` passed module verification, Go vet, 57 top-level tests and 48 subtests, including the Linux sandbox and its memory cap. The optional external voice API fixture test `TestSyntheticCodex` skipped because its audio clips were absent. The race detector passed all ten tested command and internal packages. The NixOS package checks passed.

- Synthetic device events covered all five modes, exact timer boundaries, budget limits, overlapping digests, restart, transaction rollback, duplicate inserts, retry identity, transient and terminal responses, missed timers and offline sync.
- Pagination tests covered multiple pages, Unicode continuations and rejected cross-batch cursors. The reader refused a cancelled lease and an epoch change between access checks. The index tests covered edits, revocations, deletion, archived, muted and restricted chats, pause, expiry and unchanged read receipts.
- A simulated HTTPS receiver checked the challenge, repeated subscriptions, key rotation, signed delivery, redaction, cancellation, health isolation and device replacement. Test callbacks never went to a remote endpoint.
- An in-memory rehearsal on a protected index copy applied the schema twice. SQLite integrity and foreign-key checks passed before and after deployment. The temporary copy was removed.
- The running NixOS system and boot profile both use generation 15. `./scripts/check-service --features` and `./scripts/check-push` passed. Read-only validation against the linked device accepted eligible DM, group, quoted-reply and digest scopes and rejected unauthorized scope combinations. These probes left the queue unchanged.
- The tunnel reconnected after activation. After an initial connection error, ChatGPT's plugin returned a successful constant expression and a healthy 0.6.0 report, with the original outage subscription intact. The release started with no message watches. A live message callback and Dot read still require a user-selected watch.

See [message watches](PUSH.md) for user testing and [monitoring](MONITORING.md) to distinguish callback acceptance from a subsequent read.

## December 16, 2026 · 0.5.0

`WA_TEST_MEMORY=1 ./scripts/check` passed module verification, Go vet and 42 top-level tests, including the Linux sandbox and memory checks. Counting subtests gives 80 passing entries. The Go race detector passed all nine tested command and internal packages. The Chromium attachment-card test verified three chunks and a filename, and rejected a corrupt file.

The ChatGPT smoke test exercised the refreshed green plugin. Its details showed four read and four write tools. ChatGPT read an empty schedule list, queried a document and confirmed that the group and transcript methods were present. It staged a 52-byte synthetic text upload and returned the expected SHA-256 prefix. No recipient was supplied. The VPS login session was closed after testing.

The installed Codex connector found a spreadsheet by a case-insensitive filename fragment and by words in its surrounding conversation. It read group roles and a real delivery or read receipt. A word selected entirely inside the sandbox found the source voice note via `wa.search`. A separate read checked the transcript preview and the boundary between two pages using a short overlap. These checks returned only booleans and counts. No filenames, names, transcript text or search terms left the sandbox in the results.

The pinned `codex-transcribe` 0.2.0 client passed its 15 Python tests. The live synthetic voice test used Dutch Ogg/Opus speech, English MP3, an attempted spoken instruction and silence. All four passed. The private production socket passed both the `--check` probe and a separate Ogg/Opus keyword check run as the device user. The live backlog reached three concurrent workers. Each successful voice recording was stored against its own source message.

The automated tests use fake WhatsApp sends, simulated dates and a temporary queue. They cover concurrent claims, pausing during an upload, missed deadlines, crash recovery, uncertain sends, recurring month ends, leap days, daylight saving transitions, scoped attachment expiry, group permissions, polls, deletion, transient failures, simultaneous voice processing and a real isolated JavaScript run over synthetic live-schema data. No message, vote or group change was sent to a real contact. There was no live scheduled job.

The recovery tests include multiple messages with identical timestamps, a second chat interleaved at the same time and a file with no later message to use as an anchor. The search tests verify that a nearby voice transcript can identify a document, while a filename-only query stays restricted to the filename. Deleting the note removes that match.

After activation, `./scripts/check-service --features` passed every probe, including the transcript match in attachment search. Checks through the tunnel returned a healthy status and the same match. The local MCP socket listed all eight tools. An empty group target, an edit without a schedule ID and an invalid WhatsApp action all reached the expected validators and were rejected. The schedule list remained empty. The running NixOS generation matched the persistent system profile.

### Historical coverage at the end of testing

The VPS transcribed the confirmed voice notes. Some older audio and document records lacked usable metadata. Bulk history requests were stopped after the phone showed repeated sync notifications. No automatic history recovery job was installed. New messages continue to sync normally. Individual requests for older file info can still trigger a phone sync.

## Earlier linked-device build

On 16 December 2026 the VPS passed `scripts/check`, including module verification, Go vet, the live tool schema, archive tests, fake WhatsApp client and host sandbox tests. The NixOS generation was built, dry-activated and switched successfully. Device credentials were inaccessible to the broker. Requests to the pairing page from the broker UID returned HTTP 403. The owner session passed cookie, origin, pause and resume checks.

The simulated client exercised 22 distinct actions. Invalid recipient, wrong-chat message ID, edit of a received message and conflicting targets were rejected. The index test covered overlapping history, snapshot isolation during a write, reply references, sender labels, expiry flags, locked chats, deletion replay and FTS. Before pairing, both the local socket and the installed ChatGPT plugin returned a locked result. No WhatsApp write was made to test the deployment.

### Linked account through ChatGPT

The initial sync indexed direct and group chats. A new live message increased the count. The SQLite quick check passed and the linked device persisted.

The installed connector returned `source=whatsapp` for two counts-only tests. The first sampled five chats and read the last message from each. The second performed 24 internal queries in one MCP call. It sampled ten direct chats and ten groups, ran a text search and checked the anchor in a context window. All 20 selected chats returned rows. The only output to ChatGPT was aggregate data. A local call with an invalid action name reached the device service and was rejected by the validator.

### New WhatsApp plugin

ChatGPT showed the green plugin icon and separated read and write tools. A single tool call paged through chats and looked up a contact, returning only aggregate results. The legacy plugin remained connected to the same account.

After the NixOS update, the saved device reconnected without a QR scan. Lookups by phone are available for known numbers. Historical coverage depends on the sync WhatsApp supplied. The count includes media labels. The initial test covered metadata. Later file verification is recorded below. Complete history and delivery of a real outbound message remain unverified.

## Historical synthetic benchmark

The original test ran on the personal VPS on 16 December 2026 with **100,014 synthetic messages**. No WhatsApp account was paired. No personal messages were used.

## Attachment and monitoring tests on 16 December 2026

The 0.4.0 service passed the Nix build tests and the full host `scripts/check` run, including Go vet and sandbox integration. The live socket test verified all four tools. The running generation matched the persistent system profile. ChatGPT refreshed tools and requested the attachment UI over the private tunnel.

- A document indexed before file support was recovered with a linked-device history request. The operator helper saved the original with private permissions and checked its size and SHA-256. The workbook passed the ZIP integrity check and had a valid workbook manifest.
- The green ChatGPT app called `download_attachment` in info mode and rendered a file card. Clicking **Download** requested the bytes through the tunnel and prompted for the download in ChatGPT. The file Chrome saved matched the local MCP download byte for byte. The temporary browser profile was removed.
- `scripts/check-attachment-ui` exercised a three-chunk synthetic file in Chromium, verified the filename and exact bytes handed to the host, then checked rejection of corrupted content. The [Go tests](internal/phone/media_test.go) cover history replay, encryption and key permissions, wrong-chat and range checks, pagination, tampering, view-once exclusion and deletion. Retrieval of every historical file or media type is not guaranteed.
- The live outage subscription passed the signed delivery challenge and persisted across service restarts. Dot's one-time cloud health call found one subscription. Dot confirmed a separate hourly cloud availability check and a Monday maintenance check. Their future scheduled executions were not observed.
- During the switch the tunnel experienced repeated polling timeouts and WhatsApp reported a missed keepalive. The monitor requested a tunnel restart after repeated failures. One down event and one recovery event reached Dot. The integration returned to healthy without pairing again. The test did not interrupt the entire VPS or verify a push notification on a phone.

## ChatGPT through the private tunnel

The personal ChatGPT workspace connected to **WhatsApp Demo**. OpenAI accepted one `server/discover` response, one `tools/list` response and three `tools/call` responses. Each prompt produced exactly one successful `execute` call. The results in ChatGPT matched the fixture and the query and row counts logged by the broker.

| Test | Result in ChatGPT | Internal reads | Rows read | Tunnel client time |
|---|---|---:|---:|---:|
| Find “spare keys” and resolve the sender | Dana, message 12, “Can you bring the spare keys?” | 2 | 51 | 283 ms |
| Check recent direct chats, ignoring reactions | Sam, message 7 and Dana, message 12 | 5 | 12 | 302 ms |
| Search incoming direct messages for Tikkie or betaalverzoek, group by UTC date and fetch context | 135 hits over 3 pages. Only chat `c1` matched on two dates, 10 and 15 December. Context IDs were 6, 7 and 13. | 4 | 138 | 286 ms |

Times are successive differences in the tunnel client's cumulative `poll_to_response` metric for accepted `tools/call` replies. They include the local sandbox and response delivery. They exclude the model's thinking, answer generation and time before the client fetched the request. The three calls took 1,105 ms in total measured from OpenAI queue entry to response delivery. This is a sample of three calls with no comparison against a multi-call implementation.

Rows count data read by the sandbox. The worker returns the script's selected result to ChatGPT. The payment answer showed summary fields and IDs. The VPS logs record counts only, so they cannot establish the exact contents of the returned payload.

## Local sandbox tests

The local integration client used the Go MCP SDK over stdio on Linux 6.18.67 x86-64, systemd 262.2, Bubblewrap 0.13.1 and Go 1.27.4. These tests ran without the tunnel or a remote model.

### Results

Both the local Go build and the Nix package passed the suite, including the optional memory-limit test. The test log for each run records 33 passing Go tests and subtests counting the parent test groups. Module verification and Go vet passed.

| Check | Observed outcome |
|---|---|
| MCP discovery | One read-only tool named `execute` |
| Inbox | One MCP call, five reads, eight rows delivered to worker, two candidates, Sam and Dana |
| Payment search | One MCP call, four reads, 135 search hits and three context rows, one chat with two matching dates |
| Isolation | No Node or browser host bindings. A global set by one script was absent in the next |
| Kernel checks | Each worker started only after file reads, file creation, internet sockets and Unix sockets were denied |
| Data boundary | SQLite rejected a delete. The broker rejected fabricated send and SQL frames, invalid shapes, unknown fields, excessive nesting and excessive sizes |
| Budgets | Rejected too much source, output, intermediate data, rows and calls. The broker test also verified the two-slot gate |
| Interpreter timeout | Infinite loop stopped. An unresolved promise failed without waiting for a network event |
| Independent deadline | A worker waiting on an empty pipe was terminated in 3.07 s and 3.16 s on the two runs |
| Memory pressure | A bounded 128 MiB attempted allocation was terminated. A separate unit probe reported an OOM kill at 96 MiB with zero swap. The next call succeeded |
| Message instructions | The test message containing instructions was returned as inert text. Model behavior with untrusted messages still needs an end-to-end test |
| Missing launcher | The broker rejected the call when it could not find isolation tooling |

An additional inspection of a running test unit found 100,663,296 bytes in `memory.max`, zero in `memory.swap.max`, 16 in `pids.max`, and `100000 100000` in `cpu.max`. The transient unit reported a three-second maximum runtime, no new privileges and the writable/executable memory restriction.

### Latency

Each row measures 20 sequential MCP calls with an already initialized database and a fresh sandbox per call. Times cover local MCP transport, worker launch, queries, serialization, and worker teardown. They exclude startup of the server and database, model generation, the OpenAI tunnel and a live phone.

| Build and query | Median | 95th percentile |
|---|---:|---:|
| Go, inbox | 72.3 ms | 107.4 ms |
| Go, payment search | 81.2 ms | 108.4 ms |
| Nix, inbox | 127.8 ms | 229.0 ms |
| Nix, payment search | 161.0 ms | 263.3 ms |

These are separate short runs on a shared VPS. They show order of magnitude and variation. They cannot establish a performance difference between packaging methods or predict ChatGPT response times. There was no live comparison against native ChatGPT tools.

## Reproduce

On the paired VPS, `./scripts/check-service --features` checks the current plugin schema, filename lookup, chat filters, transcript search, message context and the schedule list. It returns counts and booleans. A check that lacks a suitable recent file or transcript reports `no sample`. The probe does not upload files or change WhatsApp. `./scripts/check-transcription` separately checks the worker login and model without processing a recording.

From the project directory, run the following in a normal login session. The last two commands exercise the Nix-built binaries with the same test client.

```sh
WA_TEST_MEMORY=1 WA_MEASURE=1 ./scripts/check
package=$(nix-build --no-out-link)
WA_DEMO_BIN="$package/bin/wa-demo" WA_TEST_MEMORY=1 WA_MEASURE=1 CGO_ENABLED=0 \
  nix shell nixpkgs#go -c go test -trimpath -count=1 -v ./...
```

See [the integration tests](integration/mcp_test.go), [broker tests](internal/broker/broker_test.go) and [query tests](internal/archive/query_test.go) for the assertions.
