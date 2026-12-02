# Recipient allowance refusal through pgx · 2 December 2026

The original `Store.ReserveRecipients` left two reservation rows totalling three recipients against a period counter of one. After the fix, the same committed transaction left one row for one recipient. A second independent run reproduced both outcomes. [Issue #124](https://github.com/dsmolchanov/nerve-oss/issues/124) · [Go method](../../../internal/store/recipient_ledger.go)

| Go implementation and checkpoint | Period units reserved | Reservation rows | Ledger units |
|---|---:|---:|---:|
| Before, first commit | 1 | 2 | 3 |
| After, first commit | 1 | 1 | 1 |
| After, replay both requests and commit again | 1 | 1 | 1 |

Both runs used Go 1.25.13, the repository's `database/sql` configuration with pgx 5.9.2 in extended-protocol Exec mode, and PostgreSQL 19.0 compiled for WASM in PGlite 0.6.1. A temporary adapter connected pgx to one in-memory backend over anonymous pipes. It acknowledged startup of the already authenticated local session and forwarded query and transaction frames to PostgreSQL. This exercises the Go method, the driver, SQL execution and committed visibility on one connection. Independent-session contention and server authentication require the native fixture.

The fixture applied the up section of the [ledger migration](../../../internal/store/migrations/core/0030_recipient_ledger.sql) against a minimal organization table. With a period limit of one, the caller retained the transaction after a two-recipient request returned `ErrRecipientAllowanceExhausted`, reserved one recipient under a distinct outbox ID, and committed. The three columns above were read back after commit. On the fixed version a fresh transaction repeated both requests with the original IDs.

| Evidence input | SHA-256 |
|---|---|
| Baseline method file at `5977b2c80169c6bb724a8b136bcee214f0dd6d81` | `34457cc76054ea670b1b6c4877f384f6739e4a0fc534e887d45b840e36021cb8` |
| Fixed method file | `bb6ec4e85ccabe4c37f2686a32259bf4e67dad891d4ad51363c6d8d63dd8eedd` |
| Core migration 0030 | `df23e7c32b32345dbf374e5064f46525f2bfdaabf56e36a09ba93c61e296f985` |

The corresponding [repository regression](../../../internal/store/recipient_ledger_test.go) runs with a disposable native PostgreSQL test fixture configured via `NM_TEST_DB_DSN`. Check the verbose result for a passing test case. The results in the table came from the single-session PGlite run.

```sh
go test ./internal/store -run '^TestRecipientAllowanceRefusalLeavesOnlyAdmittedReservations$' -count=1 -v
```
