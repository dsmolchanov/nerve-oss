package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"neuralmail/internal/startup"
	"neuralmail/internal/store"
)

func TestApprovalMigrationCleanInstallAnd29To33Upgrade(t *testing.T) {
	t.Run("clean_install", func(t *testing.T) {
		store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
			migratorRole := "nerve_mig_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
			migratorPass := "MigPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			runtimeRole := "nerve_rt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
			runtimePass := "RtPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]

			// Create a dedicated non-superuser migrator role that owns schema public and holds CREATEROLE + BYPASSRLS.
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
				CREATE ROLE %s WITH LOGIN PASSWORD '%s' NOSUPERUSER BYPASSRLS CREATEROLE;
				GRANT ALL ON DATABASE "%s" TO %s;
				ALTER SCHEMA public OWNER TO %s;
			`, migratorRole, migratorPass, currentDBName(t, ctx, adminDB), migratorRole, migratorRole)); err != nil {
				t.Fatalf("create migrator role: %v", err)
			}
			t.Cleanup(func() {
				if err := store.CleanupFixtureRoleForApprovalTests(
					context.Background(),
					adminDB,
					fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, runtimeRole, runtimeRole),
				); err != nil {
					t.Errorf("cleanup runtime role %s: %v", runtimeRole, err)
				}
				if err := store.CleanupFixtureRoleForApprovalTests(
					context.Background(),
					adminDB,
					fmt.Sprintf(`REASSIGN OWNED BY %s TO current_user; DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, migratorRole, migratorRole, migratorRole),
				); err != nil {
					t.Errorf("cleanup migrator role %s: %v", migratorRole, err)
				}
			})

			migratorDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, migratorRole, migratorPass)
			if err != nil {
				t.Fatalf("migrator dsn: %v", err)
			}
			migratorDB, err := store.OpenDB(migratorDSN)
			if err != nil {
				t.Fatalf("open migrator db: %v", err)
			}
			defer migratorDB.Close()

			// Migrator runs apply-to-max for protected OSS (Core 33 + Cloud 3) and provisions non-owner runtime role.
			t.Setenv("NM_MIGRATE_ON_START", "apply-to-max")
			if err := startup.MigrateForMode(ctx, migratorDB, false, true); err != nil {
				t.Fatalf("migrator apply-to-max failed: %v", err)
			}
			if err := startup.ProvisionRuntimeRole(ctx, migratorDB, runtimeRole, runtimePass); err != nil {
				t.Fatalf("migrator ProvisionRuntimeRole failed: %v", err)
			}

			// Non-owner runtime connects with NM_MIGRATE_ON_START=verify and passes all checks.
			runtimeDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, runtimeRole, runtimePass)
			if err != nil {
				t.Fatalf("runtime dsn: %v", err)
			}
			runtimeStore, err := store.Open(runtimeDSN)
			if err != nil {
				t.Fatalf("open runtime store: %v", err)
			}
			defer runtimeStore.Close()

			t.Setenv("NM_MIGRATE_ON_START", "verify")
			if err := startup.MigrateForMode(ctx, runtimeStore.DB(), false, true); err != nil {
				t.Fatalf("runtime verify failed: %v", err)
			}
			if err := startup.VerifyProtectedApprovalSchema(ctx, runtimeStore.DB()); err != nil {
				t.Fatalf("VerifyProtectedApprovalSchema failed: %v", err)
			}
			if err := startup.VerifyNonOwnerRuntimeRole(ctx, runtimeStore.DB()); err != nil {
				t.Fatalf("VerifyNonOwnerRuntimeRole failed: %v", err)
			}
			if err := runtimeStore.RefreshOutboundFenceCapability(ctx); err != nil {
				t.Fatalf("refresh fence: %v", err)
			}
			if err := runtimeStore.RefreshApprovalSchemaCapability(ctx); err != nil {
				t.Fatalf("refresh approval capability: %v", err)
			}

			// Complete a full proposal -> approval -> attempt -> sent cycle as non-owner runtime role!
			orgID := uuid.NewString()
			inboxID := uuid.NewString()
			threadID := uuid.NewString()
			parentID := uuid.NewString()
			actorID := uuid.NewString()
			operatorID := uuid.NewString()
			systemID := uuid.NewString()
			seedGraph(t, ctx, migratorDB, orgID, inboxID, threadID, parentID)

			f := &approvalTestFixture{orgID: orgID, inboxID: inboxID, threadID: threadID, parentID: parentID, actorID: actorID}
			created, err := runtimeStore.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-clean-install", "Re: Clean", "clean install body", time.Time{}, time.Time{}))
			if err != nil {
				t.Fatalf("create approval: %v", err)
			}
			dec, err := runtimeStore.DecideApprovalTx(ctx, store.DecideApprovalParams{
				OrgID:                 orgID,
				InboxID:               inboxID,
				ApprovalID:            created.Approval.ID,
				Action:                store.ApprovalDecisionApprove,
				ActorID:               operatorID,
				ExpectedContentSHA256: &created.Approval.ContentSHA256,
			})
			if err != nil || dec.Outcome != store.ApprovalStatusApproved {
				t.Fatalf("approve: res=%+v err=%v", dec, err)
			}
			lease, err := runtimeStore.RegisterWorkerLease(ctx, "clean-install-worker")
			if err != nil {
				t.Fatalf("register lease: %v", err)
			}
			if _, err := runtimeStore.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
				OrgID:            orgID,
				InboxID:          inboxID,
				ApprovalID:       created.Approval.ID,
				DispatchID:       dec.DispatchID,
				LeaseID:          lease.LeaseID,
				WorkerGeneration: lease.WorkerGeneration,
				ActorID:          systemID,
			}); err != nil {
				t.Fatalf("start attempt: %v", err)
			}
			if err := runtimeStore.FinishApprovalAttemptTx(ctx, store.FinishApprovalAttemptParams{
				OrgID:             orgID,
				InboxID:           inboxID,
				ApprovalID:        created.Approval.ID,
				DispatchID:        dec.DispatchID,
				LeaseID:           lease.LeaseID,
				Outcome:           store.ApprovalAttemptSent,
				ActorID:           systemID,
				ProviderMessageID: "clean-smtp-1",
			}); err != nil {
				t.Fatalf("finish attempt: %v", err)
			}
			finalRec, err := runtimeStore.GetApprovalForOperator(ctx, orgID, inboxID, created.Approval.ID)
			if err != nil || finalRec.DeliveryStatus != store.ApprovalAttemptSent {
				t.Fatalf("final record delivery=%q err=%v", finalRec.DeliveryStatus, err)
			}
		})
	})

	t.Run("upgrade_29_to_33", func(t *testing.T) {
		store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
			migratorRole := "nerve_upg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
			migratorPass := "UpgPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			runtimeRole := "nerve_u_rt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			runtimePass := "URtPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]

			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
				CREATE ROLE %s WITH LOGIN PASSWORD '%s' NOSUPERUSER BYPASSRLS CREATEROLE;
				GRANT ALL ON DATABASE "%s" TO %s;
				ALTER SCHEMA public OWNER TO %s;
			`, migratorRole, migratorPass, currentDBName(t, ctx, adminDB), migratorRole, migratorRole)); err != nil {
				t.Fatalf("create migrator role: %v", err)
			}
			t.Cleanup(func() {
				if err := store.CleanupFixtureRoleForApprovalTests(
					context.Background(),
					adminDB,
					fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, runtimeRole, runtimeRole),
				); err != nil {
					t.Errorf("cleanup runtime role %s: %v", runtimeRole, err)
				}
				if err := store.CleanupFixtureRoleForApprovalTests(
					context.Background(),
					adminDB,
					fmt.Sprintf(`REASSIGN OWNED BY %s TO current_user; DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, migratorRole, migratorRole, migratorRole),
				); err != nil {
					t.Errorf("cleanup migrator role %s: %v", migratorRole, err)
				}
			})

			migratorDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, migratorRole, migratorPass)
			if err != nil {
				t.Fatalf("migrator dsn: %v", err)
			}
			migratorDB, err := store.OpenDB(migratorDSN)
			if err != nil {
				t.Fatalf("open migrator db: %v", err)
			}
			defer migratorDB.Close()

			// 1. Seed existing Core 29 + Cloud 3 DB with historical org/inbox/thread/messages/outbox row.
			if err := store.MigrateUpToCore(ctx, migratorDB, 29); err != nil {
				t.Fatalf("migrate core to 29: %v", err)
			}
			if err := store.MigrateUpToCloud(ctx, migratorDB, 3); err != nil {
				t.Fatalf("migrate cloud to 3: %v", err)
			}
			orgID := uuid.NewString()
			inboxID := uuid.NewString()
			threadID := uuid.NewString()
			parentID := uuid.NewString()
			seedGraph(t, ctx, migratorDB, orgID, inboxID, threadID, parentID)
			legacyOutboxID := uuid.NewString()
			if _, err := migratorDB.ExecContext(ctx, `
				INSERT INTO outbox_messages (id, org_id, inbox_id, provider, idempotency_key, "to", "from", subject, text_body, status, next_attempt_at)
				VALUES ($1, $2, $3, 'smtp', 'pre-upgrade-legacy', 'customer@example.test', 'support@local.neuralmail', 'Historical', 'pre-33 body', 'queued', now() - interval '1 minute')
			`, legacyOutboxID, orgID, inboxID); err != nil {
				t.Fatalf("seed legacy Core 29 outbox row: %v", err)
			}

			// 2. Upgrade cleanly 29 -> 30 -> 31 -> 32 -> 33 and provision non-owner runtime role.
			t.Setenv("NM_MIGRATE_ON_START", "apply-to-max")
			if err := startup.MigrateForMode(ctx, migratorDB, false, true); err != nil {
				t.Fatalf("upgrade 29->33 failed: %v", err)
			}
			ver, err := store.CurrentVersionCore(ctx, migratorDB)
			if err != nil || ver != startup.ProtectedOSSCoreVersion {
				t.Fatalf("upgraded version = %d err=%v, want %d", ver, err, startup.ProtectedOSSCoreVersion)
			}
			if err := startup.ProvisionRuntimeRole(ctx, migratorDB, runtimeRole, runtimePass); err != nil {
				t.Fatalf("provision runtime role after upgrade: %v", err)
			}

			// 3. Connect as non-owner runtime role and verify historical row has approval_id IS NULL
			//    and is NEVER claimed by ClaimApprovedOutboxMessages!
			runtimeDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, runtimeRole, runtimePass)
			if err != nil {
				t.Fatalf("runtime dsn: %v", err)
			}
			runtimeStore, err := store.Open(runtimeDSN)
			if err != nil {
				t.Fatalf("open runtime store: %v", err)
			}
			defer runtimeStore.Close()

			t.Setenv("NM_MIGRATE_ON_START", "verify")
			if err := startup.MigrateForMode(ctx, runtimeStore.DB(), false, true); err != nil {
				t.Fatalf("runtime verify after 29->33 upgrade: %v", err)
			}
			if err := startup.VerifyNonOwnerRuntimeRole(ctx, runtimeStore.DB()); err != nil {
				t.Fatalf("VerifyNonOwnerRuntimeRole after upgrade: %v", err)
			}

			var legacyApprovalID sql.NullString
			if err := migratorDB.QueryRowContext(ctx, `SELECT approval_id::text FROM outbox_messages WHERE id = $1`, legacyOutboxID).Scan(&legacyApprovalID); err != nil {
				t.Fatalf("inspect historical outbox row: %v", err)
			}
			if legacyApprovalID.Valid {
				t.Fatalf("historical outbox row unexpectedly received approval_id=%q", legacyApprovalID.String)
			}
			claimed, err := runtimeStore.ClaimApprovedOutboxMessages(ctx, 10, "protected-worker", time.Now().UTC().Add(time.Minute), 5*time.Minute)
			if err != nil {
				t.Fatalf("ClaimApprovedOutboxMessages: %v", err)
			}
			if len(claimed) != 0 {
				t.Fatalf("protected worker claimed historical pre-upgrade row: %+v", claimed)
			}
		})
	})
}

