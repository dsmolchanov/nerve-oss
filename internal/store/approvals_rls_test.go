package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"neuralmail/internal/startup"
	"neuralmail/internal/store"
)

func TestApprovalCore33MigrationAndRLS(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Startup role verification: superuser MUST be refused, non-owner runtime role MUST pass!
		if err := startup.VerifyNonOwnerRuntimeRole(ctx, adminDB); err == nil {
			t.Fatal("VerifyNonOwnerRuntimeRole accepted superuser/table-owner role")
		}
		if err := startup.VerifyNonOwnerRuntimeRole(ctx, f.runtimeDB); err != nil {
			t.Fatalf("VerifyNonOwnerRuntimeRole rejected provisioned runtime role: %v", err)
		}
		if err := startup.VerifyProtectedApprovalSchema(ctx, f.runtimeDB); err != nil {
			t.Fatalf("VerifyProtectedApprovalSchema failed as runtime role: %v", err)
		}

		// Seed a complete set of rows across all 4 scoped tables + worker leases in (orgA, inboxA1).
		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-rls-a", "Re: RLS A", "rls body A", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval A: %v", err)
		}
		dec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve A: %v", err)
		}
		lease, err := f.st.RegisterWorkerLease(ctx, "rls-worker-1")
		if err != nil {
			t.Fatalf("register lease: %v", err)
		}
		if _, err := f.st.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
			OrgID:            f.orgID,
			InboxID:          f.inboxID,
			ApprovalID:       created.Approval.ID,
			DispatchID:       dec.DispatchID,
			LeaseID:          lease.LeaseID,
			WorkerGeneration: lease.WorkerGeneration,
			ActorID:          f.systemID,
		}); err != nil {
			t.Fatalf("start attempt A: %v", err)
		}

		// Seed a second org & second inbox to test cross-org and cross-inbox isolation.
		orgB := uuid.NewString()
		inboxA2 := uuid.NewString()
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'org-b')`, orgB); err != nil {
			t.Fatalf("seed org B: %v", err)
		}
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO inboxes (id, org_id, address, status) VALUES ($1, $2, 'other@local.neuralmail', 'active')`, inboxA2, f.orgID); err != nil {
			t.Fatalf("seed inbox A2: %v", err)
		}

		// Also create a non-owner NOSUPERUSER NOBYPASSRLS role with full DML privileges on all
		// 6 Core 33 tables to prove pure PG16 FORCE ROW LEVEL SECURITY USING/WITH CHECK semantics
		// (UPDATE 0 / DELETE 0 / INSERT 42501) independent of REVOKE privilege checks!
		fullDMLRole := "nerve_rls_dml_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		fullDMLPass := "DmlPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
			CREATE ROLE %s WITH LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;
			GRANT USAGE ON SCHEMA public TO %s;
			GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE
				outbound_approvals, approval_payloads, approval_events, approval_attempts,
				approval_runtime_fence, approval_worker_leases
			TO %s;
			GRANT EXECUTE ON FUNCTION public.guard_approval_transition() TO %s;
		`, fullDMLRole, fullDMLPass, fullDMLRole, fullDMLRole, fullDMLRole)); err != nil {
			t.Fatalf("create full-DML non-owner role: %v", err)
		}
		t.Cleanup(func() {
			if err := store.CleanupFixtureRoleForApprovalTests(
				context.Background(),
				adminDB,
				fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, fullDMLRole, fullDMLRole),
			); err != nil {
				t.Errorf("cleanup fullDML role %s: %v", fullDMLRole, err)
			}
		})
		fullDMLDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, fullDMLRole, fullDMLPass)
		if err != nil {
			t.Fatalf("build fullDML dsn: %v", err)
		}
		fullDMLDB, err := store.OpenDB(fullDMLDSN)
		if err != nil {
			t.Fatalf("open fullDML db: %v", err)
		}
		defer fullDMLDB.Close()

		type gucCase struct {
			name      string
			cloudMode string
			orgID     string
			inboxID   string
		}
		invalidCases := []gucCase{
			{name: "missing_gucs"},
			{name: "cloud_mode_true", cloudMode: "true", orgID: f.orgID, inboxID: f.inboxID},
			{name: "wrong_org", cloudMode: "false", orgID: orgB, inboxID: f.inboxID},
			{name: "wrong_inbox", cloudMode: "false", orgID: f.orgID, inboxID: inboxA2},
		}

		scopedTables := []string{"outbound_approvals", "approval_payloads", "approval_events", "approval_attempts"}
		zeroHash := make([]byte, 32)

		assertPG42501 := func(t *testing.T, label string, err error) {
			t.Helper()
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("%s: expected PG SQLSTATE 42501, got %v", label, err)
			}
		}

		for _, dbCase := range []struct {
			name       string
			db         *sql.DB
			hasFullDML bool
		}{
			{name: "nerve_runtime", db: f.runtimeDB, hasFullDML: false},
			{name: "non_owner_full_dml", db: fullDMLDB, hasFullDML: true},
		} {
			for _, gc := range invalidCases {
				t.Run(dbCase.name+"/"+gc.name, func(t *testing.T) {
					runInGUC := func(fn func(tx *sql.Tx)) {
						tx, err := dbCase.db.BeginTx(ctx, nil)
						if err != nil {
							t.Fatalf("begin tx: %v", err)
						}
						defer tx.Rollback()
						if gc.cloudMode != "" {
							if _, err := tx.ExecContext(ctx, `SELECT set_config('app.cloud_mode', $1, true)`, gc.cloudMode); err != nil {
								t.Fatalf("set cloud_mode: %v", err)
							}
						}
						if gc.orgID != "" {
							if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, gc.orgID); err != nil {
								t.Fatalf("set current_org_id: %v", err)
							}
						}
						if gc.inboxID != "" {
							if _, err := tx.ExecContext(ctx, `SELECT set_config('app.approval_inbox_id', $1, true)`, gc.inboxID); err != nil {
								t.Fatalf("set approval_inbox_id: %v", err)
							}
						}
						fn(tx)
					}

					// 1. SELECT returns 0 rows on all 4 scoped tables.
					for _, tbl := range scopedTables {
						runInGUC(func(tx *sql.Tx) {
							var n int
							if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+tbl).Scan(&n); err != nil {
								t.Fatalf("SELECT %s: %v", tbl, err)
							}
							if n != 0 {
								t.Fatalf("SELECT %s returned %d rows, want 0", tbl, n)
							}
						})
					}

					// 2. UPDATE & DELETE return RowsAffected() == 0 under RLS USING clause.
					updateStmts := map[string]string{
						"outbound_approvals": `UPDATE outbound_approvals SET status = 'rejected', decided_at = clock_timestamp(), decided_by = '` + f.operatorID + `'`,
						"approval_payloads":  `UPDATE approval_payloads SET canonical_bytes = '\x01'`,
						"approval_events":    `UPDATE approval_events SET reason_code = 'x'`,
						"approval_attempts":  `UPDATE approval_attempts SET outcome = 'failed'`,
					}
					for _, tbl := range scopedTables {
						if !dbCase.hasFullDML && (tbl == "approval_payloads" || tbl == "approval_events") {
							continue
						}
						runInGUC(func(tx *sql.Tx) {
							res, err := tx.ExecContext(ctx, updateStmts[tbl])
							if err != nil {
								t.Fatalf("UPDATE %s under RLS: %v", tbl, err)
							}
							if n, _ := res.RowsAffected(); n != 0 {
								t.Fatalf("UPDATE %s affected %d rows, want 0", tbl, n)
							}
						})
					}
					if dbCase.hasFullDML {
						for _, tbl := range scopedTables {
							runInGUC(func(tx *sql.Tx) {
								res, err := tx.ExecContext(ctx, `DELETE FROM `+tbl)
								if err != nil {
									t.Fatalf("DELETE %s under RLS: %v", tbl, err)
								}
								if n, _ := res.RowsAffected(); n != 0 {
									t.Fatalf("DELETE %s affected %d rows, want 0", tbl, n)
								}
							})
						}
					}

					// 3. INSERT fails with SQLSTATE 42501 on all 4 scoped tables!
					runInGUC(func(tx *sql.Tx) {
						_, err := tx.ExecContext(ctx, `
							INSERT INTO outbound_approvals (
								id, org_id, inbox_id, tool_name, thread_id, requested_by,
								key_digest, request_sha256, content_sha256, policy_sha256,
								created_at, expires_at, status
							) VALUES (
								$1, $2, $3, 'send_reply', $4, $5,
								$6, $6, $6, $6,
								now(), now() + interval '1 hour', 'pending'
							)
						`, uuid.NewString(), f.orgID, f.inboxID, f.threadID, f.actorID, zeroHash)
						assertPG42501(t, "INSERT outbound_approvals", err)
					})
					runInGUC(func(tx *sql.Tx) {
						_, err := tx.ExecContext(ctx, `
							INSERT INTO approval_payloads (org_id, inbox_id, approval_id, canonical_bytes)
							VALUES ($1, $2, $3, '\x7b7d')
						`, f.orgID, f.inboxID, created.Approval.ID)
						assertPG42501(t, "INSERT approval_payloads", err)
					})
					runInGUC(func(tx *sql.Tx) {
						_, err := tx.ExecContext(ctx, `
							INSERT INTO approval_events (event_id, org_id, inbox_id, approval_id, actor_id, kind)
							VALUES ($1, $2, $3, $4, $5, 'requested')
						`, uuid.NewString(), f.orgID, f.inboxID, created.Approval.ID, f.actorID)
						assertPG42501(t, "INSERT approval_events", err)
					})
					runInGUC(func(tx *sql.Tx) {
						_, err := tx.ExecContext(ctx, `
							INSERT INTO approval_attempts (org_id, inbox_id, approval_id, dispatch_id, lease_id, worker_generation, outcome)
							VALUES ($1, $2, $3, $4, 'x', 1, 'started')
						`, f.orgID, f.inboxID, created.Approval.ID, uuid.NewString())
						assertPG42501(t, "INSERT approval_attempts", err)
					})
				})
			}
		}

		// Verify approval_runtime_fence and approval_worker_leases deny cloud_mode='true' and missing GUC.
		for _, mode := range []string{"", "true"} {
			tx, err := f.runtimeDB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin fence tx: %v", err)
			}
			if mode != "" {
				if _, err := tx.ExecContext(ctx, `SELECT set_config('app.cloud_mode', $1, true)`, mode); err != nil {
					t.Fatalf("set cloud_mode=%q: %v", mode, err)
				}
			}
			for _, tbl := range []string{"approval_runtime_fence", "approval_worker_leases"} {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+tbl).Scan(&n); err != nil {
					t.Fatalf("SELECT %s (mode=%q): %v", tbl, mode, err)
				}
				if n != 0 {
					t.Fatalf("SELECT %s (mode=%q) returned %d rows, want 0", tbl, mode, n)
				}
			}
			res, err := tx.ExecContext(ctx, `UPDATE approval_runtime_fence SET deployment_generation = deployment_generation + 1`)
			if err != nil {
				t.Fatalf("UPDATE approval_runtime_fence (mode=%q): %v", mode, err)
			}
			if n, _ := res.RowsAffected(); n != 0 {
				t.Fatalf("UPDATE approval_runtime_fence (mode=%q) affected %d rows, want 0", mode, n)
			}
			_, insErr := tx.ExecContext(ctx, `INSERT INTO approval_worker_leases (lease_id, worker_generation) VALUES ('cloud-lease', 1)`)
			assertPG42501(t, "INSERT approval_worker_leases mode="+mode, insErr)
			_ = tx.Rollback()
		}
	})
}

func TestApprovalRLSPoolReuseCannotLeakScope(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Single-connection pool guarantees the exact same PostgreSQL backend session is reused.
		pooled := openSingleConnRuntimeStore(t, ctx, f.runtimeDSN)

		created, err := pooled.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-pool-reuse", "Re: Pool", "pool body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}

		// Commit path: observe backend PID and visible row inside RunInApprovalScope.
		var scopedPID int
		if err := pooled.RunInApprovalScope(ctx, f.orgID, f.inboxID, func(scoped *store.Store) error {
			// Verify via GetApprovalForOperator inside scope.
			rec, err := scoped.GetApprovalForOperator(ctx, f.orgID, f.inboxID, created.Approval.ID)
			if err != nil || rec.ID != created.Approval.ID {
				return fmt.Errorf("expected visible row inside scope: rec=%+v err=%v", rec, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("scoped run: %v", err)
		}
		if err := pooled.DB().QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&scopedPID); err != nil {
			t.Fatalf("read backend pid: %v", err)
		}

		// Immediately reuse exact same pooled backend connection without RunInApprovalScope:
		// transaction-local set_config(..., true) MUST be cleared and 0 rows visible!
		var reusedPID int
		var cloudMode, orgSetting, inboxSetting string
		if err := pooled.DB().QueryRowContext(ctx, `
			SELECT pg_backend_pid(),
			       coalesce(current_setting('app.cloud_mode', true), ''),
			       coalesce(current_setting('app.current_org_id', true), ''),
			       coalesce(current_setting('app.approval_inbox_id', true), '')
		`).Scan(&reusedPID, &cloudMode, &orgSetting, &inboxSetting); err != nil {
			t.Fatalf("inspect reused connection GUCs: %v", err)
		}
		if reusedPID != scopedPID {
			t.Fatalf("expected same pooled backend pid %d, got %d", scopedPID, reusedPID)
		}
		if cloudMode != "" || orgSetting != "" || inboxSetting != "" {
			t.Fatalf("RLS GUCs leaked across pooled connection: cloud=%q org=%q inbox=%q", cloudMode, orgSetting, inboxSetting)
		}
		for _, tbl := range []string{"outbound_approvals", "approval_payloads", "approval_events", "approval_attempts"} {
			var n int
			if err := pooled.DB().QueryRowContext(ctx, `SELECT count(*) FROM `+tbl).Scan(&n); err != nil {
				t.Fatalf("SELECT %s on reused conn: %v", tbl, err)
			}
			if n != 0 {
				t.Fatalf("reused pooled connection saw %d rows in %s, want 0", n, tbl)
			}
		}

		// Also verify rollback path leaves zero GUC leakage!
		sentinel := errors.New("intentional rollback")
		_ = pooled.RunInApprovalScope(ctx, f.orgID, f.inboxID, func(scoped *store.Store) error {
			return sentinel
		})
		var postRollbackCount int
		if err := pooled.DB().QueryRowContext(ctx, `SELECT count(*) FROM outbound_approvals`).Scan(&postRollbackCount); err != nil {
			t.Fatalf("post-rollback query: %v", err)
		}
		if postRollbackCount != 0 {
			t.Fatalf("reused pooled connection after rollback saw %d rows, want 0", postRollbackCount)
		}
	})
}

func TestApprovalPayloadUpdateAndTerminalDeleteRefused(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-immutable", "Re: Immutable", "immutable body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}
		dec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		lease, err := f.st.RegisterWorkerLease(ctx, "immutable-worker")
		if err != nil {
			t.Fatalf("register lease: %v", err)
		}
		if _, err := f.st.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
			OrgID:            f.orgID,
			InboxID:          f.inboxID,
			ApprovalID:       created.Approval.ID,
			DispatchID:       dec.DispatchID,
			LeaseID:          lease.LeaseID,
			WorkerGeneration: lease.WorkerGeneration,
			ActorID:          f.systemID,
		}); err != nil {
			t.Fatalf("start attempt: %v", err)
		}

		// 1. As non-owner runtime role inside valid approval scope:
		//    UPDATE approval_payloads, UPDATE approval_events, and DELETE on all approval tables MUST fail with 42501.
		tx, err := f.runtimeDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `
			SELECT set_config('app.cloud_mode', 'false', true),
			       set_config('app.current_org_id', $1, true),
			       set_config('app.approval_inbox_id', $2, true)
		`, f.orgID, f.inboxID); err != nil {
			_ = tx.Rollback()
			t.Fatalf("set scope GUCs: %v", err)
		}
		_ = tx.Rollback()

		for _, stmt := range []struct {
			name string
			sql  string
			args []any
		}{
			{
				name: "update_approval_payloads",
				sql:  `UPDATE approval_payloads SET canonical_bytes = '\x7b7d' WHERE approval_id = $1`,
				args: []any{created.Approval.ID},
			},
			{
				name: "delete_approval_payloads",
				sql:  `DELETE FROM approval_payloads WHERE approval_id = $1`,
				args: []any{created.Approval.ID},
			},
			{
				name: "update_approval_events",
				sql:  `UPDATE approval_events SET reason_code = 'tamper' WHERE approval_id = $1`,
				args: []any{created.Approval.ID},
			},
			{
				name: "delete_approval_events",
				sql:  `DELETE FROM approval_events WHERE approval_id = $1`,
				args: []any{created.Approval.ID},
			},
			{
				name: "delete_outbound_approvals",
				sql:  `DELETE FROM outbound_approvals WHERE id = $1`,
				args: []any{created.Approval.ID},
			},
			{
				name: "delete_approval_attempts",
				sql:  `DELETE FROM approval_attempts WHERE dispatch_id = $1`,
				args: []any{dec.DispatchID},
			},
		} {
			t.Run(stmt.name, func(t *testing.T) {
				tx, err := f.runtimeDB.BeginTx(ctx, nil)
				if err != nil {
					t.Fatalf("begin tx: %v", err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, `
					SELECT set_config('app.cloud_mode', 'false', true),
					       set_config('app.current_org_id', $1, true),
					       set_config('app.approval_inbox_id', $2, true)
				`, f.orgID, f.inboxID); err != nil {
					t.Fatalf("set scope: %v", err)
				}
				_, execErr := tx.ExecContext(ctx, stmt.sql, stmt.args...)
				var pgErr *pgconn.PgError
				if !errors.As(execErr, &pgErr) || pgErr.Code != "42501" {
					t.Fatalf("%s: expected PG 42501 permission denied, got %v", stmt.name, execErr)
				}
			})
		}

		// 2. Even as superuser/owner, DELETE FROM outbound_approvals is blocked by ON DELETE RESTRICT FKs,
		//    and mutating terminal approval fields is blocked by guard_approval_transition().
		_, delErr := adminDB.ExecContext(ctx, `DELETE FROM outbound_approvals WHERE id = $1`, created.Approval.ID)
		var pgErr *pgconn.PgError
		if !errors.As(delErr, &pgErr) || pgErr.Code != "23503" {
			t.Fatalf("expected FK ON DELETE RESTRICT 23503 on terminal outbound_approvals delete, got %v", delErr)
		}
		badHash := sha256.Sum256([]byte("tampered"))
		_, trigErr := adminDB.ExecContext(ctx, `UPDATE outbound_approvals SET content_sha256 = $2 WHERE id = $1`, created.Approval.ID, badHash[:])
		if trigErr == nil || !strings.Contains(trigErr.Error(), "approval_transition") {
			t.Fatalf("expected trigger refusal on terminal outbound_approvals update, got %v", trigErr)
		}
	})
}
