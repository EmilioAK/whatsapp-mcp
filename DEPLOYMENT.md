# Personal WhatsApp service

## Link and control the device

The user-only pairing page listens on the VPS at `127.0.0.1:17848`. Open it through Codex port forwarding or an SSH local forward as the VPS login user. For example, on a machine with an SSH alias for this VPS, run `ssh -NT -L 17848:127.0.0.1:17848 emilio@YOUR_VPS` and open [private controls](http://127.0.0.1:17848/). Keep this page private. Its QR code links a real device.

Open WhatsApp on your phone, select **Linked devices → Link a device** and scan. The page changes to a sync summary. To stop new MCP reads and actions, press **Pause ChatGPT access**. Pausing persists across restarts and suspends the voice queue and scheduled sends. Device synchronization continues, and any action already submitted may finish. To unlink, remove the VPS device in WhatsApp on the phone. A disconnected device cannot serve its archive through MCP. For a fresh pairing after logout, restart `wa-sync.service` once the phone has revoked the old device.

The service requests a full sync. The phone determines the available history. It indexes direct and group chats without a chat allowlist. It skips view-once and ephemeral messages, suppresses chats marked as locked, sharing-limited or disappearing when recognized, and handles deletion events. WhatsApp does not guarantee every event or historical message reaches a companion. Suppression is conservative and persists in that device's index. Search returns filenames, sizes, media types, captions, titles and available voice transcripts. Use [attachment downloads](README.md#using-chatgpt) for file contents. This is an unofficial [whatsmeow](https://github.com/tulir/whatsmeow) device and [WhatsApp may restrict accounts using unofficial clients](https://faq.whatsapp.com/378279804439436/).

## ChatGPT access

The private [WhatsApp plugin](https://chatgpt.com/settings/plugins-settings) uses the existing **WhatsApp Demo** tunnel. Its supplied PNG icon identifies the new plugin. The legacy plugin is still installed on the same live backend. Both have real action tools. The private pause button controls both connections. The server sends `source: whatsapp` with a successful live read. A cached description mentioning synthetic data can be stale. For future changes, open [ChatGPT plugin settings](https://chatgpt.com/settings/plugins-settings) → **WhatsApp** → **Refresh tools**. In the plugin details, check for [all nine tools](FEATURES.md). ChatGPT retains its existing tool approval policy. See [OpenAI's custom server guide](https://developers.openai.com/api/docs/guides/custom-mcp-server) and [usage examples](README.md).

The trust boundary is the personal tunnel and the VPS. There is no separate per-user OAuth layer or server-side interactive approval. A caller authorized to use this tunnel can invoke all live tools, including downloading, sending and deleting. Keep the organization and workspace private and review action requests in ChatGPT. Never publish or share this plugin with another workspace. Returned data is available to ChatGPT. The SQLite files are ordinary files on the VPS. Treat administrator access, disk images and backups as sensitive.

The event list should include `whatsapp.health_changed` and `whatsapp.messages_ready`. The second one requires a [separate watch](PUSH.md). The server exposes the reader and message event together when `messagePush = true` in `nixos/service.nix`. The private switch also enables the device-side queue. To roll back, cancel the message watches, set the flag to false and rebuild the personal host. Existing health subscriptions continue using their original file. The switch leaves previously stored rows in place. A later re-enable can resume unexpired watches that were never cancelled.

## Attachment privacy

The device service encrypts media keys and download paths in the account index using AES-GCM. Names, titles, types and sizes are searchable. The key stays in `/var/lib/wa-sync/private/media.key`. Preserve it along with the paired device for recovery. Searchable text in the SQLite database remains plaintext. Downloads use a bounded, unlinked temporary file. The device caches one verified file in memory for up to two minutes for subsequent chunks. Each request checks account, connection, pause state, chat and message. Deletion removes the message and its stored descriptor. An existing copy a user already saved is unaffected. No file URLs or raw media keys are sent to ChatGPT. The download card contains static code and asks the service for data only on click.

## Transcription and scheduling

The push-to-talk queue is part of the device-specific SQLite index. The service runs up to three concurrent Codex transcriptions. A separate service per note uses the standalone Codex updater's current binary and the existing login file mounted read-only. The worker has a private temporary directory and cannot use the WhatsApp service or MCP sockets. The [standalone transcription client](https://github.com/EmilioAK/codex-transcribe/tree/389823c90c0d2e62f7a4441300e87773107f7df3) is pinned at 0.2.0 as a hash-checked copy under `nixos/`. Each worker pipes the verified bytes to the client over stdin and accepts JSON output only after success. No audio path is supplied by the caller. The CLI uses OpenAI to process audio. No separate Platform key is supplied to the worker. Speech recognition consumes ChatGPT account usage. See [the workflow](FEATURES.md#voice-notes).

The encrypted outbox lives under `/var/lib/wa-sync/private` and shares the backup requirements of `media.key`. A separate database per linked identity holds staged files and jobs. Timing, attachment size and job status are operational metadata. The recipient, text and filenames are sealed. A job that was sending at shutdown stops as uncertain after restart. Check `list_schedules` and the phone before attempting it again.

**History requests can cause repeated WhatsApp sync notifications on the phone.** Bulk recovery is a manual operation. No timer runs it. The following diagnostics read local counts and check the worker and plugin without requesting phone history.

```bash
./scripts/check-service --features
./scripts/check-transcription
./scripts/recover-metadata documents --status
./scripts/recover-metadata audio --status
./scripts/recover-metadata media --status
./scripts/recover-metadata retry-voice --status
```

To recover an older file, request its info individually. If its metadata is missing, the device may ask the phone to return it. For manual recovery, `./scripts/recover-metadata documents` requests one window of up to 50 messages. Each additional window with `--requests` may cause another notification, about 10 seconds apart. Ctrl+C stops further requests. The phone can still return delayed replies. Recovered push-to-talk notes can trigger transcription. Document bodies are never requested by this operation.

A report of `exhausted` means the remaining records were already requested in the last 12 hours. The service uses a later message as a history anchor, skips timestamp ties and asks for the latest window if there is no later message. Some phones may no longer be able to return the metadata or the original media.

Use `./scripts/recover-metadata retry-voice` once if a temporary download or service interruption exhausted its retries. It keeps existing transcripts and respects the account cooldown. It skips silent, unsupported and rejected clips. The voice check calls `codex-transcribe --check --json` inside the restricted production service without an audio payload.

## Installed services

| Component | Account | Purpose |
|---|---|---|
| `wa-sync.service` | `wa-sync` | Owns credentials under `/var/lib/wa-sync/private`, index in `/var/lib/wa-index` and private bridge in `/run/wa-live` |
| `wa-voice.socket` and `wa-voice@.service` | socket owned by `wa-sync`, worker runs as the Codex login user | One restricted ephemeral process per voice note |
| `wa-demo.socket` | root owns the socket, group `wa-tunnel` | Provides `/run/wa-demo.sock` with mode 0660 |
| `wa-demo.service` | `wa-demo` | Uses a read-only index snapshot for Code Mode and forwards downloads and explicit actions to wa-sync |
| `wa-watch.timer` and `wa-watch.path` | root | Run the [local monitor](MONITORING.md) every minute and on link changes |
| `wa-events.service` | `wa-events` | Verify subscriptions and deliver signed health and message events from separate registries |
| `wa-sync.socket` | `wa-events`, mode 0600 | Local lifecycle, delivery notices and acknowledgements over `/run/wa-message-events.sock`. The device process inherits its listener from systemd. |
| `wa-demo-tunnel.service` | `wa-tunnel` | Polls OpenAI over outbound HTTPS and forwards requests over the private socket |
| `/run/wa-demo-tunnel/health.sock` | `wa-tunnel` | Serves local health and metrics inside a mode-0700 directory |

The live NixOS flake imports the module only for host `personal`. Its source is under `/etc/nixos/modules/nixos/whatsapp-mcp`. This folder holds the matching [module](nixos/service.nix) and [pinned tunnel client package](nixos/tunnel-client.nix). Edits to this project copy alone do not change the running system. Apply future changes to the flake, build and test the resulting generation, then switch.

The broker has a dedicated lingering systemd user manager for launching the sandbox. Its own network namespace permits Unix sockets only. The broker keeps home directories hidden and the runtime directory readable for the user bus. Tunnel credentials never enter the database, JavaScript process, source tree, or Nix store. The SSH-only firewall configuration is unchanged.

## Check the connection

Version 0.7 adds `inbox` to the existing `whatsapp.messages_ready` event. Rescan the plugin even if the event name was already visible. The client must register a watch with the new argument. `health.phone.messagePush.inboxWatches` counts this scope. The original outage subscription is independent. See [setting up Dot](PUSH.md#start-continuous-inbox-triage).

The device upgrades the notification tables in one transaction on startup. A pre-existing chat or hourly watch keeps its filters and pending delivery state. When downgrading, cancel whole-inbox watches in Dot first. Version 0.6 cannot manage their arguments.

From this project directory on the VPS, run the following in a normal login session.

```bash
./scripts/tunnel-status
./scripts/check-service
./scripts/check-push
```

The status helper checks the client and shows the latest broker calls. The service test runs locally as the tunnel account. It checks access denial for the login account, MCP initialization, the live tool descriptions and a counts-only sample or locked state. These local checks generate broker log entries, so compare timestamps with the tunnel metrics when verifying a ChatGPT request.

A successful startup probe and recent polls demonstrate the VPS connection to OpenAI. The status script counts responses OpenAI accepted for discovery, `tools/list` and `tools/call` since the client started. These counters reset on restart. ChatGPT can reuse an existing tool list. Check for an increase in `tools/call`, a matching `ok=true` log entry and the expected answer in ChatGPT. The raw `/health` MCP state can remain `not_observed` during successful HTTP calls. The client tracks that discovery state for [stdio child processes](https://github.com/openai/tunnel-client/blob/v0.0.23/docs/health.md#interpret-components).

If ChatGPT says “The MCP server denied access” and the command count stays at zero, no remote request reached this client. Check the active ChatGPT workspace against **ChatGPT workspaces** on [Platform Tunnels](https://platform.openai.com/settings/organization/tunnels) → **WhatsApp Demo → Edit**. After saving, allow 30 seconds and refresh the Plugins page. If access is still denied, check that the user adding the plugin has [Tunnels Read and Use](https://github.com/openai/tunnel-client/blob/v0.0.23/docs/permissions.md#chatgpt-connector-setup).

If Platform cannot verify the association, check the sign-in and the [organization ID](https://platform.openai.com/settings/organization/general). The older **WhatsApp** tunnel was in a different organization. Platform accepted **WhatsApp Demo** with the personal workspace offered by its picker. ChatGPT then listed that tunnel. A key from the original organization cannot by itself link these workspaces. See [OpenAI's association guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels#associate-tunnels-with-the-right-organizations-and-workspaces).

**Diagnostic caveat.** In tunnel-client v0.0.23 the [doctor command](https://github.com/openai/tunnel-client/blob/v0.0.23/cmd/client/doctor_command.go#L175-L190) checks the logical URL with a default HTTP transport. It reports a refused connection on localhost port 80 for this socket-only service. The [runtime transport](https://github.com/openai/tunnel-client/blob/v0.0.23/pkg/mcpclient/channel_transport_factory.go) honors the Unix socket. Use its startup probe, `/readyz`, poll metrics and the real tool result. Leave port 80 closed.

## Credentials and shutdown

The dedicated **WhatsApp Demo VPS tunnel** key in the Personal organization's Default project has no expiry. Its only selected permissions are Tunnels **Read** and **Use**, as described in [OpenAI's permissions guide](https://github.com/openai/tunnel-client/blob/v0.0.23/docs/permissions.md). These can apply to other tunnels the principal can use. Model API permissions are off. The key authenticates the VPS to OpenAI. It does not sign in to WhatsApp.

The active source file is `~/.agents/secrets/whatsapp-demo.env` with mode 0600. The service reads a separate host-encrypted systemd credential at `/etc/credstore.encrypted/wa-demo-api-key` with mode 0400. The host reports that the backing medium for its machine secret is unencrypted. Protect the VPS and backups accordingly. The earlier unrestricted key in `whatsapp-tunnel.env` belongs to the original setup and is no longer used here. It has not been revoked.

For rotation, create a replacement key in the same project with the same restricted permissions. Use the [hidden prompt](scripts/save-tunnel-key), then update the host credential and restart the tunnel. Verify a new tool call before revoking the previous key. The prompt alone updates only the source file.

```bash
./scripts/save-tunnel-key
(
  set +x
  set -euo pipefail
  source "$HOME/.agents/secrets/whatsapp-demo.env"
  cred=/etc/credstore.encrypted/wa-demo-api-key
  printf %s "$OPENAI_API_KEY" | sudo systemd-creds encrypt --with-key=host --name=wa-demo-api-key - "$cred.new"
  unset OPENAI_API_KEY
  sudo chmod 0400 "$cred.new"
  sudo mv -T "$cred.new" "$cred"
  sudo systemctl restart wa-demo-tunnel.service
)
./scripts/tunnel-status
```

For a deliberate maintenance shutdown, stop automatic repair first with `sudo systemctl stop wa-watch.timer wa-watch.path wa-watch.service`, then run `sudo systemctl stop wa-demo-tunnel.service`. The external availability check can still report an outage. Restart the monitor with `sudo systemctl start wa-watch.timer wa-watch.path` once the services are back. To stop local serving too, run `sudo systemctl stop wa-demo.socket wa-demo.service wa-events.service wa-sync.socket wa-sync.service wa-voice.socket`. These units are configured to return on boot. For a permanent shutdown, disconnect the plugin, remove the module import from the personal host and switch NixOS generations. Revoke the dedicated key and remove the tunnel only when no other service needs them.


Unlinking does not erase the local archive or older backups. There is no automatic expiration. Keep the database, WAL and SHM files together and stop services before administrative maintenance. A new pairing uses a separate device-specific archive.