func TestApprovalMigration0033DownRefusesDataAndNonOwnerVisibility(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Seed real data into all 4 scoped tables + outbox_messages.approval_id.
		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-down-guard", "Re: Down", "down guard body", time.Time{}, time.Time{}))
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
		lease, err := f.st.RegisterWorkerLease(ctx, "down-worker")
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

		// 1. Non-BYPASSRLS table owner: FORCE ROW LEVEL SECURITY hides rows from default SELECT (count == 0),
		//    so 0033 Down MUST refuse with 'lacks BYPASSRLS' and leave Core at 33 + all data intact!
		ownerNoBypass := "nerve_own_nb_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		ownerPass := "OwnPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
			CREATE ROLE %s WITH LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS;
			GRANT ALL ON SCHEMA public TO %s;
			GRANT ALL ON ALL TABLES IN SCHEMA public TO %s;
			GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO %s;
			ALTER TABLE outbound_approvals OWNER TO %s;
			ALTER TABLE approval_payloads OWNER TO %s;
			ALTER TABLE approval_events OWNER TO %s;
			ALTER TABLE approval_attempts OWNER TO %s;
			ALTER TABLE approval_runtime_fence OWNER TO %s;
			ALTER TABLE approval_worker_leases OWNER TO %s;
			ALTER TABLE outbox_messages OWNER TO %s;
		`, ownerNoBypass, ownerPass, ownerNoBypass, ownerNoBypass, ownerNoBypass,
			ownerNoBypass, ownerNoBypass, ownerNoBypass, ownerNoBypass, ownerNoBypass, ownerNoBypass, ownerNoBypass)); err != nil {
			t.Fatalf("create non-BYPASSRLS table owner: %v", err)
		}
		t.Cleanup(func() {
			if err := store.CleanupFixtureRoleForApprovalTests(
				context.Background(),
				adminDB,
				fmt.Sprintf(`REASSIGN OWNED BY %s TO current_user; DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, ownerNoBypass, ownerNoBypass, ownerNoBypass),
			); err != nil {
				t.Errorf("cleanup ownerNoBypass role %s: %v", ownerNoBypass, err)
			}
		})

		ownerDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, ownerNoBypass, ownerPass)
		if err != nil {
			t.Fatalf("owner dsn: %v", err)
		}
		ownerDB, err := store.OpenDB(ownerDSN)
		if err != nil {
			t.Fatalf("open owner db: %v", err)
		}
		defer ownerDB.Close()

		// Prove FORCE RLS actually hides the rows from ownerNoBypass's default SELECT.
		var hiddenCount int
		if err := ownerDB.QueryRowContext(ctx, `SELECT count(*) FROM outbound_approvals`).Scan(&hiddenCount); err != nil {
			t.Fatalf("owner default select: %v", err)
		}
		if hiddenCount != 0 {
			t.Fatalf("expected FORCE RLS to hide rows from non-BYPASSRLS owner, saw %d", hiddenCount)
		}

		if err := store.MigrateDownCore(ctx, ownerDB); err == nil || !strings.Contains(err.Error(), "lacks BYPASSRLS") {
			t.Fatalf("expected non-BYPASSRLS 0033 Down refusal, got %v", err)
		}
		if ver, err := store.CurrentVersionCore(ctx, adminDB); err != nil || ver != 33 {
			t.Fatalf("version after refused non-BYPASSRLS Down = %d (err=%v), want 33", ver, err)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbound_approvals`); n != 1 {
			t.Fatalf("approval rows lost after refused Down: %d", n)
		}

		// 2. Superuser/BYPASSRLS migrator MUST STILL fail Down while approval data exists!
		if err := store.MigrateDownCore(ctx, adminDB); err == nil || !strings.Contains(err.Error(), "cannot roll back core migration 0033") {
			t.Fatalf("expected 0033 Down data refusal as BYPASSRLS migrator, got %v", err)
		}
		if ver, err := store.CurrentVersionCore(ctx, adminDB); err != nil || ver != 33 {
			t.Fatalf("version after refused data Down = %d (err=%v), want 33", ver, err)
		}

		// Clear approval data but keep active worker lease -> MUST STILL refuse Down!
		if _, err := adminDB.ExecContext(ctx, `
			DELETE FROM approval_attempts;
			DELETE FROM outbox_messages WHERE approval_id IS NOT NULL;
			DELETE FROM approval_events;
			DELETE FROM approval_payloads;
			DELETE FROM outbound_approvals;
		`); err != nil {
			t.Fatalf("clear approval data: %v", err)
		}
		if err := store.MigrateDownCore(ctx, adminDB); err == nil || !strings.Contains(err.Error(), "cannot roll back core migration 0033") {
			t.Fatalf("expected 0033 Down refusal with active worker lease, got %v", err)
		}

		// 3. Stop worker lease (all approval tables empty + 0 active leases) -> clean rollback to Core 32!
		if _, err := adminDB.ExecContext(ctx, `UPDATE approval_worker_leases SET stopped_at = clock_timestamp() WHERE lease_id = $1`, lease.LeaseID); err != nil {
			t.Fatalf("stop lease: %v", err)
		}
		if err := store.MigrateDownCore(ctx, adminDB); err != nil {
			t.Fatalf("clean empty 0033 Down failed: %v", err)
		}
		if ver, err := store.CurrentVersionCore(ctx, adminDB); err != nil || ver != 32 {
			t.Fatalf("version after clean 0033 Down = %d (err=%v), want 32", ver, err)
		}

		// Verify every Core 33 object was dropped cleanly.
		for _, tbl := range []string{
			"outbound_approvals", "approval_payloads", "approval_events",
			"approval_attempts", "approval_runtime_fence", "approval_worker_leases",
		} {
			var exists bool
			if err := adminDB.QueryRowContext(ctx, `SELECT to_regclass('public.' || $1) IS NOT NULL`, tbl).Scan(&exists); err != nil || exists {
				t.Fatalf("table %s still exists after 0033 Down: exists=%t err=%v", tbl, exists, err)
			}
		}
		var colExists bool
		if err := adminDB.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_attribute a
				JOIN pg_class c ON c.oid = a.attrelid
				WHERE c.relname = 'outbox_messages' AND a.attname = 'approval_id' AND NOT a.attisdropped
			)
		`).Scan(&colExists); err != nil || colExists {
			t.Fatalf("outbox_messages.approval_id still exists after 0033 Down: exists=%t err=%v", colExists, err)
		}
		var funcExists bool
		if err := adminDB.QueryRowContext(ctx, `SELECT to_regprocedure('public.guard_approval_transition()') IS NOT NULL`).Scan(&funcExists); err != nil || funcExists {
			t.Fatalf("guard_approval_transition() still exists after 0033 Down: exists=%t err=%v", funcExists, err)
		}
	})
}

