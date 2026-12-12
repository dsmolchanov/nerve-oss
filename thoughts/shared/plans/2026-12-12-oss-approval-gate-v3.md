---
date: 2026-12-12
revision: v3.1
repository: nerve-oss
status: approved
source_commit: 5977b2c80169c6bb724a8b136bcee214f0dd6d81
---

# OSS Outbound Approval Gate (v3.1) — Implementation Plan

Implements human-in-the-loop approval for OSS outbound email per approved specification v3 (12 December 2026, based on `5977b2c80169c6bb724a8b136bcee214f0dd6d81`), hardened to **v3.1** to close all review P1 blockers and P2 specification inconsistencies.

> **Canonical SQL Model & v3.1 Revision Summary:**
> - **Canonical SQL schema:** Appendix A of the approved specification v3 defines the baseline Core `0033` schema (`outbound_approvals`, `approval_payloads`, `approval_events`, `approval_attempts`, `outbox_messages.approval_id`, `guard_approval_transition()`, and `FORCE ROW LEVEL SECURITY`). PR `#2a` §1 below carries the complete inline summary including the v3.1 additions (`approval_runtime_fence`, `approval_worker_leases`, `approval_attempts.worker_generation`, and `BYPASSRLS`-enforced `-- +goose Down`).
> - **v3.1 hardening changes (closing P1 #1–#8 & P2 #1–#8):**
>   1. Mandatory pre-delivery **restore quarantine** (`QuarantinePendingDispatchesTx` / `neuralmail approvals quarantine-pending-dispatches` + PR `#2d` generation-mismatch startup quarantine) preventing post-backup restore double-send of `queued`/`sending` rows.
>   2. Two-layer **worker-generation + strict timeout fence** (`smtp_attempt_timeout < attempt_quarantine_delay`, live `approval_worker_leases` + `approval_runtime_fence.deployment_generation` re-checked immediately before SMTP dial, and pre-reconcile active-worker refusal) preventing late SMTP sends after `reconcile`.
>   3. Kernel-enforced **`-- +goose Down` visibility proof** (`rolsuper OR rolbypassrls` + `SET LOCAL row_security = off` + `ACCESS EXCLUSIVE` locks) so a table owner lacking `BYPASSRLS` cannot bypass the emptiness check under `FORCE ROW LEVEL SECURITY`.
>   4. PG16-verified **table-by-table privilege + lock-mode matrix** (`FOR SHARE` for `SELECT`-only roles such as `nerve_worker` on `outbound_approvals` and all roles on `inboxes`/`threads`; `FOR UPDATE` only where `UPDATE` is granted; narrow `SECURITY DEFINER` cancel helper for `nerve_proposer` in PR `#2d`).
>   5. Core 33 **`AND approval_id IS NULL` legacy claim exclusion** (plus in-statement drift guard) in `ClaimOutboxMessages`, and fail-closed `OutboxWorker.RequireApprovalGate` refusal if `ApprovalGate == nil` in OSS mode.
>   6. Dedicated one-shot **`migrate` service** in `docker-compose.yml` running with migrator owner credentials + idempotent `nerve_runtime` role provisioning, with `cortex` waiting on `service_completed_successfully`, connecting as non-owner `nerve_runtime`, and using `NM_MIGRATE_ON_START=verify`.
>   7. Explicit **`.github/workflows/ci.yml`** plan scope adding mandatory PG16 job `approval-gate-pg16` with `NERVE_REQUIRE_PG_TESTS=1` (converting `t.Skipf` to `t.Fatalf`) and `go test -json` enforcement of zero missing/skipped `A01`–`A14` tests.
>   8. Clean **PR `#2a` → `#2b` → `#2c` dependency ordering** (foundational `ActorID`/`Role`/`Identity`/config types in `#2a`, zero forward references in `#2b`, synchronized default cutover + existing self-host test/golden updates in `#2c`), verified repo metadata (`0032_outbound_warmup_origin.sql`, `0024_email_tenancy.sql`, `orgs.deleted_at IS NULL`), SMTP phase classification (`AUTH`/`STARTTLS`/`QUIT`-after-`250`), and 1-to-1 invariant test name sync with [2026-12-12-TEST-oss-approval-gate-v3.md](../tests/2026-12-12-TEST-oss-approval-gate-v3.md).

**Core guarantee (publishable only after `A01`–`A14` pass):** every protected SMTP send requires one approved `outbound_approvals` row, one deferred-FK-linked `outbox_messages` row, one committed `approval_attempts` start record bound to the live `deployment_generation` and verified against the immutable `approval_payloads` canonical snapshot, and an active pre-dial deadline/generation fence check immediately before network I/O. Maximum one SMTP attempt per approved dispatch; any ambiguous outcome enters terminal quarantine (`approval_delivery_unknown`) requiring old-worker fencing and explicit operator `reconcile` (`sent` | `failed` with `evidence_id`), never blind retry.

**Scope boundaries:**
- Single protected OSS mode in MVP: `security.approval_mode = required` (`policy` and `off` are rejected at startup once cutover lands in PR `#2c`; no fallback to legacy direct send).
- MVP outbound surface: `send_reply` on an existing thread, single recipient, `text/plain; charset=utf-8`, SMTP transport only. `compose_email`, HTML, attachments, multiple recipients, custom headers, and non-SMTP/Hybrid transports fail closed before DB write.
- Cloud mode (`cloud.mode = true`) preserves existing behavior, contracts, `CompiledSchemaWindow`, and `m2m_org`/`m2m_onboarding` flows without mounting operator routes, approval tools, or approval worker gates.
- Web UI is out of scope for MVP (separate session/CSRF/XSS/origin design later).

---

## Codebase Audit Findings at `5977b2c`

Direct verification against `5977b2c80169c6bb724a8b136bcee214f0dd6d81` surfaced concrete constraints each slice must respect:

| Area | Verified Location (`5977b2c`) | Finding & Plan Action |
|---|---|---|
| Migration window vs files on disk | `internal/startup/migrations.go:14-49`, `internal/startup/schema_window.go:11-50`, `internal/startup/schema_window_test.go:9-54`, `internal/store/migrations/core/` | `CoreMinRequired`/`CoreMaxSupported` are `29`, while `internal/store/migrations/core/` already contains `0001`–`0032` (`0024_email_tenancy.sql` canonical inbox unique index + `orgs.deleted_at`, `0030_recipient_ledger.sql` recipient ledger, `0031_outbox_recipient_meter_fence.sql` recipient meter fence, `0032_outbound_warmup_origin.sql` outbound warmup origin). `EffectiveMigrationWindow()` MUST remain `[29,29]` when `CompiledSchemaWindow == ""` so Cloud successor builds and `TestCompiledSchemaWindow` stay intact; add a separate protected OSS schema target/verifier requiring Core `33` + non-owner/non-`BYPASSRLS` role verification. |
| `orgs` & `inboxes` schema | `internal/store/migrations/core/0001_init.sql:4-31`, `0024_email_tenancy.sql:3-11`, `cloud/0003_org_runtime_endpoint.sql:1-27` | `orgs` has `(id, name, created_at, external_ref, deleted_at)` (plus Cloud `mcp_endpoint`, `updated_at`) — there is **no `orgs.status` column**. Active-scope checks MUST assert **`orgs.deleted_at IS NULL` AND `inboxes.status = 'active'`**. |
| `exact-mirror` Cloud boundary | `sync-manifest.yaml:3-90` | `internal/store/migrations/core/`, `internal/emailtransport/` (entire dir), `internal/store/outbox.go`, `internal/store/store_threads.go`, `internal/store/store.go`, and `docs/MCP_Contract.md` are `exact-mirror`. Code in `internal/emailtransport/` and mirrored `internal/store/` files MUST NOT import OSS-only packages (`internal/approval/`, `internal/localauth/`, `internal/tools/`, `internal/config/`). Core `0033` DDL must be safe on Cloud databases without OSS-specific DB roles. Legacy `outbox.go` queries on Core 28/29 must remain untouched by `approval_id`. |
| Outbox claim, conflict & replay hazards | `internal/store/outbox.go:466-625`, `970-994`, `1917-1985` | `ClaimOutboxMessages` selects ANY due `queued` or stale `sending` row (would claim `approval_id IS NOT NULL` on Core 33!). `resolveOrInsertOutboxParent` falls back to `(inbox_id, content_hash, status IN ('queued','sending'))` and can return another thread's `outboxID`. `ReplayOutboxMessage` resets `failed -> queued` without checking `approval_id`. `MigrateOutboxProviderToResend` rewrites `smtp -> resend` without checking `approval_id`. `QuarantineClaimedOutboxUnknown` requeues to `queued` (+15m). Protected rows need `AND outbox.approval_id IS NULL` in Core 33 legacy claim, fail-closed `OutboxWorker.RequireApprovalGate`, strict `EnqueueApprovedOutboxMessage`, guards rejecting `approval_id IS NOT NULL` in `ReplayOutboxMessage` / `MigrateOutboxProviderToResend`, and terminal quarantine via `approval_attempts`. |
| Message conflict thread hijack | `internal/store/store_threads.go:208-234` | `InsertMessage` runs `ON CONFLICT (inbox_id, provider_message_id) DO UPDATE SET thread_id = EXCLUDED.thread_id`. Protected approval commit must use strict `InsertApprovedOutboundMessage` (no `ON CONFLICT DO UPDATE`) and assert returned `id == dispatch_id && thread_id == msg.ThreadID`. |
| Recipient ledger incompatibility | `internal/store/recipient_ledger.go:74-87`, `internal/store/outbox.go:337-358` | Orgs enrolled in `org_recipient_periods` require Core 31 `recipient_meter_version=2`. Protected OSS flow checks `RecipientMeterEnrolled` and rejects incompatible active metering before enqueue (never disabling reservations). |
| Split reply target vs threading | `internal/tools/service.go:448-521`, `575-591` | `replyRecipient` reads `messages` from `GetThread` while `GetThreadReplyTarget` runs a separate SQL query later; a concurrent inbound email can split `To` and `In-Reply-To`/`References` across different parents. Protected path selects and locks **one** `parent_message_id` and derives both `to_address` and threading headers from it. |
| Policy & bypass gaps | `internal/tools/service.go:371-433`, `internal/policy/policy.go:41-113`, `internal/tools/local_access.go:10-60` | `approvalGate` skips `policy.Evaluate` for all OSS calls and lets `AllowSendWithWarnings=true` pass. `policy.Evaluate` silently `continue`s on uncompilable regexes (`policy.go:74-77`). `CheckLocalAccess` queries `s.Store.DB()` directly instead of the scoped transaction store. |
| Worker transforms & SMTP AUTH/STARTTLS/QUIT | `internal/emailtransport/outbox_worker.go:264-306`, `377-398`; `internal/emailtransport/providers/smtp/smtp_outbound.go:293-359` | Worker silently falls back to global SMTP on per-inbox config errors, auto-promotes text to HTML via `looksLikeHTML`, and handles `fwd:` headers. `smtp_outbound.go:305` silently skips `AUTH` when credentials are set but server lacks `AUTH`; `STARTTLS` refusal returns a generic `network_error`; `QUIT` after `writer.Close()` (`250 OK`) is ignored and must stay treated as `sent`. Protected path disables all three transforms and enforces phase-accurate `ProvenNotAccepted` vs `Ambiguous` classification. |
| Auth, stdio, MCP schemas & CLI SMTP | `internal/localauth/local.go:28-54`, `internal/mcp/server.go:348,380-390,532-551`, `internal/mcp/catalog.go:83-84,190-203`, `internal/mcp/stdio.go:16-58`, `cmd/neuralmail/main.go:128-188` | Empty keys allow anonymous access; owner key carries no `Identity`; `server.go:383-389` auto-derives `idempotency_key`; `decodeAttachments` runs before capability denial; modern `send_reply` output schema allows only `status: "queued"`; `stdio` inherits owner; `cmd/neuralmail` `seed`/`send-test` call raw `net/smtp` directly. |
| Compose DB superuser & startup migration | `docker-compose.yml:12,27-46` | `cortex` connects as `POSTGRES_USER=neuralmail` (superuser + table owner), bypassing `FORCE ROW LEVEL SECURITY`, and cannot run `apply-to-max` once switched to a non-owner role. Compose must split out a one-shot `migrate` service (migrator owner credentials + idempotent `nerve_runtime` role provisioning), with `cortex` depending on `migrate: service_completed_successfully`, connecting as `nerve_runtime`, and running with `NM_MIGRATE_ON_START=verify`. |
| CI PG16 coverage gap | `.github/workflows/ci.yml:10-173`, `internal/store/migration_test.go:1100-1102` | `build-test` runs `go test ./...` without PostgreSQL, and `withTempDatabase` unconditionally calls `t.Skipf` when DB is absent. Only `outbox-timeout-regression` and `hybrid-transport` have `postgres:16`. This plan explicitly authorizes modifying `.github/workflows/ci.yml` to add mandatory PG16 job `approval-gate-pg16` with `NERVE_REQUIRE_PG_TESTS=1` and `go test -json` zero-skip verification. |

---

## Sync-Manifest, CI & Cloud Isolation Boundary

Every PR slice must preserve `scripts/ci/test_sync_manifest.sh`, `scripts/ci/verify_migration_ownership.sh`, and uncached Cloud compilation:

| Category | Paths | Cloud Impact & Rule |
|---|---|---|
| Existing `exact-mirror` (modified) | `internal/store/migrations/core/0033_outbound_approvals.sql` (and `0034_approval_role_isolation.sql` in PR `#2d`) | Additive Core migration. `outbox_messages.approval_id` is nullable (`NULL` for all Cloud rows). RLS policies require `app.cloud_mode = 'false'`, denying all Cloud access. No hard-coded OSS role names in Core `0033` DDL (`0034` only adds `cancel_own_pending_approval` with `REVOKE ALL FROM PUBLIC` + conditional `anon` revoke; role grants happen in runtime provisioning). |
| Existing `exact-mirror` (modified) | `internal/store/outbox.go`, `internal/store/outbox_fence.go`, `internal/store/store_threads.go`, `internal/store/store.go` | Zero imports from OSS-only packages. Pre-Core-33 (`28`/`29`) SQL in `outbox_fence.go` and existing `EnqueueOutboxMessage`/`ClaimOutboxMessages` remain untouched when Core < 33; Core 33 capability enables `AND outbox.approval_id IS NULL` in legacy `ClaimOutboxMessages` (with in-statement drift guard), strict `EnqueueApprovedOutboxMessage`, and `approval_id IS NOT NULL` refusal in `ReplayOutboxMessage` / `MigrateOutboxProviderToResend`, keeping `TestLegacyOutboxWorksOnCore28WithoutFenceColumns` and Cloud green. |
| Existing `exact-mirror` (modified) | `internal/emailtransport/outbox_worker.go`, `internal/emailtransport/approval_gate.go` (new), `internal/emailtransport/providers/smtp/smtp_outbound.go` | `internal/emailtransport/` is mirrored as a directory. Define minimal `ApprovalDeliveryGate` interface inside `internal/emailtransport/approval_gate.go` using only stdlib + `internal/emailtransport` + mirrored `internal/store` types. Leave `OutboxWorker.RequireApprovalGate == false` and `OutboxWorker.ApprovalGate == nil` in Cloud (legacy behavior unchanged). |
| Existing `exact-mirror` (modified) | `docs/MCP_Contract.md` | Document OSS protected `send_reply` closed `oneOf` output variants, new approval query/cancel tools, and error codes in a clearly scoped OSS section without altering Cloud `m2m_org`/`m2m_onboarding` contract sections. |
| Explicit CI workflow (authorized by this plan) | `.github/workflows/ci.yml`, `scripts/ci/verify_approval_gate_tests.py` | Explicitly in plan scope per `AGENTS.md` scope discipline. Adds mandatory `approval-gate-pg16` job (PG16 service + `NERVE_REQUIRE_PG_TESTS=1` + `NM_REQUIRE_DB=1` + `go test -json` zero-skip/zero-missing check over all `A01`–`A14` packages). |
| OSS-only (NOT added to `exact-mirror`) | `internal/approval/`, `internal/store/approvals.go`, `internal/store/approvals*_test.go`, `internal/localauth/`, `internal/config/`, `internal/policy/`, `internal/tools/`, `internal/mcp/`, `internal/app/`, `internal/startup/`, `cmd/neuralmail/`, `cmd/neuralmaild/`, `cmd/nerve-migrate/`, `scripts/ci/selfhost_smoke.py`, `scripts/ci/test_selfhost_smoke.py`, `docker-compose.yml`, `AGENTS.repo-invariants.md` | None of these files are listed in `sync-manifest.yaml`'s `exact-mirror`. Verify mirrored tests do not call OSS-only `internal/store/approvals.go` symbols. Expected: **no** new `exact-mirror` entries needed beyond existing directory rules; verify with `scripts/ci/test_sync_manifest.sh`. |

---

## Vertical PR Slices

### PR #2a — Core 33 Schema, Shared Identity/Config Types, Canonical Envelope, Store State Machine & PG16 CI Gate

**Goal:** Land the Core 33 database schema (including worker/generation fence tables and `BYPASSRLS`-enforced safe rollback), foundational identity/role/config types (so `#2b` has zero forward references to `#2c`), pure canonical envelope/hashing package, strict store state machine + restore-quarantine primitive, startup Core 33 + role verification, mandatory PG16 CI gate, and PR `#2a` blocking invariants — with zero changes to default live OSS send behavior yet.

#### 1. Migration `internal/store/migrations/core/0033_outbound_approvals.sql`
- Implement Appendix A DDL verbatim on PG16 plus the v3.1 worker-generation fence and rollback-visibility hardening:
  - `outbound_approvals`: PK `id`, `org_id REFERENCES orgs(id) ON DELETE RESTRICT`, `inbox_id`, `tool_name CHECK (tool_name='send_reply')`, `thread_id`, `requested_by`, 32-byte `key_digest`/`request_sha256`/`content_sha256`/`policy_sha256`, finite `created_at`/`expires_at` with TTL `BETWEEN interval '1 minute' AND interval '168 hours'`, `status IN ('pending','approved','rejected','cancelled','expired','invalidated')`, `decided_at`/`decided_by`/`dispatch_id UNIQUE`, self-approval prevention (`decided_by <> requested_by` for `approved`/`rejected`), author-only cancel (`decided_by = requested_by` for `cancelled`), expiry consistency (`(status='expired') = (decided_at >= expires_at)`), unique `(org_id, inbox_id, requested_by, tool_name, key_digest)`, unique `(org_id, inbox_id, id, dispatch_id)`, unique `(org_id, inbox_id, id)`, partial index `approvals_pending (org_id, inbox_id, expires_at, id) WHERE status='pending'`, supporting listing index `(org_id, inbox_id, created_at DESC, id DESC)`, and active-pending actor quota index `(org_id, inbox_id, requested_by) WHERE status='pending'`.
  - `approval_payloads`: PK `approval_id`, `canonical_bytes` 1..65536 bytes, composite FK `(org_id, inbox_id, approval_id) REFERENCES outbound_approvals(org_id, inbox_id, id) ON DELETE RESTRICT`.
  - `approval_events`: PK `event_id`, `kind IN ('requested','approved','rejected','cancelled','expired','invalidated','started','sent','failed','unknown','reconciled')`, `policy_id`, `policy_version`, `decision_policy_ver`, `reason_code ~ '^[a-z0-9_]{1,64}$'`, `resolution IN ('sent','failed')`, `evidence_id`, checks linking `kind='reconciled'` with `resolution` & `evidence_id`, `occurred_at DEFAULT clock_timestamp()`, composite FK to `outbound_approvals`, partial unique indexes `one_reconciliation` and `one_decision`.
  - `outbox_messages`: `ADD COLUMN approval_id uuid`, `ADD CONSTRAINT approved_dispatch_fk FOREIGN KEY (org_id, inbox_id, approval_id, id) REFERENCES outbound_approvals(org_id, inbox_id, id, dispatch_id) DEFERRABLE INITIALLY DEFERRED`, partial unique index `one_dispatch ON outbox_messages(approval_id) WHERE approval_id IS NOT NULL`, plus index for protected claim lookups.
  - `approval_runtime_fence` (v3.1 worker/restore generation fence): singleton table `singleton_id boolean PRIMARY KEY DEFAULT true CHECK (singleton_id)`, `deployment_generation bigint NOT NULL DEFAULT 1 CHECK (deployment_generation > 0)`, `updated_at timestamptz NOT NULL DEFAULT clock_timestamp()`, seeded with `(true, 1)`.
  - `approval_worker_leases` (v3.1 active worker lease registry): `lease_id text PRIMARY KEY CHECK (length(lease_id) BETWEEN 1 AND 256)`, `worker_generation bigint NOT NULL CHECK (worker_generation > 0)`, `started_at timestamptz NOT NULL DEFAULT clock_timestamp()`, `heartbeat_at timestamptz NOT NULL DEFAULT clock_timestamp()`, `revoked_at timestamptz`, `stopped_at timestamptz`.
  - `approval_attempts`: PK `dispatch_id`, `org_id`, `inbox_id`, `approval_id`, `lease_id` (1..256 chars), `worker_generation bigint NOT NULL CHECK (worker_generation > 0)`, `started_at DEFAULT clock_timestamp()`, `outcome IN ('started','sent','failed','unknown')`, composite FK `(org_id, inbox_id, approval_id, dispatch_id) REFERENCES outbound_approvals(org_id, inbox_id, id, dispatch_id)`.
  - RLS on all 6 Core 33 tables: `ENABLE ROW LEVEL SECURITY`, `FORCE ROW LEVEL SECURITY`:
    - On the 4 scoped tables (`outbound_approvals`, `approval_payloads`, `approval_events`, `approval_attempts`): `CREATE POLICY approval_scope` enforcing `current_setting('app.cloud_mode', true) = 'false' AND org_id = nullif(current_setting('app.current_org_id', true), '')::uuid AND inbox_id = nullif(current_setting('app.approval_inbox_id', true), '')::uuid` (applying to both `USING` and `WITH CHECK`).
    - On `approval_runtime_fence` and `approval_worker_leases`: `CREATE POLICY approval_fence_oss_only` enforcing `current_setting('app.cloud_mode', true) = 'false'` (`USING` and `WITH CHECK`), denying all Cloud access.
  - Trigger function `guard_approval_transition()` (`SECURITY INVOKER SET search_path = pg_catalog`): enforces `INSERT` only as `'pending'`, `UPDATE` only from `'pending'` to non-`'pending'`, and immutability of every column outside `['status','decided_at','decided_by','dispatch_id']`.
  - Privilege hardening: `REVOKE ALL ON TABLE outbound_approvals, approval_payloads, approval_events, approval_attempts, approval_runtime_fence, approval_worker_leases FROM PUBLIC;` and `REVOKE ALL ON FUNCTION guard_approval_transition() FROM PUBLIC;`; conditionally revoke from `anon` inside a `DO $$` block if `pg_roles` contains `'anon'`.
  - **Safe `-- +goose Down` (v3.1 kernel-enforced `BYPASSRLS` visibility proof):**
    1. Inside a `-- +goose StatementBegin ... DO $$ ... END $$;` block, check `SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`; if `NOT FOUND` or `false`, immediately `RAISE EXCEPTION 'cannot prove full visibility for Core 0033 rollback: role % lacks BYPASSRLS', current_user;`. Then execute `SET LOCAL row_security = off;` — which PostgreSQL 16 permits **only** for `rolsuper` or `rolbypassrls`, providing kernel-enforced proof that `FORCE ROW LEVEL SECURITY` cannot hide existing rows from the emptiness check (even when called by a non-`BYPASSRLS` table owner!).
    2. Acquire `LOCK TABLE approval_attempts, approval_events, approval_payloads, outbound_approvals, outbox_messages, approval_worker_leases, approval_runtime_fence IN ACCESS EXCLUSIVE MODE;` to block all concurrent writers.
    3. Check emptiness across all 4 approval tables (`outbound_approvals`, `approval_payloads`, `approval_events`, `approval_attempts`), `outbox_messages WHERE approval_id IS NOT NULL`, and active worker leases (`approval_worker_leases WHERE stopped_at IS NULL AND revoked_at IS NULL`); abort with `RAISE EXCEPTION 'cannot roll back core migration 0033: approval data or active worker leases exist'` if ANY matching row exists.
    4. Drop objects in strict reverse dependency order: `approval_attempts`, `approval_worker_leases`, `approval_runtime_fence`, `one_dispatch` + `approved_dispatch_fk` + `outbox_messages.approval_id`, `approval_events`, `approval_payloads`, trigger `approval_transition` + function `guard_approval_transition()`, `outbound_approvals`.

#### 2. Foundational Identity, Role & Approval Config Types (`internal/localauth/`, `internal/config/`)
Moved into PR `#2a` so PR `#2b` cleanly depends ONLY on PR `#2a` with zero forward references to PR `#2c`:
- `internal/localauth/local.go`:
  - Define typed `Role` constants: `RoleOwner`, `RoleAgent`, `RoleOperatorRO`, `RoleOperator`, `RoleDenied`.
  - Expand `Identity` to `{ActorID string, Role Role, InboxIDs []string, OrgID string, CanReconcile bool}`.
  - Keep existing `Authenticate(cfg, r)` default behavior intact during `#2a`/`#2b` (populating `ActorID`/`Role` when configured) so existing tests stay green until the `#2c` auth cutover.
- `internal/config/config.go` & `internal/config/selfhost.go`:
  - Add approval config fields to `Config.Security`: `ApprovalMode string` (`security.approval_mode` / `NERVE_APPROVAL_MODE`), `ApprovalTTL time.Duration` (default `24h`, range `1m`–`168h`), `OwnerActorID string`, `ApproverAPIKeyFile string`, `ApproverAPIKey string`, `Approvers []ApproverConfig` (`ActorID`, `KeyFile`, `SecretEnv`, `InboxIDs`, `CanReconcile`), `OperatorSocketPath string`, `StdioActorID string`, `SMTPAttemptTimeout time.Duration` (default `60s`), and `AttemptQuarantineDelay time.Duration` (default `120s`, must satisfy `AttemptQuarantineDelay >= SMTPAttemptTimeout + 30s`).
  - Extend `LocalAPIKey` with `ActorID string` and `Role string`.
  - Keep default `ApprovalMode == ""` in `config.Default()` during `#2a`–`#2b` (activated explicitly in `#2b` tests via `cfg.Security.ApprovalMode = "required"`); PR `#2c` flips the OSS default to `"required"` and enforces fail-closed startup refusal.

#### 3. Startup Core 33, Role Verification & Role Provisioning (`internal/startup/`, `cmd/nerve-migrate/`)
- Keep `CoreMinRequired = 29`, `CoreMaxSupported = 29`, and `EffectiveMigrationWindow()` unchanged for Cloud and `CompiledSchemaWindow`.
- Add `ProtectedOSSCoreVersion int64 = 33` and `MigrateForMode(ctx, db, cloudMode, protectedOSS bool)`:
  - When `cloudMode == true`: exact existing behavior.
  - When `cloudMode == false && protectedOSS == true`:
    - `apply-to-max` is permitted ONLY for migrator/owner roles (never for non-owner runtime); targets Core `33` + Cloud `3`.
    - In `verify` AND `off` modes, ALWAYS run `VerifyProtectedApprovalSchema(ctx, db)` (checking applied Core >= 33, presence of all 6 Core 33 tables, `outbox_messages.approval_id`, `approval_transition` trigger, `relrowsecurity` + `relforcerowsecurity` + policies on all 6 tables).
    - Run `VerifyNonOwnerRuntimeRole(ctx, db)` in `serve`/`worker`/`mcp-stdio` (refuses startup if `rolsuper`, `rolbypassrls`, or `current_user == tableowner` on any Core 33 approval table).
- Add idempotent runtime role provisioning subcommand `nerve-migrate provision-runtime-role` (and update `cmd/nerve-migrate/main.go`, `cmd/neuralmail/main.go`, `cmd/neuralmaild/main.go` so local OSS `up` can advance to Core `33` when `CompiledSchemaWindow == ""`, while Cloud successor compiled windows remain bounded by `CompiledSchemaWindow`): creates/updates `nerve_runtime` (`LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`) with least-privilege DML grants on public schema tables, sequences, and `EXECUTE` on `guard_approval_transition()`.

#### 4. Pure Normalization & Canonical Envelope Package (`internal/approval/`)
Zero dependencies on `internal/mcp`, `net/http`, `database/sql`, or `internal/store`:
- `internal/approval/envelope.go`:
  - Fixed 25-field Go struct `CanonicalEnvelopeV1` with explicit JSON tags, **no `omitempty`**, **no `map`**, **no pointer/nullable scalars** (missing optional scalars encoded as `""`, empty slices initialized to `[]string{}`):
    ```go
    type CanonicalEnvelopeV1 struct {
        Version         int      `json:"version"`           // 1
        ApprovalID      string   `json:"approval_id"`       // lowercase UUID
        OrgID           string   `json:"org_id"`            // lowercase UUID
        InboxID         string   `json:"inbox_id"`          // lowercase UUID
        RequestedBy     string   `json:"requested_by"`      // lowercase UUID
        ToolName        string   `json:"tool_name"`         // "send_reply"
        ThreadID        string   `json:"thread_id"`         // lowercase UUID
        ParentMessageID string   `json:"parent_message_id"` // lowercase UUID
        Provider        string   `json:"provider"`          // "smtp"
        RouteRevision   string   `json:"route_revision"`    // SHA-256 of route host/port/user/TLS/helo/config_ref (no password)
        EnvelopeFrom    string   `json:"envelope_from"`     // canonical addr-spec
        FromAddress     string   `json:"from_address"`      // canonical addr-spec
        FromName        string   `json:"from_name"`         // sanitized display name or ""
        ToAddress       string   `json:"to_address"`        // canonical single addr-spec
        Subject         string   `json:"subject"`           // normalized, length-bounded, no CR/LF/ctrl
        MediaType       string   `json:"media_type"`        // "text/plain; charset=utf-8"
        TextBody        string   `json:"text_body"`         // LF-only UTF-8, no NUL, <= 16 KiB (or policy max)
        InReplyTo       string   `json:"in_reply_to"`       // validated angle-addr or ""
        References      []string `json:"references"`        // ordered validated ancestors, non-nil []
        PolicyID        string   `json:"policy_id"`
        PolicyVersion   int      `json:"policy_version"`
        PolicySHA256    string   `json:"policy_sha256"`     // 64 lowercase hex
        RiskFlags       []string `json:"risk_flags"`        // sorted & deduplicated, non-nil []
        CreatedAt       string   `json:"created_at"`        // UTC RFC3339 microsecond precision
        ExpiresAt       string   `json:"expires_at"`        // UTC RFC3339 microsecond precision
    }
    ```
  - `MarshalCanonical(env CanonicalEnvelopeV1) ([]byte, [32]byte, error)`: validates every field, enforces `len(canonicalBytes) <= 65536`, `len(TextBody) <= 16384`, exact field invariants, and returns canonical JSON bytes + SHA-256 digest.
  - `UnmarshalAndVerifyCanonical(raw []byte, expectedSHA256 [32]byte) (CanonicalEnvelopeV1, error)`: recomputes SHA-256, parses strictly (`DisallowUnknownFields`, single JSON value), re-marshals and verifies byte-for-byte identity.
- `internal/approval/validate.go`:
  - `ValidateIdempotencyKey(key string) ([32]byte, error)`: 1–128 ASCII `[A-Za-z0-9._-]`, returns `key_digest` SHA-256.
  - `RequestDigestV1(threadID, body string, needsHumanApproval bool) [32]byte`: canonical input request hash (independent of mutable thread tail).
  - `NormalizeHeaderValue`, `NormalizeSubject`, `NormalizeTextBody`, `ValidateSingleAddress`: reject invalid UTF-8, NUL (`\x00`), CR/LF/C0/C1 control characters in headers, multi-address or ambiguous RFC 5322 strings, and over-998-octet header lines.
  - `ComputeRouteRevision(...)` & `ComputePolicySHA256(...)`: deterministic digests excluding all passwords/secrets.
- `internal/approval/envelope_test.go`: golden byte-for-byte serialization test locking all 25 field names and exact order, plus negative tests for CR/LF, NUL, invalid UTF-8, ambiguous addresses, >16 KiB body, >64 KiB envelope, and digest tamper.

#### 5. Store State Machine, PG16-Compatible Lock Ordering & Strict Primitives (`internal/store/`)
- `internal/store/store.go` (mirrored — minimal addition):
  - Add `RunInApprovalScope(ctx, orgID, inboxID string, fn func(*Store) error) error`: opens transaction (or aborts enclosing tx on scope failure just like `RunAsOrg`), executes `set_config('app.cloud_mode', 'false', true)`, `set_config('app.current_org_id', $1, true)`, `set_config('app.approval_inbox_id', $2, true)` using validated canonical UUIDs, never permitting caller-supplied raw strings.
  - Add Core 33 capability flag (`HasApprovalSchema()` / `RefreshApprovalSchemaCapability(ctx)` mirroring `outboundFenceAvailable` in `outbox_fence.go`).
- `internal/store/outbox.go` & `internal/store/outbox_fence.go` (mirrored — surgical additions):
  - Add `ApprovalID sql.NullString` field to `OutboxMessage` (populated only by protected Core 33 queries; legacy Core 28/29 queries untouched).
  - **Legacy claim isolation (P1 #5):** in `ClaimOutboxMessages`, when `s.HasApprovalSchema()` is true, append **`AND outbox.approval_id IS NULL`** to the `picked` CTE `WHERE` clause so an un-gated/legacy worker can NEVER claim an approval-backed row. Preserve pre-Core-33 SQL without `approval_id` when Core < 33, paired with an in-statement drift guard `(SELECT to_regclass('public.outbound_approvals') IS NULL)` so a process started on Core < 33 cannot claim Core 33 approval rows after an online upgrade.
  - Add `ErrApprovalDispatchConflict` sentinel.
  - Add `EnqueueApprovedOutboxMessage(ctx, msg OutboxMessage) (string, error)` (requires `s.requireTx()`, `msg.ID != ""`, `msg.ApprovalID.Valid`, `msg.IdempotencyKey == "approval:" + msg.ID`, `msg.Provider == "smtp"`, `msg.HTMLBody == ""`, `len(msg.Attachments) == 0`):
    - Checks `RecipientMeterEnrolled(ctx, msg.OrgID)` → rejects if enrolled.
    - Checks `checkSendableDomain` and `IsSuppressed` (suppression returns typed error — NEVER silently enqueues a `failed/suppressed` row as `queued`!).
    - Runs single strict `INSERT INTO outbox_messages (..., approval_id) VALUES (...) RETURNING id::text` (NO `ON CONFLICT DO NOTHING` + `content_hash` fallback!). Maps PostgreSQL `23505` (active `content_hash`, PK, or `idempotency_key` collision) to `ErrApprovalDispatchConflict` so the entire approval transaction rolls back cleanly.
    - Asserts returned `id == msg.ID`.
  - Guard `ReplayOutboxMessage` and `MigrateOutboxProviderToResend` (when `s.HasApprovalSchema()`) so rows with `approval_id IS NOT NULL` are NEVER replayed or switched to `resend`.
- `internal/store/store_threads.go` (mirrored — surgical addition):
  - Add `InsertApprovedOutboundMessage(ctx, msg Message) (string, error)` (requires `s.requireTx()`, `msg.ID != ""`, `msg.OrgID != ""`, `msg.ProviderMessageID == msg.ID`, `msg.Direction == "outbound"`): plain `INSERT INTO messages (...) VALUES (...) RETURNING id::text, thread_id::text` (NO `ON CONFLICT (inbox_id, provider_message_id) DO UPDATE`), asserting returned `id == msg.ID && thread_id == msg.ThreadID`.
- `internal/store/approvals.go` (OSS-only — NOT in `sync-manifest.yaml`):
  - **PG16-compatible canonical lock order** (compatible with both single `nerve_runtime` role in `#2a`–`#2c` AND the 4-role split in `#2d`, where `FOR SHARE` requires ONLY `SELECT` privilege in PostgreSQL 16 and still blocks concurrent `UPDATE`/`DELETE`!):
    1. `LockOrgPolicy(ctx, orgID)` (`pg_advisory_xact_lock`, requires zero table write privileges; serializes org approval/policy writes and inbox quotas)
    2. `SELECT ... FROM inboxes WHERE id=$1 AND org_id=$2 FOR SHARE` (`SELECT`-only; blocks concurrent inbox disable/address/SMTP-config mutation)
    3. `SELECT ... FROM threads WHERE id=$1 AND inbox_id=$2 AND org_id=$3 FOR SHARE` (`SELECT`-only; blocks concurrent thread mutation during reply proposal/approval)
    4. `SELECT ... FROM outbound_approvals WHERE org_id=$1 AND inbox_id=$2 AND id=$3`:
       - **`FOR UPDATE`** in `nerve_decider` decision paths (`approve`/`reject`/`expire`/`invalidate`/`reconcile` — role holds `UPDATE` privilege on `outbound_approvals`)
       - **`FOR SHARE`** in `nerve_worker` (`StartAttempt` — role holds `SELECT`-only privilege on `outbound_approvals`, blocking any concurrent approval mutation while inserting `approval_attempts`!) and `nerve_proposer` read/replay checks
    5. `SELECT ... FROM outbox_messages WHERE org_id=$1 AND inbox_id=$2 AND id=$3`:
       - **`FOR UPDATE`** in `nerve_worker` claim/start/finish/quarantine paths (role holds `UPDATE` on `outbox_messages`)
       - **`FOR SHARE`** on read-only checks
    6. `SELECT ... FROM approval_attempts WHERE org_id=$1 AND inbox_id=$2 AND dispatch_id=$3`:
       - **`FOR UPDATE`** in `nerve_worker` (`FinishAttempt`, `SweepStaleStarted`, `QuarantinePendingDispatches`)
       - **`FOR SHARE`** in `nerve_decider` (`ReconcileApprovalAttemptTx` — pins `outcome = 'unknown'` using `SELECT`-only privilege while `one_reconciliation` on `approval_events` serializes the reconciliation insert!)
  - Implements:
    - `CreateApprovalRequestTx`: checks idempotency `(org_id, inbox_id, requested_by, tool_name, key_digest)` first (re-evaluating expiry via `clock_timestamp()` on pending replay; returning conflict if `request_sha256` differs); under step 1 `LockOrgPolicy` + step 2 `inboxes FOR SHARE` enforces quotas (100 pending/inbox, 20 pending/actor, 30 created/min/actor → `ErrApprovalLimitExceeded`); handles concurrent `INSERT ... ON CONFLICT DO NOTHING` + re-read in a fresh statement under `READ COMMITTED`; inserts `outbound_approvals`, `approval_payloads`, and `approval_events (kind='requested')` atomically.
    - `GetApprovalForActor` / `ListApprovalsForActor` / `GetApprovalForOperator` / `ListApprovalsForOperator`: explicit `(org_id, inbox_id)` (plus `requested_by` for agents), keyset pagination `(created_at DESC, id DESC)` with opaque base64url cursor, limit 1–100 (default 20), live expiry projection (`clock_timestamp() >= expires_at`), and effective delivery status computed as `COALESCE(reconciled_event.resolution, attempt.outcome, outbox.status)`.
    - `DecideApprovalTx` (approve / reject / cancel / invalidate): uses scoped `RunInApprovalScope`, locks in canonical order, checks expected `content_sha256` on operator decisions (including idempotent replays!), checks expiry using `clock_timestamp()` **after** acquiring locks (committing `expired` + `approval_events` and returning typed business result `StatusExpired` without rolling back!), enforces `requested_by <> decided_by` (and `requested_by == decided_by` for cancel), executes the v3 §5 conditional `WITH tick AS MATERIALIZED (SELECT clock_timestamp() AS t) UPDATE outbound_approvals ...` after strict outbox + outbound message insert (using deferred FK `approved_dispatch_fk`), writes `approval_events` and `audit_log` projection (`tool_call_id = NULL`, `actor = UUID`, `inputs_hash`, `outputs_hash`, `replay_id`). If conditional `UPDATE` affects 0 rows, rolls back the entire tx and re-resolves state in a fresh tx.
    - `ExpirePendingApprovalsBatch(ctx, orgID, inboxID, systemActorID string, limit int)` (max 100 rows/tx, re-checking `clock_timestamp() >= expires_at` under `FOR UPDATE SKIP LOCKED`).
    - Worker lease & generation fence primitives: `RegisterWorkerLease`, `HeartbeatWorkerLease`, `StopWorkerLease`, `VerifyWorkerLeaseAndGeneration` (lightweight pre-dial fence check asserting `revoked_at IS NULL AND stopped_at IS NULL AND worker_generation = current deployment_generation`), and `RevokeWorkersAndAdvanceGenerationTx` (revokes live worker leases and increments `approval_runtime_fence.deployment_generation`).
    - `ClaimApprovedOutboxMessages`, `StartApprovalAttemptTx` (records `worker_generation` and asserts live lease + matching `deployment_generation`), `FinishApprovalAttemptTx` (`sent` | `failed` | `unknown`), `ExpireStaleStartedAttemptsBatch` (respects `attempt_quarantine_delay`), **`QuarantinePendingDispatchesTx`** (v3.1 pre-delivery restore quarantine: atomically transitions every unstarted `queued`/`sending` approved outbox row into `approval_attempts(outcome='unknown', lease_id='restore-quarantine', worker_generation=current)` + `approval_events(kind='unknown', reason_code='backup_restore_quarantine')` + `outbox_messages(status='failed', last_error='approval_delivery_unknown', locked_at=NULL, locked_by=NULL, terminal_at=clock_timestamp())`, plus transitions any lingering `started` attempts to `unknown` with `reason_code='backup_restore_quarantine'`; idempotent on re-run), and `ReconcileApprovalAttemptTx` (rejects with `ErrReconcileBlockedActiveWorker` / `409` if `outcome != 'unknown'`, OR if owning worker lease is still live/unrevoked at current `deployment_generation`, OR if `clock_timestamp() < started_at + attempt_quarantine_delay` while lease was not cleanly stopped/revoked; otherwise inserts `approval_events(kind='reconciled', resolution='sent'|'failed', evidence_id=...)` idempotently with `409` on contradiction).

#### 6. Mandatory PG16 CI Job & Zero-Skip Verifier (`.github/workflows/ci.yml`, `scripts/ci/verify_approval_gate_tests.py`)
- Update `withTempDatabase` (`internal/store/migration_test.go:1100`) so when `NERVE_REQUIRE_PG_TESTS=1` or `NM_REQUIRE_DB=1` is set, PostgreSQL unavailability calls **`t.Fatalf`** instead of `t.Skipf`.
- Add mandatory CI job **`approval-gate-pg16`** in `.github/workflows/ci.yml` backed by `postgres:16`:
  - Env: `NERVE_REQUIRE_PG_TESTS: "1"`, `NM_REQUIRE_DB: "1"`, `NM_TEST_DB_DSN: postgres://neuralmail:neuralmail@127.0.0.1:${{ job.services.postgres.ports['5432'] }}/neuralmail?sslmode=disable`.
  - Runs `go test -race -count=1 -json` over the approval-gate packages (incrementally expanded as `#2a` → `#2b` → `#2c` → `#2d` land) and validates the JSON stream via `scripts/ci/verify_approval_gate_tests.py` so ANY skipped test (`"Action":"skip"`) or missing required `A01`–`A14` test fails CI loudly.
- Add PR `#2a` blocking invariants to `AGENTS.repo-invariants.md`.

---

### PR #2b — Single Decision Path (`internal/tools`) & Protected Single-Attempt Worker (`internal/emailtransport`)

**Goal:** Route all outbound tool operations through one fail-closed decision service (depending ONLY on PR `#2a` types/store — zero forward references to `#2c`) and wire the single-attempt, generation-fenced protected worker gate into `OutboxWorker` without breaking Cloud or existing default OSS tests prior to `#2c` cutover.

#### 1. Policy Loader & Evaluator Hardening (`internal/policy/`)
- `internal/policy/policy.go`:
  - Pre-compile all `Redactions.Patterns` inside `Load` (and add `Policy.Validate() error`); return an explicit error on any invalid regex, empty `ID`, missing/unreadable policy file, or `Version <= 0` so startup and approval checks fail closed.
  - Add `EvaluateFields(subject, fromName, body string, pol Policy)`:
    - Hard deny (`!Allowed`), any redaction/text modification (`adjusted != original`), or evaluation error returns `ErrPolicyBlocked` (`policy_blocked`).
    - Warnings (e.g., `missing_disclosure`) populate sorted/deduplicated `risk_flags` for human review, never allowing direct send.
  - Expose canonical policy bytes / `PolicySHA256` combining policy ID, version, rules, `approval_mode`, and delivery-affecting restrictions (`outbound_domain_allowlist`, `allow_outbound`, max length).

#### 2. Single Protected Decision Path (`internal/tools/`)
- Extract `internal/tools/approvals.go` implementing the single protected workflow for both agent proposals and operator decisions:
  - Both `SendReplyWithAttachments` and `ComposeEmailWithOptions` enter `s.protectedOutboundRequired()` (`!s.Config.Cloud.Mode && s.Config.Security.ApprovalMode == "required"` during `#2b`, simplified to unconditional `!s.Config.Cloud.Mode` upon `#2c` default cutover):
    - `ComposeEmailWithOptions` immediately returns `&ApprovalError{Code: "agent_capability_disabled"}` before any DB write or attachment decode.
    - `SendReplyWithAttachments` rejects non-empty `bodyHTML`, non-empty `attachments`, non-`smtp` transport (including `hybrid` / `resend`), or `RoleOperatorRO` with `agent_capability_disabled` before DB write.
    - **Defense-in-depth:** `needs_human_approval=false` and `AllowSendWithWarnings=true` (even if forced directly on `Service.Config` bypassing `ValidateSelfhost()`) NEVER bypass creation of a `pending` approval.
  - **Proposal flow (`CreateReplyApproval`):**
    1. Resolve authenticated actor UUID + role + allowed `(org_id, inbox_id)` from `localauth.FromContext(ctx)` (never from request args; reject missing/anonymous/denied identity).
    2. Validate explicit `idempotency_key` via `approval.ValidateIdempotencyKey` (no legacy derived key).
    3. Compute `request_sha256` from `(thread_id, body, needs_human_approval)`.
    4. Resolve thread with scope predicates (`inbox_id = ANY(allowed)` and `org_id`) **before** loading message content; missing and unauthorized return identical `approval_not_found`.
    5. Inside `RunInApprovalScope(ctx, orgID, inboxID, ...)`, acquire canonical lock order (`LockOrgPolicy` → `inboxes FOR SHARE` → `threads FOR SHARE`):
       - First check idempotent replay by `(org_id, inbox_id, requested_by, "send_reply", key_digest)` **before** reading mutable thread tail: exact `request_sha256` match returns current status (including `rejected`/`expired`/`cancelled`/`invalidated`/`approved` + live delivery state, never extending TTL); digest mismatch returns `approval_idempotency_conflict`.
       - Verify **`orgs.deleted_at IS NULL` AND `inboxes.status = 'active'`**, canonical `from_address`, domain ownership/sendability, single-recipient allowlist + `AllowOutbound`, non-suppressed recipient, no active `org_recipient_periods` enrollment, and resolved SMTP route (`route_revision` including per-inbox SMTP config if set, failing if unavailable — no global fallback).
       - Select **one** specific inbound message (`parent_message_id`) under the locked thread, derive both `to_address` and sanitized `In-Reply-To`/`References` from that single message, and normalize `Subject` (`Re: ...` without duplication/control chars).
       - Run `approval.MarshalCanonical` + `policy.EvaluateFields` (subject, `from_name`, body).
       - Commit `outbound_approvals`, `approval_payloads`, and `approval_events ('requested')` atomically under quota limits.
  - **Agent read/cancel (`ListActorApprovals`, `GetActorApproval`, `CancelActorApproval`):** scoped strictly to `(org_id, inbox_id, requested_by)`.
  - **Operator decision (`ApproveRequest`, `RejectRequest`, `ReconcileAttempt`, `QuarantinePendingDispatches`, `FenceWorkers`, `ListOperatorApprovals`, `GetOperatorApproval`):**
    - Verifies operator identity (`Role == RoleOperator`), distinct from `requested_by`, and `CanReconcile` for `ReconcileAttempt` / `QuarantinePendingDispatches` / `FenceWorkers`.
    - `ApproveRequest`: inside `RunInApprovalScope`, locks in canonical order (`LockOrgPolicy` → `inboxes FOR SHARE` → `threads FOR SHARE` → `outbound_approvals FOR UPDATE`), verifies `content_sha256` matches client AND recomputed hash of `approval_payloads.canonical_bytes`, re-runs ALL live checks (`orgs.deleted_at IS NULL`, `inboxes.status = 'active'`, same locked `parent_message_id` still latest inbound reply target & recipient unchanged, sender/domain/allowlist/suppression/route_revision/policy_sha256/risk_flags unchanged, initiator key still active in scope). If business state drifted → commits `invalidated` + event and returns 409 (`approval_invalidated`); if transient dependency fails → rolls back and returns 503 (`approval_unavailable`); if valid → generates `dispatch_id`, calls `EnqueueApprovedOutboxMessage` + `InsertApprovedOutboundMessage` + conditional `clock_timestamp()` `UPDATE outbound_approvals` + `approval_events('approved')` + `audit_log` projection in ONE transaction.
    - `GetOperatorApproval`: returns verified canonical snapshot + `content_sha256`, TTL, requester UUID, status, effective delivery status, and **only** the single `parent_message_id` context truncated to 8 KiB and explicitly tagged `untrusted: true` (if payload pruned, returns metadata only).
  - Fix `internal/tools/local_access.go` so scoped transaction lookups never bypass the active transaction to `s.Store.DB()`.

#### 3. Decoupled Protected Worker Gate & Pre-Dial Fence (`internal/emailtransport/`)
- `internal/emailtransport/approval_gate.go` (mirrored — zero OSS-only imports):
  - Define optional interface `ApprovalDeliveryGate`:
    - `Claim(ctx, limit, workerID, now, staleLockAfter) ([]store.OutboxMessage, error)` (iterates authorized `(org_id, inbox_id)` scopes, claims ONLY `approval_id IS NOT NULL` joined to `outbound_approvals.status = 'approved'` with `NOT EXISTS approval_attempts`, quarantines/counts unapproved orphan rows without touching SMTP).
    - `PrepareAndVerify(ctx, msg store.OutboxMessage) (VerifiedOutbound, error)` (recomputes `content_sha256` from `approval_payloads`, verifies byte-for-byte match against `outbox_messages` + `messages` row, asserts `HTMLBody == ""`, `len(Attachments) == 0`, `Provider == "smtp"`, `!strings.HasPrefix(IdempotencyKey, "fwd:")`, resolves exact SMTP adapter matching `route_revision` with zero global fallback).
    - `StartAttempt(ctx, msg store.OutboxMessage, verified VerifiedOutbound) (AttemptLease, error)` (short tx in canonical lock order using `outbound_approvals FOR SHARE` + `outbox_messages FOR UPDATE`: re-checks `orgs.deleted_at IS NULL`, `inboxes.status = 'active'`, `approved` state, live policy/route revision, no hold, no suppression, active worker lease + matching `deployment_generation`; inserts `approval_attempts (outcome='started', lease_id, worker_generation)` + `approval_events('started')` and COMMITs — returns `AttemptLease{LeaseID, WorkerGeneration, Deadline = now + smtp_attempt_timeout}`). Only a confirmed COMMIT permits proceeding toward SMTP I/O.
    - **`VerifyPreDialFence(ctx, lease AttemptLease) error`** (v3.1 late-worker fence): invoked immediately BEFORE `adapter.SendMessage` (and via optional pre-DATA hook inside `smtp_outbound.go` when configured). Checks:
      1. `ctx.Err() == nil && time.Now().UTC().Before(lease.Deadline)` (strictly shorter than `attempt_quarantine_delay`), AND
      2. Fast DB fence query (`VerifyWorkerLeaseAndGeneration`) asserting this worker's `lease_id` has `revoked_at IS NULL AND stopped_at IS NULL` AND `lease.WorkerGeneration == approval_runtime_fence.deployment_generation`!
      If EITHER check fails (e.g., process woke up after SIGSTOP / GC pause past quarantine + `reconcile`), aborts IMMEDIATELY with `0` SMTP dials and `0` `DATA` bytes transmitted!
    - `FinishAttempt(ctx, msg store.OutboxMessage, lease AttemptLease, outcome string, providerMsgID, reasonCode string) error` (`sent` | `failed` | `unknown` atomically updating `approval_attempts`, `outbox_messages`, `approval_events` by `(org_id, inbox_id, dispatch_id, lease_id)` and `outcome='started'`; for `unknown`, sets `outbox_messages.status='failed'`, `last_error='approval_delivery_unknown'`, no requeue, no evidence release).
    - `SweepStaleStarted(ctx, quarantineDelay time.Duration) error` (transitions expired `started` rows where `clock_timestamp() >= started_at + quarantineDelay` to `unknown` via CAS so a paused late worker cannot overwrite outcome).
- `internal/emailtransport/outbox_worker.go` (mirrored):
  - Add `ApprovalGate ApprovalDeliveryGate` and **`RequireApprovalGate bool`** fields to `OutboxWorker` (both false/nil in Cloud → zero behavior change in Cloud!).
  - **Fail-closed startup guard (P1 #5):** in `OutboxWorker.Run(ctx)`, if `w.RequireApprovalGate && w.ApprovalGate == nil`, return an error immediately (`"protected OSS outbox worker requires ApprovalGate"`) BEFORE starting any poll/notify loop or claiming any row.
  - When `w.ApprovalGate != nil`, `claimAndDeliver` and `deliverOne` execute exclusively through `ApprovalGate`:
    - Bypasses `looksLikeHTML`, `fwd:`, recipient recomputation, per-inbox-to-global fallback, `BeginOutboxProviderOperationState`, `QuarantineClaimedOutboxUnknown`, and retry/backoff requeue after `StartAttempt`.
    - Creates a strict per-attempt SMTP I/O context bounded by `lease.Deadline` (`smtp_attempt_timeout`, strictly shorter than `attempt_quarantine_delay`), runs `VerifyPreDialFence` right before `adapter.SendMessage`, and allows an explicit test barrier hook between `StartAttempt` COMMIT and `VerifyPreDialFence` / `net.DialContext` for deterministic `A11` verification.
    - Pre-`StartAttempt` transient preparation errors may requeue with bounded retries; any error after `StartAttempt` commits NEVER requeues (abort at pre-dial fence → `unknown` if not already reconciled; proven `ProvenNotAccepted` error → `failed`; `Ambiguous` timeout/EOF/network/DB-commit error → `unknown`).
- `internal/emailtransport/providers/smtp/smtp_outbound.go` (mirrored):
  - Add phase tracking (`phasePreData`, `phaseInData`, `phasePost250`) and `ProvenNotAccepted` / `Ambiguous` flags on `ProviderError`:
    - **Missing `AUTH` capability:** when `Username != "" || Password != ""` and `!supportsAuth(client)`, fail closed BEFORE `MAIL FROM`/`DATA` with `ProvenNotAccepted = true` (never silently sending unauthenticated!).
    - **Unavailable/refused `STARTTLS`:** when `RequireStartTLS == true` and server omits/refuses `STARTTLS` or TLS handshake fails, fail closed BEFORE `AUTH`/`MAIL FROM`/`DATA` with `ProvenNotAccepted = true` (never sending credentials or mail in cleartext!).
    - **Pre-`DATA` errors & explicit 4xx/5xx `textproto.Error` on `DATA` `.`:** return `ProvenNotAccepted = true` (`failed`, zero retry).
    - **Transport/EOF/timeout during `DATA` before `250`:** return `Ambiguous = true` (`unknown` quarantine).
    - **Error/disconnect on `QUIT` AFTER confirmed `DATA 250 OK` (`writer.Close() == nil`):** preserve ignoring `QUIT` error and return success (`sent` — NEVER `unknown`, NEVER retried!).
- Implement concrete `ApprovalDeliveryGate` in OSS-only `internal/tools/approval_gate.go` (wired in `cmd/neuralmaild/main.go` for both `serve --with-worker=true` and standalone `worker` in OSS mode with `RequireApprovalGate = !cfg.Cloud.Mode`; never wired when `cfg.Cloud.Mode == true`).
- Guard `cmd/neuralmail/main.go` `seed` and `send-test` so they cannot send SMTP outside explicitly isolated local sandbox targets (`localhost`/`127.0.0.1`/`stalwart`/`mailpit` + `@local.nerve.email` or explicit test opt-in).
- Add PR `#2b` blocking invariants to `AGENTS.repo-invariants.md` and extend `.github/workflows/ci.yml` `approval-gate-pg16` manifest with `#2b` test packages.

---

### PR #2c — Default Cutover, Actor UUID Auth, Dual-Profile MCP + Guarded `stdio`, Operator Unix-Socket API, Interactive TTY CLI, Compose `migrate` & Smoke

**Goal:** Flip OSS default to mandatory `security.approval_mode = required`, enforce full actor UUID authentication & startup validation, ship both MCP protocol profiles + guarded `stdio`, mount the isolated Unix-socket Operator API, ship the interactive TTY CLI (including restore-quarantine and worker-fence commands), migrate Compose to separate `migrate` + non-owner `nerve_runtime`, update all incompatible existing self-host tests & MCP goldens in the same PR, and extend CI smoke & documentation.

#### 1. Default Cutover, Startup Validation & Actor UUID Authentication (`internal/config/`, `internal/localauth/`)
- Flip `config.Default().Security.ApprovalMode = "required"` for OSS (`!Cloud.Mode`) and simplify `tools.Service.protectedOutboundRequired()` to unconditional `!s.Config.Cloud.Mode`.
- `ValidateSelfhost()` fail-closed checks (in `!Cloud.Mode`):
  - Reject `approval_mode != "required"`, out-of-range `approval_ttl` (`< 1m` or `> 168h`), `AllowSendWithWarnings == true`, `AllowUnauthenticated == true`, `AttemptQuarantineDelay < SMTPAttemptTimeout + 30s`, missing/invalid policy file, or uncompilable policy regex.
  - Require canonical UUID `OwnerActorID` whenever `APIKey` is set; require canonical UUID `ActorID` and valid `Role` (`"agent"` | `"operator_ro"`) on every `LocalAPIKey`.
  - Reject missing approver configuration, both `ApproverAPIKeyFile` and `ApproverAPIKey` set simultaneously, approver key file inside repository/workspace tree, symlinked approver key path (`O_NOFOLLOW`/resolved `Lstat` check), wrong file mode (must be `0600`), or wrong file owner (`uid != geteuid()`).
  - Reject duplicate secrets across `APIKey`, `LocalAPIKeys`, and `Approvers`, and reject duplicate/reused `ActorID` UUIDs across roles or entries.
- `internal/localauth/local.go`:
  - Constant-time SHA-256 comparison across MCP keys (`Authenticate`) returning populated `Identity{ActorID, Role, InboxIDs, OrgID}`; never fall back to anonymous/owner access when keys are missing in protected OSS mode.
  - Separate `AuthenticateOperator(cfg, r)` accepting ONLY configured approver credentials: returns `401` on missing/duplicate/invalid `Authorization` header, `403` when a valid MCP/owner/mailbox key is presented to the Operator API; conversely, presenting an approver key to `/mcp` returns `401` and never authenticates MCP.

#### 2. Dual-Profile MCP (`2025-11-25` + `2026-07-28`) & Guarded `stdio` (`internal/mcp/`)
- `internal/mcp/catalog.go` & `internal/mcp/types.go`:
  - When `!server.Config.Cloud.Mode`:
    - Omit `compose_email` from both legacy `tools/list` and modern `modernToolCatalog`.
    - For `operator_ro`: advertise ONLY read tools (`list_threads`, `get_thread`, `search_inbox`), omitting `send_reply`, `compose_email`, and all approval tools.
    - For `agent` and `owner`: advertise updated `send_reply` input schema (requiring `thread_id` UUID, non-empty `body_or_draft_id` <= 16 KiB, **required** `idempotency_key` matching `^[A-Za-z0-9._-]{1,128}$`, optional compatibility `needs_human_approval` boolean, omitting `html` and `attachments`) + closed `oneOf` output schema discriminated by `status`:
      - `pending_approval`: required `status`, `approval_id`, `content_sha256`, `risk_flags`, `policy_version`, `expires_at` (no `message_id`).
      - `rejected` / `expired` / `cancelled` / `invalidated`: required `status`, `approval_id`, `content_sha256`, `decided_at` (no `message_id`).
      - `approved`: required `status`, `approval_id`, `message_id`, `thread_id`, `delivery_status` ∈ `["queued","sending","sent","failed","unknown"]`, `decided_at`.
    - Add `list_pending_approvals`, `get_approval_status`, `cancel_pending_approval` with strict input/output JSON schemas and closed error code enums.
    - NEVER expose any `approve`, `reject`, `reconcile`, `fence-workers`, or `quarantine-pending-dispatches` tool on MCP.
- `internal/mcp/invoker.go`, `internal/mcp/server.go`, `internal/mcp/sdk_server.go`, `internal/mcp/legacy_results.go`, `internal/mcp/errors.go`:
  - Both `2025-11-25` (`legacy_results.go`) and `2026-07-28` (`sdk_server.go`) dispatch through `Invoker.Invoke` → `internal/tools`.
  - In protected OSS mode, disable `deriveIdempotencyKey` fallback (`server.go:383-389`), check unsupported tool (`compose_email`), role (`operator_ro`), HTML, and attachments **before** `decodeAttachments`, and map typed `ApprovalError` into the 9 stable codes in both legacy JSON-RPC error `data` and modern `structuredContent`:
    - Non-retryable: `agent_capability_disabled`, `policy_blocked`, `approval_idempotency_conflict`, `approval_already_resolved`, `approval_expired`, `approval_not_found`.
    - Bounded-retry (with original key): `approval_limit_exceeded`, `approval_unavailable`, `approval_outcome_unknown`.
  - Never expose operator identity, secrets, raw SQL/SMTP errors, or free-form rejection reasons in MCP responses.
  - Guard `mcp.RunStdio` (`internal/mcp/stdio.go` + `cmd/neuralmaild/main.go`): require explicit server-configured `stdio_actor_id` binding to a configured `LocalAPIKey` (`agent` or `operator_ro`); unbound `stdio` carries `RoleDenied` so outbound and approval tools fail closed (never inheriting owner).

#### 3. Isolated Operator Unix-Socket API (`internal/app/operator_api.go`)
- Mounted ONLY on a dedicated Unix domain socket listener (`0600` socket inside `0700` dir, checked/created cleanly on startup; NOT created when `Cloud.Mode == true`; NOT mounted on `cfg.HTTP.Addr`; direct handler check returns `404` in Cloud mode).
- Middleware stack (`approverAccess`):
  - Single `Authorization: Bearer <key>` header (no duplicate headers, no localhost bypass, no CORS headers).
  - `401` on missing/duplicate/invalid header, `403` on recognized non-approver key (MCP/owner/mailbox key), `404` on foreign or non-existent approval/inbox.
  - Per-listener rate limiter, strict header/read/write timeouts, `http.MaxBytesReader` = 64 KiB, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`.
  - Strict POST JSON decoder: single JSON object only, rejects duplicate keys (custom token-walking check), unknown fields (`DisallowUnknownFields`), and trailing bytes; **zero** email content fields accepted in POST body.
- Routes under `/api/v1/approvals`:
  - `GET /api/v1/approvals` (required `inbox_id`, optional `status` default `pending`, `limit` 1–100 default 20, `cursor`).
  - `GET /api/v1/approvals/{id}` (required `inbox_id`; returns verified canonical snapshot, `content_sha256`, TTL, `requested_by`, status, effective delivery status, and parent message context truncated to 8 KiB with `untrusted: true`; metadata-only when payload pruned).
  - `POST /api/v1/approvals/{id}/approve` (`inbox_id`, 64-hex `content_sha256`, optional `reason_code` `^[a-z0-9_]{1,64}$` → `200` with `approval_id`, `status`, `already_approved`, `message_id`, `outbox_message_id`, `decided_at`, `delivery_status`).
  - `POST /api/v1/approvals/{id}/reject` (same input → `200` with `approval_id`, `status`, `already_rejected`, `decided_at`).
  - `POST /api/v1/approvals/{id}/reconcile` (requires `CanReconcile`; `inbox_id`, `dispatch_id`, `evidence_id` UUID, `outcome` ∈ `["sent","failed"]`; valid ONLY from `unknown` after owning worker lease is stopped/revoked/fenced and quarantine delay elapsed; returns `409` if worker lease is still live; zero SMTP calls; idempotent replay; `409` on contradiction).
  - `POST /api/v1/approvals/fence-workers` (requires `CanReconcile`; revokes active worker leases and advances `approval_runtime_fence.deployment_generation` so hung/old workers fail their pre-dial fence before `reconcile`).
  - `POST /api/v1/approvals/quarantine-pending-dispatches` (requires `CanReconcile` + verifies local outbound worker is disabled; runs `QuarantinePendingDispatchesTx` across authorized scopes to move restored `queued`/`sending`/`started` rows into `unknown` with `reason_code='backup_restore_quarantine'`).
- Stable HTTP status & machine error mapping: `400`, `401`, `403`, `404`, `409`, `413`, `422`, `429`, `503` — zero SQL/SMTP internals leaked.
- Background expiry sweeper loop (`ExpirePendingApprovalsBatch`, max 100/tx) + stale-`started` sweeper (`ExpireStaleStartedAttemptsBatch` respecting `AttemptQuarantineDelay`) added to `serveLoops` / standalone worker in OSS mode.
- Metrics & logging (PII-free labels only): queue depth, oldest pending age, conflicts, expirations, `unknown` count (emitting alert/log on first `unknown`), unapproved orphan outbox count. Never log addresses, bodies, tokens, idempotency keys, or raw errors.

#### 4. Interactive TTY Operator CLI (`cmd/neuralmail/approvals.go`)
- Subcommands:
  - `neuralmail approvals list --inbox <id> [--status pending] [--limit 20] [--cursor <c>]`
  - `neuralmail approvals show <id> --inbox <id>`
  - `neuralmail approvals approve <id> --inbox <id> [--reason-code <code>]`
  - `neuralmail approvals reject <id> --inbox <id> [--reason-code <code>]`
  - `neuralmail approvals reconcile <id> --inbox <id> --dispatch <uuid> --evidence <uuid> --outcome sent|failed`
  - `neuralmail approvals fence-workers` (revokes live worker leases & increments `deployment_generation` before reconciling hung workers)
  - `neuralmail approvals quarantine-pending-dispatches` (mandatory pre-worker backup/restore quarantine command)
- Transport hardening:
  - Connects ONLY to the configured Operator Unix domain socket (`http.Transport{DialContext: unixDialer, Proxy: nil}` — ignores `HTTP_PROXY`/`HTTPS_PROXY`, disables HTTP redirects via `http.ErrUseLastResponse`).
  - Reads approver key from `approver_api_key_file` (`0600` non-symlink check) or `NERVE_APPROVER_KEY`; never passes secret in URL or argv.
- Display & confirmation hardening:
  - Renders full untruncated `From`, `To`, `Subject`, `Body`, parent message context (clearly marked untrusted), threading (`In-Reply-To`, `References`), route revision, `requested_by` UUID, risk flags, expiry, and `content_sha256`.
  - Escapes all ANSI/CSI/OSC terminal escape sequences, C0/C1 controls, and Unicode bidirectional control runes (`U+202A`–`U+202E`, `U+2066`–`U+2069`, `U+200E`, `U+200F`, `U+061C`) before writing to stdout.
  - Clearly separates untrusted email content from the CLI confirmation prompt.
  - Requires interactive TTY (`isatty(stdin)` AND `isatty(stdout)`) for `approve`/`reject`/`reconcile`/`fence-workers`/`quarantine-pending-dispatches`; explicitly rejects piped stdin, non-TTY execution, and provides NO `--yes` / `--force` flag.
  - Prompts operator to type the exact approval ID (or explicit confirmation token for maintenance commands) to confirm (default = abort/reject); submits the exact `content_sha256` from the displayed card without re-fetching after display.

#### 5. Synchronized Existing Test Cutover, Compose `migrate` + `nerve_runtime`, CI Smoke & Docs
- **Existing test & fixture updates (synchronized in PR `#2c` with default cutover — zero skipped/broken legacy tests):**
  - `cmd/neuralmaild/selfhost_outbound_test.go`: migrate to protected OSS proposal → operator approve → worker deliver lifecycle (preserving concurrency/atomicity/shutdown guarantees while asserting `compose_email` returns `agent_capability_disabled`).
  - `cmd/neuralmaild/selfhost_access_test.go`: add actor UUIDs to `LocalAPIKey` fixtures and update `SendReply`/`ComposeEmail` assertions to protected approval semantics.
  - `internal/mcp/legacy_golden_test.go` & `internal/mcp/dual_profile_artifact_test.go`: pin legacy Cloud `tools/list` golden under `cfg.Cloud.Mode = true` AND add/update OSS protected `tools/list` golden (omitting `compose_email`, adding approval tools, updated `send_reply` schema).
- **`docker-compose.yml` safe non-owner migration architecture (P1 #6):**
  - Add dedicated one-shot **`migrate`** service (`restart: "no"`, `depends_on: postgres: condition: service_healthy`) using separate migrator owner credentials (`NERVE_DB_DSN=postgres://neuralmail:${POSTGRES_PASSWORD}@postgres:5432/neuralmail?sslmode=disable`) running `nerve-migrate up --scope all` (advancing to Core `33` + Cloud `3`) followed by idempotent `nerve-migrate provision-runtime-role` creating/updating `nerve_runtime` (`LOGIN NOSUPERUSER NOBYPASSRLS`) with `${NERVE_RUNTIME_DB_PASSWORD}` from `.env`.
  - Update **`cortex`** service: `depends_on: migrate: condition: service_completed_successfully`, `NERVE_DB_DSN=postgres://nerve_runtime:${NERVE_RUNTIME_DB_PASSWORD:?Set NERVE_RUNTIME_DB_PASSWORD in .env}@postgres:5432/neuralmail?sslmode=disable`, and **`NM_MIGRATE_ON_START=verify`** (non-owner runtime never runs `apply-to-max`!).
- `scripts/ci/selfhost_smoke.py` & `scripts/ci/test_selfhost_smoke.py`:
  - Verify `migrate` completes and `cortex` runs as non-owner `nerve_runtime` (`rolsuper = false`, `rolbypassrls = false`).
  - Exercise full protected OSS smoke: separate agent key + approver key file + operator Unix socket; assert `send_reply` returns `pending_approval` with 0 outbox/Mailpit rows; assert agent key gets `403` on Operator API and `compose_email` returns `agent_capability_disabled`; approve via Operator API/CLI; verify restart persistence, idempotent replay, exactly 1 Mailpit delivery with intact threading, and post-backup restore quarantine + reconciliation + worker-enabled restart causing **0** duplicate SMTP deliveries.
  - Redact `NERVE_APPROVER_KEY` and `NERVE_RUNTIME_DB_PASSWORD` alongside `NERVE_API_KEY` in failure output.
- Extend `.github/workflows/ci.yml` `approval-gate-pg16` manifest with full `A01`–`A14` test coverage and add PR `#2c` blocking invariants to `AGENTS.repo-invariants.md`.
- `docs/MCP_Contract.md` (mirrored) & `docs/SELF_HOSTING.md`: document protected approval schemas, upgrade preflight (draining legacy `queued`/`sending` before cutover), worker-fencing before `reconcile`, and mandatory backup/restore quarantine procedure.
- `README.md`: flip About/headline to *"Give AI agents an inbox without giving them permission to send."* **only** as the final step after `A01`–`A14` and CI smoke are green.

---

### PR #2d — Pre-Pilot Hardening (Before Real-Inbox Pilots, Week 5)

**Goal:** Elevate isolation from single non-owner runtime DB role (shipped in PR `#2a`/`#2c`) to multi-role least privilege and operational lifecycle controls required before connecting real production inboxes.

#### 1. 4-Role Database Privilege & Lock-Mode Matrix (`0034_approval_role_isolation.sql` + 4 `*store.Store` Pools)
Provision 4 distinct `LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE` PostgreSQL roles with NO mutual `GRANT role` / `SET ROLE` membership, backed by 4 dedicated `*store.Store` connection pools (`ProposerStore`, `DeciderStore`, `WorkerStore`, `CleanerStore`).

Add small Core `0034_approval_role_isolation.sql` defining narrow `SECURITY DEFINER` function `cancel_own_pending_approval(p_org_id uuid, p_inbox_id uuid, p_approval_id uuid, p_actor_id uuid)` (`SET search_path = pg_catalog`, asserting caller's RLS GUCs `app.cloud_mode='false'`, `app.current_org_id=p_org_id`, `app.approval_inbox_id=p_inbox_id`, permitting ONLY `pending -> cancelled` where `requested_by = p_actor_id`, `REVOKE ALL FROM PUBLIC` + conditional `anon` revoke; `GRANT EXECUTE` exclusively to `nerve_proposer` during role provisioning).

**Exact PG16 Privilege & Row-Lock Matrix (every `FOR SHARE` needs ONLY `SELECT`; every `FOR UPDATE` has `UPDATE`):**

| Table / Object | `nerve_proposer` | `nerve_decider` | `nerve_worker` | `nerve_cleaner` |
|---|---|---|---|---|
| `pg_advisory_xact_lock` (`LockOrgPolicy`) | `EXECUTE` (default) | `EXECUTE` | `EXECUTE` | — |
| `orgs`, `org_domains`, `suppressions`, `outbox_delivery_holds`, `org_recipient_periods`, `org_outbound_policy_state`, `inbox_smtp_configs` | `SELECT` (`FOR SHARE`) | `SELECT` (`FOR SHARE`) | `SELECT` (`FOR SHARE`) | — |
| `inboxes`, `threads` | `SELECT` (`FOR SHARE`) | `SELECT` (`FOR SHARE`) | `SELECT` (`FOR SHARE`) | — |
| `messages` | `SELECT` (`FOR SHARE`) | `SELECT`, `INSERT` | `SELECT` (`FOR SHARE`) | — |
| `outbound_approvals` | `INSERT`, `SELECT` (`FOR SHARE`); cancel via `cancel_own_pending_approval` (**NO `UPDATE`**) | `SELECT`, `UPDATE (status, decided_at, decided_by, dispatch_id)` (**`FOR UPDATE`**) | `SELECT` ONLY (**`FOR SHARE`** — blocks concurrent mutations without `UPDATE`!) | `SELECT` ONLY |
| `approval_payloads` | `INSERT`, `SELECT` (NO `UPDATE`/`DELETE`) | `SELECT` ONLY | `SELECT` ONLY | `SELECT`, `DELETE` (ONLY table cleaner can mutate!) |
| `approval_events` | `INSERT`, `SELECT` (NO `UPDATE`/`DELETE`) | `INSERT`, `SELECT` (NO `UPDATE`/`DELETE`) | `INSERT`, `SELECT` (NO `UPDATE`/`DELETE`) | `SELECT` ONLY |
| `outbox_messages` | **NONE** | `SELECT`, `INSERT` (`FOR SHARE`; NO `UPDATE`/`DELETE`) | `SELECT`, `UPDATE` (**`FOR UPDATE` / `SKIP LOCKED`**; also runs restore quarantine) | **NONE** |
| `approval_attempts` | **NONE** | `SELECT` ONLY (**`FOR SHARE`** in `reconcile`; NO `INSERT`/`UPDATE`/`DELETE`) | `SELECT`, `INSERT`, `UPDATE (outcome)` (**`FOR UPDATE`**; NO `DELETE`) | `SELECT` ONLY |
| `approval_worker_leases` | **NONE** | `SELECT`, `UPDATE (revoked_at)` (`FOR UPDATE` in `fence-workers`) | `SELECT`, `INSERT`, `UPDATE (heartbeat_at, stopped_at)` | **NONE** |
| `approval_runtime_fence` | **NONE** | `SELECT`, `UPDATE (deployment_generation, updated_at)` (`FOR UPDATE` in `fence-workers`) | `SELECT` ONLY | **NONE** |
| `audit_log` | `INSERT` | `INSERT` | `INSERT` | — |
| SMTP secrets / DEK in process | **NONE** | **NONE** (route metadata/revision only; no SMTP password/DEK) | Holds SMTP route secrets | **NONE** |

- Startup verifies each of the 4 pools' `current_user`, exact table privileges, absence of `rolsuper`/`rolbypassrls`/table-ownership, and absence of cross-role membership (`pg_has_role`).

#### 2. Optional Remote mTLS Operator Listener
- Opt-in separate TLS 1.3 listener (`security.operator_mtls_addr`, client CA bundle, server cert/key) requiring `tls.RequireAndVerifyClientCert` with verified client certificate carrying `x509.ExtKeyUsageClientAuth` + the exact same `approverAccess` bearer & scope authorization (never sharing the MCP listener).

#### 3. 7-Day Payload Retention Cleaner & Disk-Quota Fail-Safe
- Background cleaner (using `CleanerStore` / `nerve_cleaner`) deletes `approval_payloads` rows older than configurable retention (default `7d`) ONLY when `outbound_approvals.status IN ('rejected','cancelled','expired','invalidated')` OR (`status='approved'` AND (`approval_attempts.outcome IN ('sent','failed')` OR `EXISTS (SELECT 1 FROM approval_events e WHERE e.approval_id = outbound_approvals.id AND e.kind = 'reconciled')`)) — NEVER touching `pending`, `queued`, `sending`, `started`, or unreconciled `unknown`.
- Preserve `outbound_approvals` idempotency keys/metadata and `approval_events` (including final delivery/reconciled status for post-prune `get_approval_status` reads).
- Disk-quota/storage guard pauses new approval creation (`approval_unavailable`, HTTP `503` / retryable MCP code) when storage threshold is exceeded while keeping operator `approve`, `reject`, and `reconcile` endpoints operational.

#### 4. Cross-Process Monotonic Config Revision & Out-of-Dump Deployment Generation Marker
- Persist trusted installation profile (`protected_oss`) and monotonic `deployment_generation` marker outside PostgreSQL dumps (`0600` state file `/var/lib/nerve/deployment-generation.json` using the `hybrid` directory-fsync durability pattern) synchronized with `approval_runtime_fence.deployment_generation` and monotonic config revision under `LockOrgPolicy`.
- On startup, if `approval_runtime_fence.deployment_generation` disagrees with the out-of-dump marker (e.g., restored PostgreSQL dump or stale binary), outbound worker startup **fails closed** (and triggers/requires mandatory pre-delivery restore quarantine + explicit operator generation reconciliation/bump before SMTP delivery can resume).
- Add PR `#2d` blocking invariants to `AGENTS.repo-invariants.md` and extend `.github/workflows/ci.yml` `approval-gate-pg16` manifest with all `#2d` tests.

---

## Blocking Invariants to Add to `AGENTS.repo-invariants.md`

Add closed-question invariants in the PR slice that ships each deterministic enforcement check (every test name below matches [2026-12-12-TEST-oss-approval-gate-v3.md](../tests/2026-12-12-TEST-oss-approval-gate-v3.md) verbatim):

1. **(PR #2a)** Do all approval tables enforce `FORCE ROW LEVEL SECURITY` with `app.cloud_mode='false'`, `app.current_org_id`, and `app.approval_inbox_id`, reject `PUBLIC`/`anon` grants, require `rolsuper`/`rolbypassrls` + `SET LOCAL row_security = off` + `ACCESS EXCLUSIVE` locks + emptiness checks on `0033` rollback, and verify a non-owner `NOBYPASSRLS` runtime role at protected OSS startup? Enforced by `TestApprovalCore33MigrationAndRLS` (`A12`), `TestApprovalRLSPoolReuseCannotLeakScope` (`A12`), `TestApprovalMigrationCleanInstallAnd29To33Upgrade` (`A14`), `TestApprovalMigration0033DownRefusesDataAndNonOwnerVisibility` (`A14`), and `TestApprovalMigrationVerifyRejectsCore29To32ForProtectedOSS` (`A14`).
2. **(PR #2a)** Does protected approval enqueue/message insertion forbid `content_hash` cross-thread reuse and `ON CONFLICT DO UPDATE` thread reassignment, exclude `approval_id IS NOT NULL` rows from legacy `ClaimOutboxMessages` on Core 33, and reject `ReplayOutboxMessage`/`MigrateOutboxProviderToResend` on rows with `approval_id IS NOT NULL`? Enforced by `TestApprovalSameTextAcrossTwoThreadsNeverReusesOutboxID` (`A07`), `TestApprovalStrictEnqueueAndMessageConflictRollback` (`A07`), `TestProtectedRowsBlockedFromReplayAndResendMigration` (`A07`), and `TestLegacyClaimExcludesApprovalRowsAndOSSWorkerRequiresGate` (`A11`/`A14`).
3. **(PR #2b)** Does every protected OSS outbound send pass through the single decision path, evaluate compiled policy on subject/`from_name`/body, require an `approval_attempts` COMMIT + live pre-dial deadline/generation fence before at most one SMTP dial, fail closed on `ApprovalGate == nil` / missing `AUTH` / missing `STARTTLS` / broken per-inbox SMTP, disable `looksLikeHTML`/`fwd:`/global-SMTP fallback, treat post-`DATA 250` `QUIT` errors as `sent`, and quarantine ambiguous outcomes as `approval_delivery_unknown` with zero auto-requeue? Enforced by `TestProtectedOutboundDecisionMatrix` (`A03`), `TestPlainTextWithHTMLTagsPreservesTextPlainMIME` (`A03`), `TestProtectedWorkerHappyPathMIMEThreadingAndRestart` (`A09`), `TestCompetingWorkersNeverExceedOneSMTPAttempt` (`A11`), `TestProtectedWorkerSMTPFaultMatrix` (`A11`), `TestPausedWorkerAfterStartCommitNeverDialsSMTPPostReconcile` (`A11`), `TestUnknownQuarantineBlocksAutoRequeueAndReconcileIsIdempotent` (`A11`), `TestLegacyClaimExcludesApprovalRowsAndOSSWorkerRequiresGate` (`A11`/`A14`), and `TestNoUnprotectedSMTPOrEnqueueBypassPaths` (`A14`).
4. **(PR #2c)** Are operator credentials, `/api/v1/approvals*` routes, and approve/reject/reconcile/restore-quarantine actions strictly excluded from MCP (`2025-11-25`, `2026-07-28`, `stdio`), Cloud mode, and non-TTY/piped CLI invocations, with deterministic terminal-escape sanitization, mandatory pre-worker restore quarantine, and zero-skip PG16 CI gating? Enforced by `TestApprovalRoleAndTransportIsolationMatrix` (`A01`), `TestApprovalStartupValidationMatrix` (`A02`), `TestApprovalAuthBoundaryAndCrossKeyRejection` (`A02`), `TestApprovalsCLISecurityAndTTYGuards` (`A13`), `TestApprovalsCLIEscapesANSIControlsAndBidiOverrides` (`A13`), and `TestApprovalRestoreQuarantinePreventsDoubleSendAfterWorkerRestart` (`A14`).
5. **(PR #2d)** Do the 4 non-owner PG16 roles (`nerve_proposer`, `nerve_decider`, `nerve_worker`, `nerve_cleaner`) execute the full approval → delivery → reconcile → cleanup lifecycle using PG16-compatible `FOR SHARE`/`FOR UPDATE` lock modes with zero mutual role inheritance, while remote mTLS, disk-quota pause, and out-of-dump deployment-generation fencing fail closed? Enforced by `TestFourRolePrivilegeMatrixAndFullLifecyclePools` (`A12`), `TestCleanerPreservesPendingQueuedStartedUnknownAndPrunesOldClosedPayloads` (`A12`), `TestOperatorMTLSListenerCertificateAndEKUEnforcement` (`A02`), `TestDiskQuotaPauseBlocksProposalsWhileKeepingOperatorDecisionsAvailable` (`A13`), and `TestDeploymentGenerationMismatchBlocksWorkerAndForcesRestoreQuarantine` (`A14`).

---

## Upgrade, Backup/Restore & Rollback Procedure

### Upgrading Existing OSS Installations (`5977b2c` → Protected Core 33)
1. **Preflight audit (breaking change check):** confirm deployment uses `send_reply` plain-text SMTP (no reliance on `compose_email`, HTML, attachments, Hybrid, or `AllowSendWithWarnings=true`).
2. **Quiesce & isolate:** stop all legacy `cortex`/`neuralmaild` API and worker instances; revoke or rotate old DB/SMTP credentials so legacy binaries cannot reconnect; take a verified `scripts/selfhost/backup.sh` dump.
3. **Drain/reconcile legacy outbox:** inspect any pre-upgrade `outbox_messages` in `queued`/`sending`; never retroactively fabricate `outbound_approvals` rows for legacy mail. Leave outbound worker disabled until resolved.
4. **Migrate & provision non-owner role + secrets:** generate separate `NERVE_RUNTIME_DB_PASSWORD`, `approver.key` (`0600` outside repo/agent container), and actor UUID configs; run one-shot `migrate` (`nerve-migrate up --scope all` + `nerve-migrate provision-runtime-role`) as the migration owner (`neuralmail`), creating `nerve_runtime` (`NOSUPERUSER NOBYPASSRLS`).
5. **Verify before enabling SMTP:** start `cortex` as `nerve_runtime` with `NM_MIGRATE_ON_START=verify` and `serve --with-worker=false`, verify Core 33 + role checks + read-only MCP + Operator Unix socket + one synthetic `pending_approval` → reject cycle, then enable worker (`--with-worker=true`) and verify one synthetic approved delivery.

### Backup & Restore Quarantine and Reconciliation (Zero Double-Send)
1. **Always restore into a new DB (`scripts/selfhost/restore.sh`) with outbound delivery disabled (`serve --with-worker=false`) and zero standalone workers running.**
2. **Why quarantine is mandatory:** a restored dump can contain `outbox_messages` rows in `status IN ('queued', 'sending')` with **no** `approval_attempts` row (or a `started` attempt) for messages that SMTP already delivered after the snapshot was taken. Because `reconcile` only accepts `outcome = 'unknown'`, enabling the worker without quarantine would double-send those rows!
3. **Run pre-delivery restore quarantine BEFORE enabling any worker:**
   - Run `neuralmail approvals fence-workers` (advancing `deployment_generation` and revoking any stale leases from the snapshot).
   - Run `neuralmail approvals quarantine-pending-dispatches` (invoking `QuarantinePendingDispatchesTx`): atomically transitions EVERY unstarted `queued`/`sending` approved outbox row into `approval_attempts(outcome='unknown', lease_id='restore-quarantine')` + `approval_events(kind='unknown', reason_code='backup_restore_quarantine')` + `outbox_messages(status='failed', last_error='approval_delivery_unknown')`, and transitions any lingering `started` attempt to `unknown` (`reason_code='backup_restore_quarantine'`).
   - (In PR `#2d`, startup detects the mismatch between DB `deployment_generation` and `/var/lib/nerve/deployment-generation.json` and automatically refuses to start outbound workers until restore quarantine + generation reconciliation completes.)
4. **Explicitly reconcile quarantined rows:** inspect external SMTP server logs for every quarantined `unknown` dispatch, execute `neuralmail approvals reconcile <id> --inbox <id> --dispatch <uuid> --evidence <uuid> --outcome sent|failed` for each confirmed row, rotate old agent/approver tokens, and ONLY THEN restart with `--with-worker=true`. Any still-unreconciled `unknown` row remains permanently unclaimable by the outbound worker (`0` automatic retries).

### Rollback Policy
- `0033` `-- +goose Down` is permitted **ONLY** when invoked by a migrator role with `rolsuper` or `rolbypassrls` (proven via `SET LOCAL row_security = off;`), under `ACCESS EXCLUSIVE` locks across all approval/outbox/fence tables, and ONLY when all 4 approval tables, `outbox_messages WHERE approval_id IS NOT NULL`, and active worker leases are verified completely empty.
- A table owner without `BYPASSRLS` is explicitly rejected so `FORCE ROW LEVEL SECURITY` can never mask existing rows.
- Once real approval decisions exist, roll forward with a corrective migration; rolling back to a pre-approval binary capable of direct unapproved send against the same DB is forbidden.

---

## Risk Register

| Slice | Risk | Impact | Mitigation |
|---|---|---|---|
| PR `#2a` | Core 33 DDL or `outbox.go` edits break Cloud Core 28/29 tests or `exact-mirror` sync | Blocks CI & Cloud sync | Keep `EffectiveMigrationWindow()` at `[29,29]`; gate `approval_id` SQL in mirrored `outbox.go` on Core 33 capability (`HasApprovalSchema`) + in-statement drift guard; keep `approvals.go` OSS-only; run `test_sync_manifest.sh`, `verify_migration_ownership.sh`, and `outbox_core28_test.go`. |
| PR `#2a` | `now()` inside transaction goes stale while waiting on row locks | Expired approval gets approved past TTL | Use `WITH tick AS MATERIALIZED (SELECT clock_timestamp() AS t)` in the final conditional `UPDATE` and post-lock expiry checks; proven via two-connection barrier test (`A06`). |
| PR `#2a` | Non-`BYPASSRLS` table owner runs `0033` `Down` under `FORCE ROW LEVEL SECURITY` | Emptiness check sees 0 rows and drops live audit data | Check `rolsuper OR rolbypassrls` AND run `SET LOCAL row_security = off;` + `ACCESS EXCLUSIVE` locks inside `-- +goose Down`; proven in `A14` (`TestApprovalMigration0033DownRefusesDataAndNonOwnerVisibility`). |
| PR `#2a` | Legacy worker with `ApprovalGate == nil` claims `approval_id IS NOT NULL` row on Core 33 | Unchecked/retried bypass of approval gate | Enforce `AND outbox.approval_id IS NULL` in Core 33 `ClaimOutboxMessages` + fail-closed `OutboxWorker.RequireApprovalGate` (`A11`/`A14`). |
| PR `#2a` | PG16 tests silently skip in CI when Postgres is absent | False-green CI proving zero DB invariants | Mandatory `approval-gate-pg16` job in `.github/workflows/ci.yml` with `NERVE_REQUIRE_PG_TESTS=1` (`t.Fatalf`) + `go test -json` zero-skip verifier. |
| PR `#2b` | Worker pauses (SIGSTOP/GC) after `COMMIT started`, wakes up after `reconcile(failed)` and dials SMTP | Duplicate or unauthorized external send | Strict timeout separation (`smtp_attempt_timeout < attempt_quarantine_delay`), live `approval_worker_leases` + `deployment_generation` re-checked right before `net.DialContext`, and pre-reconcile active-worker refusal; proven via deterministic barrier test (`A11` `TestPausedWorkerAfterStartCommitNeverDialsSMTPPostReconcile`). |
| PR `#2b` | Concurrent inbound email splits `To` and `In-Reply-To`/`References` across two parents | Reply sent to wrong recipient or broken thread | Lock thread (`FOR SHARE`) and derive both `to_address` and threading headers from one immutable `parent_message_id`, re-checked at approval (`A05`, `A10`). |
| PR `#2b` | `smtp_outbound.go` skips missing `AUTH`, misclassifies `STARTTLS` refusal, or marks post-`250` `QUIT` error as `unknown` | Plaintext/unauth send or spurious quarantine | Phase-tracked `ProvenNotAccepted` vs `Ambiguous` classification; fail closed before `MAIL FROM` on missing `AUTH`/`STARTTLS`; treat `QUIT` error after `DATA 250` as `sent` (`A09`, `A10`, `A11`). |
| PR `#2b` | `cmd/neuralmail` `seed`/`send-test` or stray helper calls SMTP directly | Approval bypass from host/container CLI | Restrict `seed`/`send-test` to isolated local sandbox targets and enforce static AST audit test (`A14`). |
| PR `#2c` | Backup restored with `queued`/`sending` approved rows double-sends when worker restarts | Duplicate external email after disaster recovery | Mandatory pre-worker `quarantine-pending-dispatches` moving all unstarted/started rows to `unknown` (`backup_restore_quarantine`) before worker starts; tested end-to-end with worker restart in `A14` (`TestApprovalRestoreQuarantinePreventsDoubleSendAfterWorkerRestart`). |
| PR `#2c` | Non-owner `nerve_runtime` in Compose cannot run `apply-to-max` on clean install | Broken Compose bootstrap or revert to superuser | Dedicated one-shot `migrate` service running as `neuralmail` + provisioning `nerve_runtime`, while `cortex` waits on `service_completed_successfully` and uses `NM_MIGRATE_ON_START=verify` (`A14`). |
| PR `#2c` | Existing MCP clients (`2025-11-25`/`2026-07-28`) or self-host tests break on default cutover | Client contract / CI regression | Closed `oneOf` output schema in both profiles, Cloud wire goldens preserved, OSS goldens + `selfhost_outbound_test.go`/`selfhost_access_test.go`/`selfhost_smoke.py` updated in the exact cutover PR `#2c` (`A01`–`A03`). |
| PR `#2c` | Prompt-injected email body contains ANSI/bidi escapes tricking operator in CLI | Operator approves spoofed email | Untrusted content escaping (ANSI/CSI/OSC, C0/C1, bidi runes), untruncated full card display, explicit TTY approval-ID entry with default reject, no `--yes`, and exact `content_sha256` submission (`A13`). |
| PR `#2d` | `nerve_worker` executes `FOR UPDATE` on `outbound_approvals` without `UPDATE` privilege | Runtime `permission denied` failure under 4-role split | Explicit PG16 lock-mode matrix using `FOR SHARE` for `SELECT`-only roles (`nerve_worker` on `outbound_approvals`, `nerve_decider` on `approval_attempts`, all roles on `inboxes`/`threads`); verified by real 4-pool E2E lifecycle test (`A12` `TestFourRolePrivilegeMatrixAndFullLifecyclePools`). |
| PR `#2d` | Payload retention cleaner deletes `unknown` or `pending` snapshot prematurely | Loss of audit/reconciliation context | Cleaner SQL strictly whitelists closed non-approved statuses or finalized `sent`/`failed`/reconciled attempts past 7d cutoff; dedicated `nerve_cleaner` role has zero write privileges on `outbound_approvals`/`outbox_messages` (`A12`). |
