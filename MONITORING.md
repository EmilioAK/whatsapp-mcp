# WhatsApp monitoring

## VPS checks

NixOS runs `wa-watch.service` once a minute via `wa-watch.timer`. A path unit also wakes the check on WhatsApp connection state changes. The `health` tool reads the latest report even when account access is unavailable. The report expires after 150 seconds. No query or probe returns WhatsApp content.

| Signal | How the check works |
| --- | --- |
| WhatsApp | Inspect the live transport, login state, keepalive and permanent disconnect events. |
| Synchronization | Detect a failed index transaction. A quiet inbox does not trigger an alert. |
| Database | Verify the paired device matches the active index, check the search index exists and open a read-only snapshot. |
| MCP and Code Mode | Discover the live tools and evaluate a constant in the sandbox. A busy sandbox gets another chance on the next check. |
| Tunnel | Check the local OpenAI client’s readiness, startup probe and age of the last successful poll. |
| Storage | Warn below 2 GiB free on the WhatsApp index filesystem. |
| Event delivery | Check the local notification service, pending events and subscription count. |
| Scheduled sends | Count missed, failed or uncertain jobs and flag an unavailable outbox. |
| Voice transcription | Report aggregate counts and any login, model, quota or worker issue. |
| Software | Report the installed MCP, whatsmeow and tunnel client versions for maintenance review. |

Services have crash recovery through systemd. Three consecutive failing checks spanning at least 115 seconds can request a restart of a running component. Each component has a separate 15-minute cooldown. A logout, deliberate pause or failed index write cannot trigger automatic re-pairing. Check `phone.phase` and `reasons` first. The monitor cannot prove that every message has arrived. A transport that looks connected but silently omits events may require comparison with the phone.

## Health events

