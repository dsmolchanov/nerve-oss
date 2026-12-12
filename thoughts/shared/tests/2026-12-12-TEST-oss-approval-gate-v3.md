---
date: 2026-12-12
revision: v3.1
repository: nerve-oss
status: approved
plan: thoughts/shared/plans/2026-12-12-oss-approval-gate-v3.md
source_commit: 5977b2c80169c6bb724a8b136bcee214f0dd6d81
---

# OSS Outbound Approval Gate (v3.1) — Red-Phase Test Specification (`A01`–`A14`)

Authoritative test plan for [2026-12-12-oss-approval-gate-v3.md](../plans/2026-12-12-oss-approval-gate-v3.md) covering all 14 release acceptance groups (`A01`–`A14`) from v3 §10, all v3.1 hardening controls (restore quarantine, pre-dial worker-generation fencing, `BYPASSRLS` rollback visibility proof, PG16 4-role `FOR SHARE`/`FOR UPDATE` pools, legacy claim exclusion, Compose `migrate` + `nerve_runtime`, mandatory PG16 CI zero-skip gating, SMTP `AUTH`/`STARTTLS`/`QUIT` edge cases, and PR `#2d` mTLS / disk-quota / deployment-generation tests), plus existing repository regression gates.

**Mandatory CI Release Rule (Zero-Skip PG16 Gate):**
- In `.github/workflows/ci.yml`, job **`approval-gate-pg16`** (backed by a `postgres:16` service) runs ALL `A01`–`A14` test packages with `NERVE_REQUIRE_PG_TESTS=1` and `NM_REQUIRE_DB=1` (making `withTempDatabase` and every PG16 test helper call **`t.Fatalf`** instead of `t.Skipf` when PostgreSQL is unavailable).
- The CI job executes `go test -race -count=1 -json` and feeds the JSON event stream into `scripts/ci/verify_approval_gate_tests.py`, which **fails CI** if ANY required `A01`–`A14` test for the active PR slice is missing (`"Action":"pass"` absent) or skipped (`"Action":"skip"`).
- Local unit-only runs without PostgreSQL may skip DB tests ONLY when neither `NERVE_REQUIRE_PG_TESTS=1` nor `NM_REQUIRE_DB=1` is set. Publishing the approval guarantee in `README.md` is blocked until all 14 groups (`A01`–`A14`), `approval-gate-pg16`, and extended Docker smoke are green.

---

## Shared Test Harnesses

All concurrency, SMTP fault, RLS, CLI, and static-audit tests reuse five deterministic harnesses rather than ad-hoc sleeps or mocks:

1. **Dual-Connection PG16 Barrier Harness (`internal/store/approvals_concurrency_test.go`)** — used by `A05`, `A06`, `A08`, `A11`:
   - Allocates an isolated temp PG16 DB via `withTempDatabase(t, ...)` (`internal/store/migration_test.go:1072`, updated so `NERVE_REQUIRE_PG_TESTS=1` or `NM_REQUIRE_DB=1` calls `t.Fatalf` on ping failure instead of `t.Skipf`) and migrates to Core 33.
   - Provisions a non-owner `NOSUPERUSER NOBYPASSRLS` runtime role (cleaned up with `fixtureRoleCleanup` from `internal/store/fixture_role_cleanup_test.go`).
   - Opens two independent `*sql.DB` / `*sql.Conn` pools (`connA`, `connB`, each `MaxOpenConns(1)`) so PostgreSQL row locks (`FOR SHARE` / `FOR UPDATE`) and `READ COMMITTED` visibility races execute authentically.
   - Coordinates goroutines with Go channel barriers (`entered`, `locked`, `release`, `done`) + bounded `5s` deadman timeouts; no `time.Sleep` for race ordering (except explicit clock-advance / TTL wait where testing `clock_timestamp() >= expires_at` after lock wait).

2. **Controlled Fault-Injecting SMTP Server & Counter Harness (`internal/emailtransport/outbox_worker_approval_test.go`)** — used by `A04`, `A09`, `A10`, `A11`, `A14`:
   - In-process loopback TCP SMTP server implementing RFC 5321 (`EHLO`, configurable `STARTTLS` / TLS cert / `AUTH`, `MAIL FROM`, `RCPT TO`, `DATA`, `QUIT`) with programmable fault hooks:
     - `OmitAuthExtension()` (advertises `EHLO` without `AUTH`)
     - `OmitStartTLSExtension()`, `FailOnStartTLS(code)` (`454`/`500` or broken TLS handshake)
     - `FailOnMailFrom(code)`, `FailOnRcptTo(code)`, `FailOnDataCmd(code)` (proven pre-DATA 4xx/5xx refusal)
     - `DropDuringDataBeforeDot()`, `FailOnDataDot(code)` (explicit 4xx/5xx after `.`)
     - `DropAfter250BeforeClientRead()` / `HoldAfterDataAccept(blockCh)` (server accepted DATA and recorded message, but client sees EOF/timeout)
     - `DropOnQuit()` / `FailOnQuit(code)` (DATA `250 OK` already delivered to client, `QUIT` fails or disconnects)
   - Separately tracks atomic counters:
     - `adapterCalls` (number of times `OutboundAdapter.SendMessage` was invoked)
     - `tcpDials` (number of TCP connections accepted by the SMTP server)
     - `acceptedDATA` (number of messages accepted past `<CRLF>.<CRLF>` by the SMTP server)
     - `outboxRows` (SQL count in `outbox_messages`)
     - `outboundMessageRows` (SQL count in `messages WHERE direction = 'outbound'`; inbound seed messages strictly excluded!)
     - `decisionEvents` (SQL count in `approval_events WHERE kind IN ('approved','rejected','cancelled','expired','invalidated')`)
   - Integration smoke (`A09`, `A14`) additionally verifies actual Mailpit receipt via `/api/v1/messages` + decoded MIME headers/body.

3. **Non-Owner PG16 RLS & 4-Role Pool Harness (`internal/store/approvals_rls_test.go`, `internal/store/approvals_roles_test.go`)** — used by `A12`, `A14`:
   - Migrates as owner role, creates non-owner `NOSUPERUSER NOBYPASSRLS` runtime role(s), grants exact migration runtime privileges, opens `*Store` as each non-owner role, and cleans up via `fixtureRoleCleanup`.
   - Verifies `SELECT` (`0` rows), `UPDATE`/`DELETE` (`RowsAffected() == 0`, zero rows modified), and `INSERT` (PostgreSQL RLS violation SQLSTATE `42501`) under missing GUCs, wrong `app.cloud_mode`, wrong `org_id`, wrong `inbox_id`, and connection-pool reuse after `RunInApprovalScope`.
   - Extended in PR `#2d` to open **4 real independent non-owner PG16 pools** (`nerve_proposer`, `nerve_decider`, `nerve_worker`, `nerve_cleaner`) executing the full lifecycle end-to-end.

4. **PTY + Non-TTY CLI Security Harness (`cmd/neuralmail/approvals_cli_test.go`)** — used by `A13`:
   - Starts the real Unix-socket Operator API in `t.TempDir()` (`0700` dir, `0600` socket, `0600` approver key file).
   - Drives CLI commands both via a real pseudo-terminal (`pty`) and via non-TTY pipes (`bytes.Buffer` stdin/stdout) to assert interactive TTY enforcement, default-reject behavior, ANSI/CSI/OSC/C0/C1/bidi output sanitization, no-redirect / no-proxy transport, and exact `content_sha256` submission.

