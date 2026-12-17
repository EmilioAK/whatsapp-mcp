# Version history

This repository preserves seven snapshots of the personal WhatsApp MCP. The project had no earlier Git history. The initial commits record the import. Their timestamps reflect when the snapshots entered Git.

| Tag | What changed | Source |
| --- | --- | --- |
| [v0.1.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.1.0) | Sandboxed queries against a synthetic archive | Latest retained Go build inputs for 0.1.0 |
| [v0.2.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.2.0) | Linked device, local index and WhatsApp actions | Go build inputs from NixOS generation 6 |
| [v0.3.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.3.0) | Health monitoring and outage events | Go build inputs from generation 7 |
| [v0.4.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.4.0) | Attachment retrieval and file handling | Saved project, checked against generation 9 |
| [v0.5.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.5.0) | Voice transcription, group tools, uploads and scheduled messages | Saved project, checked against generation 14 |
| [v0.6.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.6.0) | Signed message events, batching, retries and a read-only batch tool | Saved project, checked against generation 15 |
| [v0.7.0](https://github.com/EmilioAK/whatsapp-mcp/tree/v0.7.0) | Continuous inbox triage, including muted and archived direct and group chats | Saved project, checked against generation 16 |

The first three tags contain the Go modules, application code and tests retained by Nix. The later snapshots also include the NixOS module, scripts and project documentation. Private conversation links and account statistics are omitted. The repository excludes credentials, linked-device state, message databases, personal media and compiled binaries.

## Maintaining the deployment

Use this repository for changes and run [the local checks](README.md) before deployment. The live host imports its own copy of the NixOS module and build inputs. A Git push alone does not deploy changes. Follow the [deployment guide](DEPLOYMENT.md) to update the host and verify the resulting generation.

[Compare the message push changes](https://github.com/EmilioAK/whatsapp-mcp/compare/v0.5.0...v0.7.0) · [Compare the inbox extension](https://github.com/EmilioAK/whatsapp-mcp/compare/v0.6.0...v0.7.0)