func TestApprovalMigrationVerifyRejectsCore29To32ForProtectedOSS(t *testing.T) {
	for _, version := range []int64{29, 30, 31, 32} {
		t.Run(fmt.Sprintf("core_%d", version), func(t *testing.T) {
			store.WithApprovalTempDB(t, func(ctx context.Context, db *sql.DB, _ string) {
				if err := store.MigrateUpToCore(ctx, db, version); err != nil {
					t.Fatalf("migrate core to %d: %v", version, err)
				}
				if err := store.MigrateUpToCloud(ctx, db, startup.RuntimeCloudMaxSupported); err != nil {
					t.Fatalf("migrate cloud to 3: %v", err)
				}
				for _, mode := range []string{"verify", "off"} {
					t.Setenv("NM_MIGRATE_ON_START", mode)
					if err := startup.MigrateForMode(ctx, db, false, true); err == nil {
						t.Fatalf("Core %d with NM_MIGRATE_ON_START=%s unexpectedly succeeded for protected OSS", version, mode)
					}
				}
				if err := startup.VerifyProtectedApprovalSchema(ctx, db); err == nil {
					t.Fatalf("VerifyProtectedApprovalSchema unexpectedly succeeded on Core %d", version)
				}
			})
		})
	}
}

func currentDBName(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatalf("current_database(): %v", err)
	}
	return name
}

func seedGraph(t *testing.T, ctx context.Context, db *sql.DB, orgID, inboxID, threadID, parentID string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'mig-org')`, orgID); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO inboxes (id, org_id, address, status) VALUES ($1, $2, 'support@local.neuralmail', 'active')`, inboxID, orgID); err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO threads (id, inbox_id, org_id, subject, status) VALUES ($1, $2, $3, 'Support Inquiry', 'open')`, threadID, inboxID, orgID); err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO messages (
			id, inbox_id, org_id, thread_id, direction, subject, text,
			provider_message_id, internet_message_id, from_json, to_json, cc_json
		)
		VALUES (
			$1, $2, $3, $4, 'inbound', 'Support Inquiry', 'Hello',
			$5, '<inbound-1@example.test>', '{"name":"Customer","email":"customer@example.test"}',
			'[{"name":"Support","email":"support@local.neuralmail"}]', '[]'
		)
	`, parentID, inboxID, orgID, threadID, "in-"+parentID); err != nil {
		t.Fatalf("seed message: %v", err)
	}
}