5. **Static AST Bypass Audit (`internal/tools/approval_bypass_audit_test.go`)** — used by `A14`:
   - Uses `go/parser` + `go/ast` over every non-test `.go` file in the repository to enumerate ALL call sites of:
     - `net/smtp` (`smtp.NewClient`, `smtp.SendMail`, `smtp.Dial`)
     - `OutboundAdapter.SendMessage`
     - `(*store.Store).EnqueueOutboxMessage`
     - `(*store.Store).InsertMessage`
   - Asserts every call site belongs to an explicit allowlist (e.g., `internal/emailtransport/providers/smtp/smtp_outbound.go`, `internal/emailtransport/outbox_worker.go`, guarded local-only `cmd/neuralmail/main.go` `seed`/`send-test`, and Cloud/non-protected branches in `internal/tools/service.go`) so no unguarded path can slip in unnoticed.

---

## Release Acceptance Matrix (`A01`–`A14`)

### A01 — Role Matrix & Protocol Surface Isolation
- **Owning PR Slice:** `#2c` (service-level role rules unit-tested in `#2b`)
- **Test Files & Functions:**
  - `internal/mcp/approval_contract_test.go`:
    - `TestApprovalRoleAndTransportIsolationMatrix`
    - `TestHiddenComposeToolDirectInvocationDenied`
    - `TestOperatorReadOnlyRoleCannotCreateCancelOrReadApprovals`
    - `TestDualProfileSchemasAndStructuredOutputsMatch`
- **Matrix Covered:**
  - Principals: `agentA` (inbox 1), `agentB` (same inbox 1), `agentOtherInbox` (inbox 2), `agentOtherOrg` (org B), `owner` (with owner actor UUID), `operator_ro`, anonymous/unauthenticated, and separate `operator` (approver key).
  - Transports: HTTP MCP `2025-11-25` (`legacy`), HTTP MCP `2026-07-28` (`modern`), and `mcp-stdio` (both with explicit trusted agent binding and unbound).
- **Pass/Fail Assertions:**
  - `tools/list` on all three MCP transports NEVER advertises `compose_email`, `approve`, `reject`, `reconcile`, `fence-workers`, or `quarantine-pending-dispatches`; for `operator_ro`, `tools/list` advertises ONLY `list_threads`, `get_thread`, `search_inbox`.
  - Direct `tools/call` to `compose_email` returns `agent_capability_disabled` (non-retryable) in both legacy `error.data` and modern `structuredContent.error`, creating 0 DB rows.
  - `agentA` can create, list, inspect, and cancel ONLY its own approvals in inbox 1; `agentB` (same inbox), `agentOtherInbox`, and `agentOtherOrg` receive `approval_not_found` (identical to nonexistent UUID) on `get_approval_status` and `cancel_pending_approval`, and see 0 foreign rows in `list_pending_approvals`.
  - `owner` over MCP can create/read/cancel only its own requests in an explicitly selected inbox, and can NEVER approve/reject.
  - `operator_ro` receives `agent_capability_disabled` on `send_reply`, `list_pending_approvals`, `get_approval_status`, `cancel_pending_approval`, while retaining read access to assigned inboxes.
  - Unbound `mcp-stdio` and anonymous HTTP requests are denied outbound and approval mutations (never inheriting owner).
  - Only authenticated `operator` via Operator API can approve/reject/reconcile/fence/quarantine, and ONLY for another actor's approval in assigned inboxes.

### A02 — Authentication Boundary, Startup Validation, Secret Rotation & Remote mTLS
- **Owning PR Slice:** `#2c` (auth boundary & startup validation), `#2d` (remote mTLS listener)
- **Test Files & Functions:**
  - `internal/config/approval_config_test.go`:
    - `TestApprovalStartupValidationMatrix`
    - `TestApproverKeyFilePermissionsSymlinkAndRepoPathChecks`
  - `internal/app/operator_api_test.go`:
    - `TestApprovalAuthBoundaryAndCrossKeyRejection`
    - `TestApprovalKeyRotationPreservesActorUUIDAndRevocationBlocksImmediately`
  - (PR `#2d`) `internal/app/operator_mtls_test.go`:
    - `TestOperatorMTLSListenerCertificateAndEKUEnforcement`