A separate `wa-events` service handles [MCP Events](https://developers.openai.com/plugins/build/mcp-events) for the private tunnel. It has no WhatsApp keys or message archive access. The `whatsapp.health_changed` event contains only `state` (down or recovered), a random incident identifier and reason codes. The callback must use HTTPS on a public ChatGPT or OpenAI host. The service verifies the signed callback challenge, rejects redirects, remembers subscriptions across restarts and retries transient failures with the same event ID. The event service stores subscription credentials under `/var/lib/wa-events` with private file permissions. Do not copy this directory into source control or print the file.

Explicit logout, pairing required, index failure and low disk space trigger the outage transition on detection. Other failures have a 65-second grace period. Recovery closes the incident. Pausing healthy account access is a separate state. The health report and alert subscription remain available during that pause. Event delivery needs a verified subscription and connectivity from the VPS to OpenAI. A separate [scheduled check](https://help.openai.com/en/articles/10291617-scheduled-tasks-in-chatgpt) running in the cloud covers failures that prevent the machine itself from reaching ChatGPT.

## Message watches

Run `./scripts/check-push` for a connected, unpaused device. It checks private socket permissions, MCP 2.0 discovery and validation, without creating a watch or sending a test notification. `./scripts/check-service` also checks the previous MCP discovery protocol. The private control page displays aggregate watch and batch counts. Pausing stops new intake, notifications and reads while preserving existing unexpired work. Health checks continue.

| Health field | Interpretation |
| --- | --- |
| `events.subscriptions` | Active outage subscriptions only. A message watch cannot hide a missing outage subscription. |
| `phone.messagePush.inboxWatches` | Whole-inbox leases. Expect one when Dot is subscribed once. Zero means no active whole-inbox lease. More than one may cause duplicate triage. Check for a pause separately. |
| `events.messageSubscriptions` and `phone.messagePush.watches` | Unexpired message leases at the callback worker and device. Allow a minute after changes for reconciliation. Subtract `consumedOneShots` to count watches still accepting messages. |
| `events.messageDeliveryReady` | The event worker reconciled with the device's private socket. This does not test the external callback. |
| `phone.messagePush.pendingMessages` and `oldestPendingSeconds` | Outstanding references and age. An hourly digest may wait for the next hour. A busy chat may wait up to the rate limit. |
| `acceptedBatches` and `acceptedUnreadBatches` under `phone.messagePush` | Retained callbacks acknowledged by the receiver and the subset without a batch read. Neither proves a user notification. |
| `retryingBatches`, `failedBatches` and `expiredMessagesTotal` under `phone.messagePush` | Repeated attempts, retained terminal failures and stale undelivered references removed by cleanup. The expiry counter persists for that archive. |
| `events.lastMessageDelivery` and `lastMessageFailure` | Last acceptance and last failed attempt or lost device scope. Missing timestamps mean no such observation has been recorded. |

For `message_push_unavailable`, check `wa-sync.socket`, `wa-sync.service` and `wa-events.service`. A task with accepted, unread batches may need a plugin rescan or a check of its tool permissions. See [delivery behavior](PUSH.md). Keep registry contents and URLs out of logs.

Run `./scripts/check-inbox` to test the complete 30-second burst path separately. It uses a synthetic muted, archived chat and an in-memory receiver. It verifies the signature, pagination, cancellation and access refusal through MCP. No live subscription is involved. `./scripts/tunnel-status` counts remote event discovery, subscription and cancellation requests since tunnel startup. HTTP transport counts alone do not prove a successful subscription.

## Dot tasks

The personal workspace has three independent checks, configured on 16 December 2026.

| Name | Trigger | Purpose |
| --- | --- | --- |
| WhatsApp outage alerts | Verified subscription to `whatsapp.health_changed` | Report a persistent outage and its recovery, once per incident and state. |
| WhatsApp availability | Hourly, on the hour | Call `health` through the plugin, retry a failed check once and report persistent failure or recovery. This covers loss of the VPS itself. Two checks with zero subscriptions also flag loss of the outage alerts. |
| WhatsApp maintenance | Mondays at 09:00 Europe/Amsterdam | Compare installed versions with [whatsmeow](https://proxy.golang.org/go.mau.fi/whatsmeow/@latest) and [the OpenAI tunnel client](https://github.com/openai/tunnel-client/releases/latest). Suggest changes worth reviewing. |

The tasks use operational metadata. They have no instructions to inspect messages, install updates or change WhatsApp. The scheduled checks are separate from the local service. The hourly task is asked to suppress alerts already sent by the event task. Cross-task deduplication depends on Dot's available context. Local incident tracking and signing are tested separately.

## Operator checks

From the project directory on the VPS run

```bash
./scripts/monitor-status
./scripts/tunnel-status
systemctl list-timers wa-watch
sudo journalctl -u wa-watch.service -u wa-events.service --since today --no-pager
```

The status helper checks the timer and path unit, reads the MCP health report and separately checks the active subscription count. A healthy local report alone does not confirm that Dot has an active subscription or that push notifications reach your phone. The per-minute sandbox probe may appear as an execution with zero queries and zero rows in the local journal. It does not go through the OpenAI tunnel.

For a stale report inspect `systemctl status wa-watch.timer wa-watch.path wa-watch.service`. For pairing or logout use [the private device controls](DEPLOYMENT.md). For a tunnel failure check that the runtime key is still valid and the personal workspace still has access. A revoked credential requires the owner's sign-in. Never reset a working device just to test alerts.


## Queue issues

For `scheduled_message_needs_review`, inspect `list_schedules`. Check the phone for unconfirmed sends before editing or cancelling a job. A failure stops that schedule. Other schedules can still run.

The health report includes `phone.voicePending`, `voiceComplete`, `voiceUnavailable` and `voiceIssue` when nonzero. An individual expired or silent clip is counted without triggering a service incident. For `voice_login_required`, sign in to the standalone Codex CLI as the VPS owner. A model or account limit delays new work. No alternate billed API is used. Check `systemctl status wa-voice.socket` and the aggregate counters after recovery. No voice note, transcript, filename or recipient is sent in the health event.
