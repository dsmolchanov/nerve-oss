package startup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"neuralmail/internal/store"
)

func TestValidateRuntimeRoleName(t *testing.T) {
	for _, good := range []string{"nerve_runtime", "nerve_proposer", "_app_role_1", "a"} {
		if err := ValidateRuntimeRoleName(good); err != nil {
			t.Fatalf("ValidateRuntimeRoleName(%q) unexpected error: %v", good, err)
		}
	}
	for _, bad := range []string{
		"",
		"NerveRuntime",
		"1role",
		"role-name",
		"role;drop",
		"postgres",
		"public",
		"anon",
		"none",
		"pg_execute_server_program",
		strings.Repeat("a", 64),
	} {
		if err := ValidateRuntimeRoleName(bad); err == nil {
			t.Fatalf("ValidateRuntimeRoleName(%q) succeeded, want rejection", bad)
		}
	}
}

func TestProtectedOSSSchemaRoleProvisioningAndVerification(t *testing.T) {
	withStartupTempDB(t, func(ctx context.Context, adminDB *sql.DB, testDSN string) {
		// 1. Apply Core 29 only: protected OSS verify and off modes MUST refuse.
		if err := store.MigrateUpToCore(ctx, adminDB, 29); err != nil {
			t.Fatalf("migrate core to 29: %v", err)
		}
		if err := store.MigrateUpToCloud(ctx, adminDB, 3); err != nil {
			t.Fatalf("migrate cloud to 3: %v", err)
		}

		for _, mode := range []string{"verify", "off"} {
			t.Setenv("NM_MIGRATE_ON_START", mode)
			err := MigrateForMode(ctx, adminDB, false, true)
			if err == nil {
				t.Fatalf("mode=%s on Core 29 succeeded, want refusal", mode)
			}
		}
		if err := VerifyProtectedApprovalSchema(ctx, adminDB); err == nil {
			t.Fatal("VerifyProtectedApprovalSchema succeeded on Core 29")
		}

		// Legacy non-protected OSS startup remains green on Core 29.
		t.Setenv("NM_MIGRATE_ON_START", "verify")
		if err := MigrateForMode(ctx, adminDB, false, false); err != nil {
			t.Fatalf("legacy non-protected verify on Core 29 failed: %v", err)
		}

		// 2. Migrator role runs apply-to-max for protected OSS -> reaches Core 33 + Cloud 3.
		t.Setenv("NM_MIGRATE_ON_START", "apply-to-max")
		if err := MigrateForMode(ctx, adminDB, false, true); err != nil {
			t.Fatalf("protected apply-to-max as migrator failed: %v", err)
		}
		ver, err := store.CurrentVersionCore(ctx, adminDB)
		if err != nil || ver != ProtectedOSSCoreVersion {
			t.Fatalf("core version=%d err=%v, want %d", ver, err, ProtectedOSSCoreVersion)
		}

		// 3. Superuser/table-owner migrator MUST be refused by VerifyNonOwnerRuntimeRole.
		if err := VerifyNonOwnerRuntimeRole(ctx, adminDB); err == nil {
			t.Fatal("VerifyNonOwnerRuntimeRole accepted superuser/owner role")
		}

		// 4. Provision idempotent non-owner runtime role (with special characters in password).
		roleName := "nerve_rt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		rolePass := "p@ss'w0rd\"!#$%^&*()"
		t.Cleanup(func() {
			_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, roleName, roleName))
		})
		if err := ProvisionRuntimeRole(ctx, adminDB, roleName, rolePass); err != nil {
			t.Fatalf("ProvisionRuntimeRole first call failed: %v", err)
		}
		// Idempotent re-run updates password and keeps least privilege.
		rolePass2 := "r0tated'pass!42"
		if err := ProvisionRuntimeRole(ctx, adminDB, roleName, rolePass2); err != nil {
			t.Fatalf("ProvisionRuntimeRole second call failed: %v", err)
		}

		runtimeDSN, err := replaceDSNUser(testDSN, roleName, rolePass2)
		if err != nil {
			t.Fatalf("build runtime DSN: %v", err)
		}
		runtimeDB, err := store.OpenDB(runtimeDSN)
		if err != nil {
			t.Fatalf("open runtime DB: %v", err)
		}
		defer runtimeDB.Close()

		// 5. Runtime role passes VerifyProtectedApprovalSchema, VerifyNonOwnerRuntimeRole, and verify mode.
		if err := VerifyProtectedApprovalSchema(ctx, runtimeDB); err != nil {
			t.Fatalf("VerifyProtectedApprovalSchema as runtime failed: %v", err)
		}
		if err := VerifyNonOwnerRuntimeRole(ctx, runtimeDB); err != nil {
			t.Fatalf("VerifyNonOwnerRuntimeRole as runtime failed: %v", err)
		}
		t.Setenv("NM_MIGRATE_ON_START", "verify")
		if err := MigrateForMode(ctx, runtimeDB, false, true); err != nil {
			t.Fatalf("protected verify as runtime failed: %v", err)
		}
		t.Setenv("NM_MIGRATE_ON_START", "off")
		if err := MigrateForMode(ctx, runtimeDB, false, true); err != nil {
			t.Fatalf("protected off as runtime on Core 33 failed: %v", err)
		}

		// 6. Non-owner runtime role MUST be refused apply-to-max!
		t.Setenv("NM_MIGRATE_ON_START", "apply-to-max")
		if err := MigrateForMode(ctx, runtimeDB, false, true); err == nil {
			t.Fatal("protected apply-to-max succeeded for non-owner runtime role")
		}

		// 7. Verify least-privilege grants: EXECUTE on guard_approval_transition, no UPDATE on approval_payloads/events, no DELETE on Core 33 tables.
		var hasGuardExec bool
		if err := runtimeDB.QueryRowContext(ctx, `SELECT has_function_privilege(current_user, 'public.guard_approval_transition()', 'EXECUTE')`).Scan(&hasGuardExec); err != nil || !hasGuardExec {
			t.Fatalf("runtime missing EXECUTE on guard_approval_transition(): has=%t err=%v", hasGuardExec, err)
		}
		for _, stmt := range []string{
			`UPDATE approval_payloads SET canonical_bytes = '\x01' WHERE false`,
			`DELETE FROM approval_payloads WHERE false`,
			`UPDATE approval_events SET reason_code = 'x' WHERE false`,
			`DELETE FROM approval_events WHERE false`,
			`DELETE FROM outbound_approvals WHERE false`,
			`DELETE FROM approval_attempts WHERE false`,
			`DELETE FROM approval_runtime_fence WHERE false`,
			`DELETE FROM approval_worker_leases WHERE false`,
		} {
			_, execErr := runtimeDB.ExecContext(ctx, stmt)
			var pgErr *pgconn.PgError
			if !errors.As(execErr, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("expected 42501 for %q, got %v", stmt, execErr)
			}
		}

		// 8. Non-superuser role with BYPASSRLS MUST fail VerifyNonOwnerRuntimeRole.
		bypassRole := "nerve_bypass_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		t.Cleanup(func() {
			_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, bypassRole, bypassRole))
		})
		if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE ROLE %s WITH LOGIN PASSWORD 'bypass-pw' NOSUPERUSER BYPASSRLS`, bypassRole)); err != nil {
			t.Fatalf("create bypass role: %v", err)
		}
		bypassDSN, err := replaceDSNUser(testDSN, bypassRole, "bypass-pw")
		if err != nil {
			t.Fatal(err)
		}
		bypassDB, err := store.OpenDB(bypassDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer bypassDB.Close()
		if err := VerifyNonOwnerRuntimeRole(ctx, bypassDB); err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
			t.Fatalf("expected BYPASSRLS refusal, got %v", err)
		}

		// 9. Disabling FORCE RLS on a Core 33 table MUST cause VerifyProtectedApprovalSchema to fail.
		if _, err := adminDB.ExecContext(ctx, `ALTER TABLE approval_runtime_fence NO FORCE ROW LEVEL SECURITY`); err != nil {
			t.Fatalf("disable force RLS: %v", err)
		}
		if err := VerifyProtectedApprovalSchema(ctx, runtimeDB); err == nil {
			t.Fatal("VerifyProtectedApprovalSchema accepted table without FORCE ROW LEVEL SECURITY")
		}
	})
}

func TestCore0033DownVisibilityAndDataGuards(t *testing.T) {
	withStartupTempDB(t, func(ctx context.Context, adminDB *sql.DB, testDSN string) {
		if err := store.MigrateUpToCore(ctx, adminDB, ProtectedOSSCoreVersion); err != nil {
			t.Fatalf("migrate core to 33: %v", err)
		}

		// Create a non-superuser, non-BYPASSRLS table owner role and transfer ownership of Core 33 tables.
		ownerRole := "nerve_owner_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		t.Cleanup(func() {
			_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`REASSIGN OWNED BY %s TO current_user; DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, ownerRole, ownerRole, ownerRole))
		})
		if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE ROLE %s WITH LOGIN PASSWORD 'owner-pw' NOSUPERUSER NOBYPASSRLS`, ownerRole)); err != nil {
			t.Fatalf("create non-bypass owner role: %v", err)
		}
		if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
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
		`, ownerRole, ownerRole, ownerRole, ownerRole, ownerRole, ownerRole, ownerRole, ownerRole, ownerRole, ownerRole)); err != nil {
			t.Fatalf("transfer ownership: %v", err)
		}

		ownerDSN, err := replaceDSNUser(testDSN, ownerRole, "owner-pw")
		if err != nil {
			t.Fatal(err)
		}
		ownerDB, err := store.OpenDB(ownerDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer ownerDB.Close()

		// Non-BYPASSRLS table owner MUST be refused by VerifyNonOwnerRuntimeRole AND by 0033 Down!
		if err := VerifyNonOwnerRuntimeRole(ctx, ownerDB); err == nil {
			t.Fatal("VerifyNonOwnerRuntimeRole accepted table owner role")
		}
		if err := store.MigrateDownCore(ctx, ownerDB); err == nil || !strings.Contains(err.Error(), "lacks BYPASSRLS") {
			t.Fatalf("expected non-BYPASSRLS 0033 Down refusal, got %v", err)
		}

		// Insert an active worker lease as superuser; 0033 Down MUST refuse while active lease exists.
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO approval_worker_leases (lease_id, worker_generation) VALUES ('worker-live', 1)`); err != nil {
			t.Fatalf("seed active worker lease: %v", err)
		}
		if err := store.MigrateDownCore(ctx, adminDB); err == nil || !strings.Contains(err.Error(), "cannot roll back core migration 0033") {
			t.Fatalf("expected 0033 Down refusal with active worker lease, got %v", err)
		}

		// Mark lease stopped; now empty approval tables + zero active leases allows clean rollback to 32!
		if _, err := adminDB.ExecContext(ctx, `UPDATE approval_worker_leases SET stopped_at = clock_timestamp() WHERE lease_id = 'worker-live'`); err != nil {
			t.Fatalf("stop worker lease: %v", err)
		}
		if err := store.MigrateDownCore(ctx, adminDB); err != nil {
			t.Fatalf("expected clean 0033 Down rollback, got %v", err)
		}
		ver, err := store.CurrentVersionCore(ctx, adminDB)
		if err != nil || ver != 32 {
			t.Fatalf("version after 0033 Down = %d (err=%v), want 32", ver, err)
		}
	})
}

func withStartupTempDB(t *testing.T, fn func(ctx context.Context, db *sql.DB, dsn string)) {
	t.Helper()
	baseDSN := os.Getenv("NM_TEST_DB_DSN")
	if baseDSN == "" {
		baseDSN = "postgres://neuralmail:neuralmail@127.0.0.1:54320/neuralmail?sslmode=disable"
	}
	adminDSN, err := replaceDSNDatabase(baseDSN, "postgres")
	if err != nil {
		t.Fatalf("build admin dsn: %v", err)
	}
	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })

	pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := adminDB.PingContext(pingCtx); err != nil {
		if os.Getenv("NERVE_REQUIRE_PG_TESTS") == "1" || os.Getenv("NM_REQUIRE_DB") == "1" {
			t.Fatalf("postgres required but unavailable (%s): %v", adminDSN, err)
		}
		t.Skipf("postgres unavailable for startup tests (%s): %v", adminDSN, err)
	}

	dbName := "nerve_startup_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminDB.ExecContext(context.Background(), fmt.Sprintf(`CREATE DATABASE %s`, dbName)); err != nil {
		t.Fatalf("create temp db %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1`, dbName)
		_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, dbName))
	})

	testDSN, err := replaceDSNDatabase(baseDSN, dbName)
	if err != nil {
		t.Fatalf("build test dsn: %v", err)
	}
	db, err := store.OpenDB(testDSN)
	if err != nil {
		t.Fatalf("open temp db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	fn(context.Background(), db, testDSN)
}

func replaceDSNDatabase(rawDSN, dbName string) (string, error) {
	parsed, err := url.Parse(rawDSN)
	if err != nil {
		return "", err
	}
	parsed.Path = "/" + dbName
	return parsed.String(), nil
}

func replaceDSNUser(rawDSN, user, password string) (string, error) {
	parsed, err := url.Parse(rawDSN)
	if err != nil {
		return "", err
	}
	parsed.User = url.UserPassword(user, password)
	return parsed.String(), nil
}