- **Pass/Fail Assertions:**
  - MCP key (`owner`, `agent`, `operator_ro`) presented to Operator API `/api/v1/approvals` → HTTP `403`.
  - Approver key presented to `/mcp` (`2025-11-25` and `2026-07-28`) → HTTP `401` (never authenticates MCP).
  - Missing, malformed, or **duplicate** `Authorization` headers on both `/mcp` and Operator API → HTTP `401`.
  - Loopback connection without credentials → HTTP `401` (no automatic localhost trust).
  - Operator routes `/api/v1/approvals*` on the MCP HTTP listener → HTTP `404` (never mounted there); in `Cloud.Mode == true`, no operator listener is created and direct handler returns `404`.
  - **Startup configuration refusal (`ValidateSelfhost()`):** FAILS closed before opening listeners/workers on: `approval_mode` ∈ `{"off","policy","unknown"}`, `approval_mode=required` + `allow_send_with_warnings=true` *(startup config check — distinct from `A03`'s in-memory service bypass defense)*, `approval_ttl` outside `[1m, 168h]`, `attempt_quarantine_delay < smtp_attempt_timeout + 30s`, missing approver key, both file + env approver key set simultaneously, approver key matching `APIKey` or any `LocalAPIKey`, duplicate `actor_id` UUID across roles/entries, missing `actor_id`, approver key file with mode `0644`/`0640`, symlinked approver key file, or approver key file inside repository root.
  - Key rotation keeping the same `actor_id` UUID preserves read/cancel ownership of prior pending approvals; key revocation immediately returns `401` and denies access to prior history; revoked initiator blocks pending approval from being approved (`A10`).
  - Compose/deployment test (`scripts/ci/test_selfhost_smoke.py` / smoke harness) verifies agent container environment has NO approver key file, NO Docker socket, and NO direct SMTP credentials.
  - **(PR `#2d` remote mTLS listener — `TestOperatorMTLSListenerCertificateAndEKUEnforcement`):**
    - Valid client certificate signed by configured client CA with `x509.ExtKeyUsageClientAuth` + valid approver bearer token → HTTP `200`.
    - Missing client certificate, certificate signed by untrusted CA, expired client certificate, or wrong-EKU certificate (e.g. `ExtKeyUsageServerAuth`-only without `ExtKeyUsageClientAuth`) → TLS handshake / connection rejected with `0` handler invocations.
    - Valid client certificate paired with a non-approver MCP key → HTTP `403`.

### A03 — Content Policy, Input Restrictions, In-Memory Warning Defense & Plain-Text MIME Preservation
- **Owning PR Slice:** `#2b` (unit/service), `#2c` (MCP pre-decode & schema)
- **Test Files & Functions:**
  - `internal/policy/policy_test.go`:
    - `TestPolicyLoadRejectsUncompilableRegexAndInvalidMetadata`
    - `TestPolicyEvaluateChecksBodySubjectAndDisplayName`
  - `internal/tools/approvals_decision_test.go`:
    - `TestProtectedOutboundDecisionMatrix`
    - `TestPlainTextWithHTMLTagsPreservesTextPlainMIME`
  - `internal/mcp/approval_contract_test.go`:
    - `TestUnsupportedFieldsRejectedBeforeAttachmentDecoding`
- **Pass/Fail Assertions:**
  - Clean plain-text `send_reply` → creates `pending` (`status: "pending_approval"`), `risk_flags: []`.
  - **Defense-in-depth in-memory `AllowSendWithWarnings=true` test** *(distinct from `A02`'s startup refusal in `ValidateSelfhost()`)*: directly constructing `tools.Service` in memory with `cfg.Security.AllowSendWithWarnings = true` forced on the struct (bypassing `ValidateSelfhost()`) and passing `needs_human_approval: false` on a reply that triggers a warning (e.g., missing required disclosure) MUST STILL block direct send, return `pending_approval` with `risk_flags: ["missing_disclosure"]`, and create `0` outbox rows!
  - Hard deny (forbidden phrase in body, subject, OR `from_name`) → `policy_blocked`, 0 approval/outbox rows.
  - Redaction trigger (e.g., SSN `\b\d{3}-\d{2}-\d{4}\b` in body, subject, OR `from_name`) → `policy_blocked` (never silently sends redacted text), 0 rows.
  - Broken policy file or invalid regex pattern → startup/load fails closed; outbound refused.
  - `compose_email`, non-empty `html`, non-empty `attachments` (including malformed base64 — MUST fail with `agent_capability_disabled` **before** base64 decode!), Hybrid/Resend inbox provider → `agent_capability_disabled`, 0 rows.
  - Control chars / CR / LF / NUL / invalid UTF-8 in subject/`from_name`/headers → rejected before DB write.
  - Plain-text body containing literal HTML tags (`<!DOCTYPE html><html><div>hello</div></html>`) when permitted by policy: becomes `pending`, and after approval + delivery, SMTP adapter emits `Content-Type: text/plain; charset=utf-8` (NOT `text/html` or `multipart/alternative` — `looksLikeHTML` disabled!).

### A04 — Zero Pre-Approval Egress & Post-Approval Tamper Detection
- **Owning PR Slice:** `#2a` (envelope/DB constraints), `#2b` (worker tamper checks), `#2c` (API)
- **Test Files & Functions:**
  - `internal/approval/envelope_test.go`:
    - `TestCanonicalEnvelopeV1GoldenSerialization`
    - `TestCanonicalEnvelopeTamperDetection`
  - `internal/store/approvals_test.go`:
    - `TestPendingRejectedCancelledExpiredInvalidatedProduceZeroOutbox`
    - `TestSQLConstraintsBlockSelfApprovalAndPendingFKLink`
  - `internal/emailtransport/outbox_worker_approval_test.go`:
    - `TestProtectedWorkerRefusesTamperedOutboxOrPayloadBeforeSMTP`
- **Pass/Fail Assertions:**
  - Pending (no action), rejected, cancelled, expired, and invalidated approvals produce `outboxRows == 0`, `outboundMessageRows == 0`, `adapterCalls == 0`.
  - Direct SQL attempt to insert into `outbox_messages` referencing a `pending` approval fails `approved_dispatch_fk` at `COMMIT`.
  - Direct SQL attempt to set `decided_by = requested_by` on `approved`/`rejected` fails CHECK constraint; attempt to mutate `content_sha256` or reopen terminal state fails `guard_approval_transition` trigger.
  - Operator `POST /approve` or `/reject` with mismatched `content_sha256` → HTTP `409`, approval remains `pending`, 0 outbox rows.
  - Tampering outbox row (`to`, `from`, `subject`, `text_body`, `in_reply_to_message_id`, `references`, `html_body`, or `provider`) or tampering `messages` row or altering route revision after approval → worker detects mismatch against `approval_payloads.canonical_bytes` + `content_sha256` **before** `StartAttempt`, `adapterCalls == 0`, visible failure recorded.

### A05 — Proposal Idempotency, Concurrent Creation & Parent-Message Drift
- **Owning PR Slice:** `#2a` (store), `#2b` (tools)
- **Test Files & Functions:**
  - `internal/store/approvals_concurrency_test.go`:
    - `TestConcurrentCreateApprovalSameKeyProducesSingleRow`
    - `TestCreateApprovalReplayBeforeAndAfterNewInboundAndDecision`
  - `internal/tools/approvals_decision_test.go`:
    - `TestCreateApprovalIdempotencyConflictAndParentChangeInvalidation`
- **Pass/Fail Assertions:**
  - Repeating `send_reply` with identical `(actor, thread_id, body, needs_human_approval, idempotency_key)` before and after a new inbound message arrives in the thread, after rejection/expiry/approval, or after simulated HTTP response drop: returns the exact same `approval_id` and its **current** state (never re-creating, never extending `expires_at`, never returning stale `queued` after `sent`/`failed`/`unknown`).
  - Two concurrent PG16 connections submitting identical create requests synchronized at barrier → exactly 1 `outbound_approvals` row, 1 `approval_payloads` row, 1 `requested` event; both callers receive the same `approval_id`.
  - Reusing the same `idempotency_key` with a different body or `thread_id` → `approval_idempotency_conflict`, original snapshot untouched.
  - Omitting `idempotency_key` or sending invalid characters/length (>128 or whitespace) → rejected (no legacy derived key fallback).
  - If a new inbound message arrives in the thread after proposal creation (changing the latest reply target `parent_message_id`), subsequent operator `approve` of the older approval transitions it to `invalidated` (HTTP `409`), creating 0 outbox rows and 0 SMTP calls.

### A06 — Decision Concurrency Races & Post-Lock `clock_timestamp()` Expiry
- **Owning PR Slice:** `#2a` (store), `#2c` (API)
- **Test Files & Functions:**
  - `internal/store/approvals_concurrency_test.go`:
    - `TestConcurrentDecisionsMatrix` (subtests: `approve_vs_approve`, `approve_vs_reject`, `approve_vs_cancel`, `approve_vs_expire`, `reject_vs_reject`)
    - `TestApproveWaitingOnLockPastTTLExpiresInsteadOfApproving`
- **Harness:** Two independent PG16 connections + channel barriers.
- **Pass/Fail Assertions:**
  - `approve_vs_approve` (same `content_sha256`): both succeed (`200`); exactly 1 `approved` event, 1 `outbox_messages` row, 1 outbound `messages` row; second returns `already_approved: true` with identical `dispatch_id`/`message_id`.
  - `reject_vs_reject` (same `content_sha256`): both succeed (`200`); second returns `already_rejected: true`; 1 `rejected` event, 0 outbox rows.
  - `approve_vs_reject`, `approve_vs_cancel`, `approve_vs_expire`: strictly serialized; exactly 1 terminal event in `approval_events` (`one_decision` unique index holds); loser receives `409` (`approval_already_resolved` or `approval_expired`); if `reject`/`cancel`/`expire` wins, `outboxRows == 0` and `outboundMessageRows == 0`.
  - **Lock-wait TTL race (`clock_timestamp()` proof):** `connA` acquires lock on a pending approval with short TTL (e.g., `created_at = now() - 60s, expires_at = now() + 1s`); `connB` starts `Approve` and blocks on `FOR UPDATE` until `clock_timestamp() >= expires_at`; `connA` rolls back (or releases lock); `connB` unblocks, checks `clock_timestamp()`, commits `status = 'expired'` + `expired` event, and returns `409` (`approval_expired`) with `outboxRows == 0`. (Explicitly catches any regression back to transaction-start `now()`!)

### A07 — Cross-Thread `content_hash` Isolation & Strict Outbox/Message Inserts
- **Owning PR Slice:** `#2a` (store), `#2b` (tools)
- **Test Files & Functions:**
  - `internal/store/approvals_test.go`:
    - `TestApprovalSameTextAcrossTwoThreadsNeverReusesOutboxID`
    - `TestApprovalStrictEnqueueAndMessageConflictRollback`
    - `TestProtectedRowsBlockedFromReplayAndResendMigration`
- **Pass/Fail Assertions:**
  - Two threads in the same inbox with identical recipient, subject, and reply body produce distinct `content_sha256` (due to `thread_id`, `parent_message_id`, `approval_id`).
  - When thread 1's approval is already active (`queued`/`sending`) in `outbox_messages` with matching `(inbox_id, content_hash)`: approving thread 2's approval hits strict `EnqueueApprovedOutboxMessage` conflict → returns `ErrApprovalDispatchConflict` (`approval_dispatch_conflict`, HTTP `409`), rolls back the entire approval transaction (`outbound_approvals.status` remains `pending`, 0 `approved` events, 0 message rows added, thread 1's outbox row untouched).
  - Pre-existing collision on `messages(inbox_id, provider_message_id)` or `outbox_messages(idempotency_key)` rolls back the entire approval transaction cleanly without reassigning an existing message's `thread_id`.
  - `ReplayOutboxMessage` and `MigrateOutboxProviderToResend` refuse/exclude rows with `approval_id IS NOT NULL`.

### A08 — Crash Atomicity Across SQL Steps, Audit Failure & Lost COMMIT Response
- **Owning PR Slice:** `#2a` (store), `#2b` (tools)
- **Test Files & Functions:**
  - `internal/store/approvals_test.go`:
    - `TestApprovalCommitFaultInjectionRollsBackAtomically`
    - `TestApprovalAuditWriteFailureAbortsDecision`
    - `TestApprovalLostCommitResponseConvergesIdempotently`
- **Pass/Fail Assertions:**
  - Fault hook aborting after each step inside the approval commit transaction (after `EnqueueApprovedOutboxMessage`, after `InsertApprovedOutboundMessage`, after conditional `UPDATE outbound_approvals`, or on `approval_events`/`audit_log` failure): rolls back the entire transaction — `outbound_approvals.status == 'pending'`, `outboxRows == 0`, `outboundMessageRows == 0`, `decisionEvents == 0`.
  - Simulating lost HTTP response after DB `COMMIT` succeeded: operator re-submitting `POST /approve` (with same `approval_id` + `content_sha256`) returns `200` with `already_approved: true` and the original `dispatch_id`/`message_id`, creating 0 duplicate outbox/message rows; if readback DB is temporarily unavailable, returns `503` (`approval_outcome_unknown`).

### A09 — End-to-End SMTP Success, Post-250 QUIT Tolerance, Restart Idempotency & MIME/Threading Fidelity
- **Owning PR Slice:** `#2b` (worker + SMTP), `#2c` (full E2E + Mailpit smoke)
- **Test Files & Functions:**
  - `internal/emailtransport/outbox_worker_approval_test.go`:
    - `TestProtectedWorkerHappyPathMIMEThreadingAndRestart` (includes subtest `drop_on_quit_after_250`)
  - `scripts/ci/selfhost_smoke.py` (extended in `#2c`)
- **Pass/Fail Assertions:**
  - Full cycle: inbound message with `Message-ID` + `References` → agent `send_reply` → `pending_approval` → operator `approve` → worker delivers to controlled SMTP server / Mailpit → worker process restarted → operator replays `approve` and agent replays `send_reply`.
  - Assertions: `adapterCalls == 1`, `acceptedDATA == 1`, `outboxRows == 1` (`status = 'sent'`), `outboundMessageRows == 1` (`id == outbox.id == dispatch_id`), `approval_attempts.outcome == 'sent'`, `approval_events` contains `requested`, `approved`, `started`, `sent`.
  - Decoded SMTP message verified byte-for-byte: `MAIL FROM` == `envelope_from`, `RCPT TO` == `[to_address]`, `From`, `To`, `Subject`, `Content-Type: text/plain; charset=utf-8`, exact plain-text body, `In-Reply-To == <parent>`, `References` ends with `<parent>` appearing exactly once.
  - **`QUIT` error / disconnect AFTER confirmed `DATA 250` (`drop_on_quit_after_250`):** using `DropOnQuit()` / `FailOnQuit(421)` after SMTP server returns `250 OK` to `<CRLF>.<CRLF>`, worker MUST record `approval_attempts.outcome == 'sent'`, `outbox_messages.status == 'sent'`, and `approval_events` `sent` — **NOT** `'unknown'`, **NOT** `'failed'`, and **NOT retried** (`adapterCalls == 1`, `acceptedDATA == 1`)!
  - Restarting worker and replaying `send_reply` / `approve` causes 0 additional SMTP calls and returns `status: "approved"`, `delivery_status: "sent"`, `message_id: dispatch_id`.

### A10 — Mid-Flight State Drift, Revocation Cutoff, SMTP AUTH/STARTTLS Enforcement & No Global Fallback
- **Owning PR Slice:** `#2b` (worker + tools + SMTP), `#2c` (auth/key revocation), `#2d` (cross-process config revision)
- **Test Files & Functions:**
  - `internal/tools/approvals_decision_test.go`:
    - `TestMidFlightDriftInvalidatesBeforeEnqueue`
  - `internal/emailtransport/outbox_worker_approval_test.go`:
    - `TestPreStartRevocationHoldSuppressionAndBrokenPerInboxSMTPPreventSend`
    - `TestPostStartRevocationCutoffSemantics`
- **Pass/Fail Assertions:**
  - Changing any of the following between proposal and approval: `AllowOutbound` disabled, initiator key revoked, policy modified/version bumped, new inbound parent arrived, `orgs.deleted_at` set non-NULL, `inboxes.status` changed away from `'active'`, inbox address changed, recipient added to `suppressions`, or per-inbox SMTP config broken/changed → approval transitions to `invalidated` (`409`), `outboxRows == 0`, `adapterCalls == 0`.
  - Changing any of the following between approval (`queued`) and `StartAttempt`: `outbox_delivery_holds` active, recipient suppressed, `orgs.deleted_at IS NOT NULL`, `inboxes.status != 'active'`, policy/route revision drifted, or per-inbox SMTP config decrypt/load failure → `StartAttempt` aborts **before** network I/O (`adapterCalls == 0`, `tcpDials == 0`), **never** falls back to global SMTP.
  - **SMTP `AUTH` & `STARTTLS` fail-closed transport checks:**
    - When `Username`/`Password` is configured and SMTP server `EHLO` omits `AUTH` (`OmitAuthExtension()`): `OutboundAdapter.SendMessage` fails closed BEFORE `MAIL FROM`/`DATA` with `ProvenNotAccepted` → `acceptedDATA == 0`, `approval_attempts.outcome = 'failed'`, never transmits unauthenticated mail, never retries.
    - When `RequireStartTLS=true` and SMTP server omits `STARTTLS` (`OmitStartTLSExtension()`) or rejects `STARTTLS` (`FailOnStartTLS(454)`) or fails TLS handshake: `OutboundAdapter.SendMessage` fails closed BEFORE `AUTH`/`MAIL FROM`/`DATA` with `ProvenNotAccepted` → `acceptedDATA == 0`, `approval_attempts.outcome = 'failed'`, never leaks credentials or body in cleartext, never retries.
  - Separate test explicitly verifying the revocation cutoff boundary (`TestPostStartRevocationCutoffSemantics`): once `StartAttempt` has committed `approval_attempts (outcome='started')` and SMTP `DATA` is in flight, concurrent revocation cannot retract an already-started external SMTP call, and no second attempt is ever started afterwards.

### A11 — Competing Workers, Pre-Dial Pause Fence, Single-Attempt SMTP Faults, Legacy Claim Exclusion & Reconcile
- **Owning PR Slice:** `#2a` (legacy claim isolation), `#2b` (worker + SMTP faults + pre-dial fence), `#2c` (operator reconcile/fence API)
- **Test Files & Functions:**
  - `internal/emailtransport/outbox_worker_approval_test.go`:
    - `TestCompetingWorkersNeverExceedOneSMTPAttempt`
    - `TestProtectedWorkerSMTPFaultMatrix` (subtests: `fail_before_start_commit`, `fail_after_start_before_dial`, `smtp_auth_missing_when_configured`, `smtp_starttls_unavailable_or_refused`, `smtp_550_rcpt_proven_refusal`, `smtp_451_data_dot_refusal`, `drop_during_data_before_250`, `drop_after_250_before_client_read`, `drop_on_quit_after_250`, `db_error_on_finish_after_250`, `stale_worker_paused_past_lease`)
    - `TestPausedWorkerAfterStartCommitNeverDialsSMTPPostReconcile`
    - `TestUnknownQuarantineBlocksAutoRequeueAndReconcileIsIdempotent`
    - `TestLegacyClaimExcludesApprovalRowsAndOSSWorkerRequiresGate`
- **Harness:** Dual PG16 connections + channel barriers + fault-injecting SMTP server.
- **Pass/Fail Assertions:**
  - **Exact per-phase SMTP call counters (never conflating pre-dial vs post-dial crashes):**
    - `fail_before_start_commit`: `adapterCalls == 0`, `tcpDials == 0`, `acceptedDATA == 0`.
    - `fail_after_start_before_dial` (crash/cancel strictly after `COMMIT` of `approval_attempts(started)` and BEFORE first SMTP dial): **`adapterCalls == 0`**, **`tcpDials == 0`**, **`acceptedDATA == 0`**, and row transitions to terminal **`unknown`** quarantine (`outbox_messages.status = 'failed'`, `last_error = 'approval_delivery_unknown'`, never retried)!
    - `smtp_auth_missing_when_configured` and `smtp_starttls_unavailable_or_refused`: `adapterCalls == 1`, **`acceptedDATA == 0`**, `approval_attempts.outcome == 'failed'`, `outbox_messages.status == 'failed'`, zero retry!
    - `smtp_550_rcpt_proven_refusal` and `smtp_451_data_dot_refusal`: `adapterCalls == 1`, `acceptedDATA == 0`, `approval_attempts.outcome == 'failed'`, `outbox_messages.status == 'failed'`, `approval_events` gets `failed`; subsequent worker polls do NOT claim or retry (`adapterCalls == 1`).
    - `drop_during_data_before_250`, `drop_after_250_before_client_read`, `db_error_on_finish_after_250`, `stale_worker_paused_past_lease`: `adapterCalls <= 1`; row enters `approval_attempts.outcome = 'unknown'` (immediately or via stale sweeper after `attempt_quarantine_delay`), `outbox_messages.status = 'failed'`, `last_error = 'approval_delivery_unknown'`.
    - `drop_on_quit_after_250`: `adapterCalls == 1`, `acceptedDATA == 1`, `approval_attempts.outcome == 'sent'`, `outbox_messages.status == 'sent'` (NOT `unknown`, NOT retried!).
  - **Dedicated deterministic late-worker barrier test (`TestPausedWorkerAfterStartCommitNeverDialsSMTPPostReconcile`):**
    1. Worker goroutine commits `approval_attempts(outcome='started', lease_id, worker_generation)` and blocks at a deterministic barrier strictly **between `StartAttempt` COMMIT and `VerifyPreDialFence` / `net.DialContext`**.
    2. First verify that while the worker lease is still live and within `attempt_quarantine_delay`, `POST /reconcile` is **rejected with HTTP `409`** (`approval_reconcile_blocked_active_worker`)!
    3. Fence the worker (`fence-workers`: revokes worker lease & advances `deployment_generation`) and transition the attempt to `unknown`, then run operator `reconcile(outcome='failed', evidence_id=...)` → succeeds (`200`).
    4. Release the paused worker goroutine from the barrier.
    5. Assert: paused worker hits `VerifyPreDialFence` (observing revoked lease / generation mismatch and/or expired `smtp_attempt_timeout`), aborts BEFORE any socket dial → **`adapterCalls == 0`**, **`tcpDials == 0`**, **`acceptedDATA == 0`**, and the reconciled `'failed'` state in DB remains untouched!
  - Two workers racing to claim/start the same dispatch (including worker 1 paused past `StaleLockAfter` while worker 2 attempts reclaim): `approval_attempts` PK + claim filter guarantee `adapterCalls <= 1` total.
  - Paused late worker waking up after stale sweeper marked `unknown` fails CAS and CANNOT overwrite `unknown` with `failed` or `sent`.
  - MCP `get_approval_status` and Operator `GET /api/v1/approvals/{id}` report `delivery_status: "unknown"` (attempt state takes priority over technical outbox `status = 'failed'`), and after reconciliation report the reconciled outcome (`"sent"` or `"failed"`).
  - Operator `POST /reconcile` with `evidence_id` and `outcome = "sent"` (or `"failed"`): requires `CanReconcile`, requires `outcome = 'unknown'` and fenced/stopped worker lease, executes `0` new SMTP calls; identical replay returns `200` idempotently; contradictory second reconcile returns `409` (`one_reconciliation` unique index).
  - **Legacy claim exclusion & fail-closed worker startup (`TestLegacyClaimExcludesApprovalRowsAndOSSWorkerRequiresGate`):**
    - On Core 33 with a mixed queue containing both legacy (`approval_id IS NULL`) and protected (`approval_id IS NOT NULL`) queued rows: calling legacy `ClaimOutboxMessages` returns **ONLY** the `approval_id IS NULL` rows, leaving every `approval_id IS NOT NULL` row untouched (`status = 'queued'`).
    - Calling `OutboxWorker.Run` with `RequireApprovalGate = true` and `ApprovalGate == nil` fails immediately with a non-nil error and executes `0` claims and `0` SMTP calls.

### A12 — Non-Owner RLS Enforcement, Pool Reuse, Immutable History & 4-Role Full-Lifecycle Pools
- **Owning PR Slice:** `#2a` (Core 33 RLS + single non-owner `nerve_runtime` role), `#2d` (4-role/4-pool privilege split)
- **Test Files & Functions:**
  - `internal/store/approvals_rls_test.go`:
    - `TestApprovalCore33MigrationAndRLS`
    - `TestApprovalRLSPoolReuseCannotLeakScope`
    - `TestApprovalPayloadUpdateAndTerminalDeleteRefused`
  - (PR `#2d`) `internal/store/approvals_roles_test.go`:
    - `TestFourRolePrivilegeMatrixAndFullLifecyclePools`
    - `TestCleanerPreservesPendingQueuedStartedUnknownAndPrunesOldClosedPayloads`
- **Pass/Fail Assertions:**
  - As non-owner `NOSUPERUSER NOBYPASSRLS` role (`nerve_runtime`):
    - Missing GUCs (`app.cloud_mode`, `app.current_org_id`, `app.approval_inbox_id`), `app.cloud_mode = 'true'`, foreign `org_id`, or foreign `inbox_id` across all 4 scoped approval tables (`outbound_approvals`, `approval_payloads`, `approval_events`, `approval_attempts`):
      - `SELECT` returns **`0` rows**.
      - `UPDATE` / `DELETE` succeeds with **`RowsAffected() == 0`** (`UPDATE 0` / `DELETE 0`, zero rows modified — matching exact PG16 RLS `USING` semantics!).
      - `INSERT` fails with PostgreSQL RLS policy violation error (**SQLSTATE `42501`**).
    - Reusing the exact same pooled PG connection immediately after `RunInApprovalScope` finishes sees `0` rows (transaction-local `set_config(..., true)` cleared on commit/rollback).
    - Attempting `UPDATE approval_payloads` or `DELETE` on terminal `outbound_approvals` / `approval_events` / `approval_attempts` fails (permission denied / trigger / FK `ON DELETE RESTRICT`).
    - Startup check (`VerifyNonOwnerRuntimeRole`) refuses to run protected OSS runtime as `rolsuper`, `rolbypassrls`, or table owner.
  - **(PR `#2d` real 4-pool full-lifecycle verification — `TestFourRolePrivilegeMatrixAndFullLifecyclePools`):**
    - Opens 4 real non-owner PG16 connection pools (`nerve_proposer`, `nerve_decider`, `nerve_worker`, `nerve_cleaner`) and runs the **complete end-to-end lifecycle** across them:
      1. `nerve_proposer` creates proposal (and exercises author cancel via `cancel_own_pending_approval` on a second request).
      2. `nerve_decider` approves (`outbound_approvals ... FOR UPDATE`, inserts `outbox_messages` + `messages` + `approval_events`).
      3. `nerve_worker` claims, verifies, starts (`outbound_approvals ... FOR SHARE` with `SELECT`-only privilege — proving PG16 compatibility without `UPDATE`!), finishes `sent` on one dispatch and `unknown` on a second dispatch.
      4. `nerve_decider` fences worker + reconciles the `unknown` dispatch (`approval_attempts ... FOR SHARE` with `SELECT`-only privilege + `approval_events(kind='reconciled')`).
      5. `nerve_cleaner` prunes `approval_payloads` past retention cutoff for closed/finalized/reconciled rows.
    - Negative privilege assertions: `nerve_proposer` gets PG `42501` attempting `INSERT outbox_messages` or direct `UPDATE outbound_approvals`; `nerve_worker` gets PG `42501` attempting `UPDATE outbound_approvals` or `UPDATE approval_payloads`; `nerve_decider` gets PG `42501` attempting `UPDATE outbox_messages` or `INSERT approval_attempts`; `nerve_cleaner` cannot touch `pending`/`queued`/`started`/unreconciled `unknown` payloads or write to `outbound_approvals`/`outbox_messages`; none of the 4 roles can `SET ROLE` to another (`pg_has_role` false).

### A13 — Quotas, Payload/JSON Bounds, Disk-Quota Fail-Safe, TTY-Only CLI, Terminal Injection & Secret Redaction
- **Owning PR Slice:** `#2a` (quotas/bounds), `#2c` (Operator API + TTY CLI + logging), `#2d` (disk-quota pause)
- **Test Files & Functions:**
  - `internal/store/approvals_test.go`:
    - `TestApprovalQuotasPerInboxPerActorAndPerMinute`
  - `internal/app/operator_api_test.go`:
    - `TestOperatorAPIBodySizeStrictJSONAndRateLimits`
    - `TestOperatorDecisionsRemainAvailableWhenCreateQueueFull`
    - `TestApprovalErrorLogsContainNoSecretsOrPII`
    - (PR `#2d`) `TestDiskQuotaPauseBlocksProposalsWhileKeepingOperatorDecisionsAvailable`
  - `cmd/neuralmail/approvals_cli_test.go`:
    - `TestApprovalsCLISecurityAndTTYGuards`
    - `TestApprovalsCLIEscapesANSIControlsAndBidiOverrides`
    - `TestApprovalsCLIRejectsRedirectsAndProxyEnv`
- **Pass/Fail Assertions:**
  - Quotas enforced under `LockOrgPolicy` + `inboxes FOR SHARE` after idempotency replay check: >100 pending/inbox, >20 pending/actor, or >30 new requests/min/actor → `approval_limit_exceeded` (`429`); existing idempotent replays and operator approve/reject/reconcile continue succeeding while queue is full!
  - **(PR `#2d` disk-quota pause — `TestDiskQuotaPauseBlocksProposalsWhileKeepingOperatorDecisionsAvailable`):** when the configured storage/disk-quota guard trips, new `send_reply` proposals fail closed with `approval_unavailable` (`503`, creating `0` DB rows), while existing idempotent reads and Operator `approve`, `reject`, and `reconcile` endpoints remain operational!
  - Body > 16 KiB or canonical envelope > 64 KiB → rejected; Operator POST > 64 KiB → HTTP `413`; `limit` outside `1..100` → `400`.
  - Operator POST with duplicate JSON keys (`{"inbox_id":"a","inbox_id":"b",...}`), unknown fields (e.g., `"text_body"`), multiple concatenated JSON objects, or trailing garbage → HTTP `400`.
  - Operator responses include `Cache-Control: no-store` and ZERO CORS (`Access-Control-Allow-Origin`) headers.
  - CLI `approve`/`reject`/`reconcile`/`fence-workers`/`quarantine-pending-dispatches` with piped stdin or non-TTY stdout → exits non-zero without calling Operator POST; CLI has NO `--yes`/`--force` flag; empty Enter at confirmation prompt aborts (default reject); wrong ID aborts; exact ID submits viewed card's `content_sha256` without re-fetching.
  - Email subject/body/parent containing ANSI CSI (`\x1b[31m`, `\x1b[2J`), OSC (`\x1b]8;;...\x07`), C0/C1 controls, and bidi overrides (`\u202e`, `\u2066`) are escaped before reaching stdout; full body is never truncated.
  - CLI ignores `HTTP_PROXY`/`HTTPS_PROXY` and refuses HTTP `301`/`302`/`307` redirects.
  - Captured log buffer across all error paths contains zero occurrences of approver key, MCP tokens, DB passwords, idempotency keys, email bodies, recipient addresses, or raw SQL/SMTP errors.

### A14 — Clean Install, Core 29→33 Upgrade, Non-`BYPASSRLS` Down Guard, Restore Quarantine, Generation Mismatch, Cloud & Static Bypass Audit
- **Owning PR Slice:** `#2a` (migration/upgrade/down/role separation), `#2b` (static bypass audit + `seed`/`send-test` guard + legacy claim exclusion), `#2c` (restore quarantine + Compose `migrate`/`nerve_runtime` smoke + Cloud isolation), `#2d` (deployment generation marker)
- **Test Files & Functions:**
  - `internal/store/approvals_migration_test.go`:
    - `TestApprovalMigrationCleanInstallAnd29To33Upgrade`
    - `TestApprovalMigration0033DownRefusesDataAndNonOwnerVisibility`
    - `TestApprovalMigrationVerifyRejectsCore29To32ForProtectedOSS`
    - `TestApprovalRestoreQuarantinePreventsDoubleSendAfterWorkerRestart`
    - (PR `#2d`) `TestDeploymentGenerationMismatchBlocksWorkerAndForcesRestoreQuarantine`
  - `internal/tools/approval_bypass_audit_test.go`:
    - `TestNoUnprotectedSMTPOrEnqueueBypassPaths`
    - `TestCLISeedAndSendTestRefuseNonIsolatedSMTP`
  - `scripts/ci/selfhost_smoke.py` & `scripts/ci/test_selfhost_smoke.py`
- **Pass/Fail Assertions:**
  - **Clean install & `Core 29 → Core 33` upgrade under real separate `migrator` + non-owner `nerve_runtime` roles (`TestApprovalMigrationCleanInstallAnd29To33Upgrade`):**
    - Clean empty DB: `migrator` (owner) applies Core `33` + Cloud `3` and runs `nerve-migrate provision-runtime-role` → non-owner `nerve_runtime` (`NOSUPERUSER NOBYPASSRLS`) connects with `NM_MIGRATE_ON_START=verify`, passes `VerifyProtectedApprovalSchema` + `VerifyNonOwnerRuntimeRole`, and completes a full proposal/approval cycle.
    - Existing DB at Core `29` (with pre-existing org/inbox/thread/messages/outbox rows): `migrator` upgrades cleanly `29 → 30 → 31 → 32 → 33` and provisions `nerve_runtime` → `nerve_runtime` connects with `NM_MIGRATE_ON_START=verify`; historical `outbox_messages` rows retain `approval_id IS NULL`, and protected OSS worker refuses to send them (`adapterCalls == 0`).
  - Protected OSS startup with `NM_MIGRATE_ON_START=verify` or `off` against Core `29`, `30`, `31`, or `32` refuses to start HTTP/stdio/worker (`TestApprovalMigrationVerifyRejectsCore29To32ForProtectedOSS`).
  - **`0033` `-- +goose Down` under `FORCE ROW LEVEL SECURITY` (`TestApprovalMigration0033DownRefusesDataAndNonOwnerVisibility`):**
    - **Non-`BYPASSRLS` table-owner refusal:** Create a table-owner role **without** `SUPERUSER` and **without** `BYPASSRLS`, populate rows in `outbound_approvals` / `approval_payloads` / `approval_events` / `approval_attempts` (hidden from default `SELECT` by `FORCE ROW LEVEL SECURITY`), and invoke `0033` `Down` as that table owner → MUST fail with visibility error (`lacks BYPASSRLS`), leaving Core at `33` and ALL tables/rows 100% intact!
    - **Non-empty data refusal:** As a `BYPASSRLS`/`SUPERUSER` migrator, `0033` `Down` refuses with `RAISE EXCEPTION` if ANY row exists in `outbound_approvals`, `approval_payloads`, `approval_events`, `approval_attempts`, `outbox_messages WHERE approval_id IS NOT NULL`, or active worker leases (leaving Core at `33` and data intact).
    - **Clean empty rollback:** As a `BYPASSRLS`/`SUPERUSER` migrator on empty approval tables (and zero active leases), `Down` succeeds cleanly, dropping all 6 Core 33 tables, `outbox_messages.approval_id`, `approved_dispatch_fk`, `one_dispatch`, trigger, and function, returning Core to `32`.
  - **Post-backup restore quarantine & zero double-send after worker restart (`TestApprovalRestoreQuarantinePreventsDoubleSendAfterWorkerRestart`):**
    1. Approve an email so `outbox_messages` is `queued` with `0` `approval_attempts` rows; capture a PostgreSQL dump/snapshot at that moment.
    2. Deliver the message on the live DB (`acceptedDATA == 1`, `approval_attempts.outcome = 'sent'`).
    3. Restore the dump into a fresh DB (`restore_verify`) where the row is back to `queued` with `0` `approval_attempts` rows, keeping outbound worker disabled (`--with-worker=false`).
    4. Execute `QuarantinePendingDispatches` (`neuralmail approvals quarantine-pending-dispatches`) → assert row atomically receives `approval_attempts(outcome='unknown', lease_id='restore-quarantine')`, `approval_events(kind='unknown', reason_code='backup_restore_quarantine')`, and `outbox_messages(status='failed', last_error='approval_delivery_unknown')`.
    5. Reconcile the quarantined row (`reconcile(outcome='sent', evidence_id=...)`) — and verify a second un-reconciled quarantined row remains `unknown`.
    6. Restart runtime **WITH outbound worker enabled** (`--with-worker=true`) and run multiple worker poll ticks → assert **`adapterCalls == 0`**, **`tcpDials == 0`**, **`acceptedDATA == 0`** (0 new SMTP calls!).
  - **(PR `#2d` deployment-generation mismatch — `TestDeploymentGenerationMismatchBlocksWorkerAndForcesRestoreQuarantine`):** when DB `approval_runtime_fence.deployment_generation` disagrees with the out-of-dump `/var/lib/nerve/deployment-generation.json` marker (stale binary or restored DB dump), worker startup fails closed (`0` SMTP calls) until restore quarantine runs and generation is explicitly reconciled/bumped.
  - Cloud mode (`cloud.mode = true`): `CompiledSchemaWindow` (`2:29:29`, `2:29:33`), `m2m_org`, `m2m_onboarding`, `EnqueueOutboxMessage`, `ClaimOutboxMessages`, and Core 28/29 tests remain 100% green and contract-identical.
  - Static AST audit (`TestNoUnprotectedSMTPOrEnqueueBypassPaths`) passes with zero unauthorized `net/smtp`, `SendMessage`, `EnqueueOutboxMessage`, or `InsertMessage` call sites; `cmd/neuralmail seed` and `send-test` refuse external SMTP hosts/recipients outside isolated sandbox (`TestCLISeedAndSendTestRefuseNonIsolatedSMTP`).

---

## Existing Repository Suites & Mandatory CI Gates That Must Remain Green

Every PR slice must keep these existing suites passing (and extend/update them where synchronized with the `#2c` default cutover):

| Suite / Command | File | Slice Requirement |
|---|---|---|
| CI job `approval-gate-pg16` (`NERVE_REQUIRE_PG_TESTS=1`, `NM_REQUIRE_DB=1`, `go test -race -count=1 -json` + `scripts/ci/verify_approval_gate_tests.py`) | `.github/workflows/ci.yml`, `scripts/ci/verify_approval_gate_tests.py` | Mandatory PG16 gate starting in `#2a`, expanding through `#2d` with zero missing or skipped `A01`–`A14` tests. |
| `go test ./internal/store -run '^TestEmbeddedMigrationInventory$' -count=1` | `internal/store/embedded_migrations_test.go` | Must pass in `#2a`–`#2d` (verifies embedded `0033` / `0034` SQL matches disk). |
| `go test ./internal/startup/... -count=1` | `internal/startup/schema_window_test.go` | Must keep `TestCompiledSchemaWindow` and `TestSuccessorStartupRejectsMutationModesBeforeDatabase` intact (`"" -> [29,29]`), adding protected OSS Core 33 & non-owner role tests in `#2a`. |
| `go test ./internal/store -run 'Core28\|Fence' -count=1` | `internal/store/outbox_core28_test.go`, `internal/store/outbox_fence_test.go` | Must pass in `#2a`–`#2d` (proves Core 28/29 legacy/Cloud outbox SQL is untouched by Core 33). |
| `go test ./cmd/neuralmaild -run 'TestSelfhost' -count=1` | `cmd/neuralmaild/selfhost_outbound_test.go`, `cmd/neuralmaild/selfhost_access_test.go` | Unchanged/green through `#2a`–`#2b`; updated in PR `#2c` (exact same PR as default cutover) to protected OSS approval flow + actor UUID keys. |
| `go test ./internal/mcp -run 'TestLegacy.*WireGolden\|TestDualProfile' -count=1` | `internal/mcp/legacy_golden_test.go`, `internal/mcp/dual_profile_artifact_test.go` | Unchanged/green through `#2a`–`#2b`; in PR `#2c`, pin Cloud wire goldens under `Cloud.Mode=true` and add OSS protected wire goldens. |
| `go test ./internal/app -run '^TestDebugAccessMatrix$' -count=1` | `internal/app/debug_access_test.go` | Must pass and be extended in `#2c` for `agent`/`operator_ro`/approver key refusal on `/debug` and Cloud 404. |
| `go test ./internal/config -run '^TestSelfhostBindRequiresExplicitExposure$' -count=1` | `internal/config/selfhost_test.go` | Must stay green alongside new approval config tests in `#2c`. |
| `scripts/ci/verify_migration_ownership.sh` | `scripts/ci/verify_migration_ownership.sh` | Must pass in `#2a`–`#2d` (no forbidden Cloud tokens in Core `0033`/`0034`). |
| `scripts/ci/test_sync_manifest.sh` | `scripts/ci/test_sync_manifest.sh` | Must pass in `#2a`–`#2d` (no `exact-mirror`/`cloud-only` overlap or unmirrored Cloud imports). |
| `scripts/ci/test_mcp_conformance.sh` | `scripts/ci/test_mcp_conformance.sh` | Must pass in `#2c` (pinned `2026-07-28` MCP conformance & ext-auth checks green). |
| `python3 scripts/ci/selfhost_smoke.py` + `scripts/ci/test_selfhost_smoke.py` | `scripts/ci/selfhost_smoke.py` | Extended in `#2c` with Compose `migrate` + `nerve_runtime` role check, agent → `pending_approval` → operator approve → Mailpit delivery, restart, retry, restore-quarantine + worker-enabled restart (0 duplicate SMTP), and credential-redaction checks. |

---

## Traceability Summary

| Acceptance Group | Primary Slice(s) | Primary Test File(s) |
|---|---|---|
| `A01` Role matrix & MCP/stdio surface | `#2b`, `#2c` | `internal/mcp/approval_contract_test.go` |
| `A02` Auth boundary, startup checks, rotation & mTLS | `#2c`, `#2d` | `internal/config/approval_config_test.go`, `internal/app/operator_api_test.go`, `internal/app/operator_mtls_test.go` |
| `A03` Policy, capability denials, in-memory warning defense & plain-text MIME | `#2b`, `#2c` | `internal/policy/policy_test.go`, `internal/tools/approvals_decision_test.go`, `internal/mcp/approval_contract_test.go` |
| `A04` Zero pre-approval egress & tamper checks | `#2a`, `#2b`, `#2c` | `internal/approval/envelope_test.go`, `internal/store/approvals_test.go`, `internal/emailtransport/outbox_worker_approval_test.go` |
| `A05` Proposal idempotency & parent drift | `#2a`, `#2b` | `internal/store/approvals_concurrency_test.go`, `internal/tools/approvals_decision_test.go` |
| `A06` Decision races & post-lock `clock_timestamp()` TTL | `#2a`, `#2c` | `internal/store/approvals_concurrency_test.go` |
| `A07` Cross-thread `content_hash` & strict inserts | `#2a`, `#2b` | `internal/store/approvals_test.go` |
| `A08` Step-by-step crash atomicity & lost COMMIT | `#2a`, `#2b` | `internal/store/approvals_test.go` |
| `A09` Happy-path SMTP, post-250 QUIT tolerance, MIME/threading & restart | `#2b`, `#2c` | `internal/emailtransport/outbox_worker_approval_test.go`, `scripts/ci/selfhost_smoke.py` |
| `A10` Mid-flight drift, revocation cutoff, SMTP AUTH/STARTTLS & no fallback | `#2b`, `#2c`, `#2d` | `internal/tools/approvals_decision_test.go`, `internal/emailtransport/outbox_worker_approval_test.go` |
| `A11` Competing workers, pre-dial pause fence, SMTP faults, legacy claim exclusion & reconcile | `#2a`, `#2b`, `#2c` | `internal/emailtransport/outbox_worker_approval_test.go` |
| `A12` Non-owner RLS (`UPDATE 0`/`42501`), pool reuse & 4-role full-lifecycle pools | `#2a`, `#2d` | `internal/store/approvals_rls_test.go`, `internal/store/approvals_roles_test.go` |
| `A13` Quotas, disk-quota pause, strict JSON, TTY CLI, ANSI/bidi & log safety | `#2a`, `#2c`, `#2d` | `internal/store/approvals_test.go`, `internal/app/operator_api_test.go`, `cmd/neuralmail/approvals_cli_test.go` |
| `A14` Clean/29→33 upgrade, non-`BYPASSRLS` Down, restore quarantine, generation mismatch, Cloud & AST audit | `#2a`, `#2b`, `#2c`, `#2d` | `internal/store/approvals_migration_test.go`, `internal/tools/approval_bypass_audit_test.go`, `scripts/ci/selfhost_smoke.py` |
