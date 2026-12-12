# Nerve

**Self-hosted email infrastructure for AI agents. MCP-native, with transactional outbox, delivery policies, and reliable threading.**

Nerve is an Apache-2.0 email agent runtime, powered by the NeuralMail engine.
It reads inboxes through JMAP, delivers replies through a PostgreSQL
transactional outbox with idempotency keys and RFC 5322 threading headers, and
exposes MCP tools and resources over HTTP or stdio. Run it with your own
PostgreSQL, Redis and mail transport, or start the local Docker demo below.

## Quickstart

Requires Docker with Compose v2, `make`, and Python 3. Go is not required. From
a checkout of this repository, run one command:

```sh
make demo
```

`make demo` starts the local full stack (PostgreSQL, Redis, Stalwart, Mailpit,
and the Nerve runtime), seeds synthetic support threads into Stalwart,
provisions a dedicated mailbox-scoped agent key in `.nerve-demo/agent.key`
(separate from the unrestricted owner key in `.env`), and verifies the seeded
threads are readable over MCP. Outbound replies are captured locally in the
[Mailpit viewer](http://localhost:8025); the demo never connects to external
SMTP relays.

To use a prebuilt runtime image instead of building locally:

```sh
NERVE_DEMO_IMAGE=<image-ref> make demo
```

## Working MCP tools and resources

Connect an MCP client to `http://127.0.0.1:8088/mcp` using the mailbox-scoped
bearer token in `.nerve-demo/agent.key` (keep `.env`'s unrestricted owner
`NERVE_API_KEY` out of agent configs):

- `email://inboxes`: discover available inbox UUIDs.
- `list_threads`, `get_thread`, `search_inbox`: list threads, read full message
  history, and search mail using PostgreSQL full-text search (Qdrant is optional).
- `send_reply`, `compose_email`: enqueue replies and new emails through the
  transactional outbox with delivery policy checks, RFC 5322 threading, and
  idempotency keys for safe retries.

See the [MCP contract](docs/MCP_Contract.md) for protocol profiles and schemas.

## Manual sandbox and development

For manual Compose control without `make demo`, create `.env` once and run the
targets directly. See [self-hosting](docs/SELF_HOSTING.md) for local ports,
authentication, your own SMTP/JMAP server, persistent volumes, upgrades, and
tested backup/restore.

[Configuration reference](docs/CONFIGURATION.md) lists runtime environment
variables and YAML fields. [.env.example](.env.example) covers variables
consumed by the local Compose stack. An arbitrary variable added to `.env` is
not automatically forwarded into a container: use an explicit Compose override.

- `make demo`: one-command local demo with Stalwart, seeded threads, and a
  mailbox-scoped agent key in `.nerve-demo/agent.key`.
- `make up`, `make down`, `make logs`: manage the local stack; `down` preserves volumes.
- `make seed`, `make seed-full`: send sample messages to Mailpit (`seed`) or
  Stalwart (`seed-full`); each uses its own `/tmp` marker inside `cortex`.
- `make mcp-test`: check the container's MCP endpoint.
- `make build`, `make test`, `make lint`: build binaries, run Go tests and check formatting/vet.
- `make run`: run the host binary using `CONFIG` (requires configured host-accessible services).
- `make selfhost-smoke`: run the isolated SMTP/JMAP, persistence and restore checks.

The runtime binary is `nerve-runtime`; `neuralmaild` remains its legacy alias
in the container. Go module and package paths still use `neuralmail`.

See [CONTRIBUTING](CONTRIBUTING.md), [security reporting](SECURITY.md),
[community conduct](CODE_OF_CONDUCT.md), and the [changelog](CHANGELOG.md).

## Current limits

- `triage_message`, `extract_to_schema`, `draft_reply_with_policy`: exposed in
  the contract, but the default `noop` provider returns `ai_unavailable`. The
  OpenAI and Ollama adapters in this version are placeholders; selecting them
  does not enable AI.
- Human-in-the-loop approval workflows are not implemented yet.
- The local demo leaves `security.allow_outbound: false` and routes outbound
  mail to Mailpit; external delivery requires configuring your own SMTP relay
  and outbound policy (see [self-hosting](docs/SELF_HOSTING.md)).

## Self-host and Cloud

| Responsibility | Self-host runtime | Cloud operating model |
| --- | --- | --- |
| Runtime, database and upgrades | Operated by you | Operated by the service |
| Mail transport | Your JMAP/SMTP server or configured provider | Managed mail operations |
| Domains and delivery | You configure DNS, TLS and sender authentication | Hosted domain onboarding and operations |
| Local agent access | Owner bearer key or inbox-scoped local keys | Organization and machine-client access |
| Backup and recovery | You operate and verify recovery | Service-managed operations |

Cloud access follows the hosted onboarding process. This repository's local
quickstart does not require a subscription or license key. Hybrid onboarding is
not part of this quickstart.

## License

Runtime code is [Apache-2.0](LICENSE); see [NOTICE](NOTICE). Separately distributed
containers and dependencies retain their own licenses. Stalwart is a separate
mail-server dependency, not part of the Apache-licensed runtime.
