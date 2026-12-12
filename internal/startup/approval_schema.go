package startup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"neuralmail/internal/store"
)

// ProtectedOSSCoreVersion is the minimum Core schema version required by the
// protected OSS outbound approval gate.
const ProtectedOSSCoreVersion int64 = 33

var validRuntimeRoleNameRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

type approvalTableSpec struct {
	name   string
	policy string
}

var protectedApprovalTables = []approvalTableSpec{
	{name: "outbound_approvals", policy: "approval_scope"},
	{name: "approval_payloads", policy: "approval_scope"},
	{name: "approval_events", policy: "approval_scope"},
	{name: "approval_attempts", policy: "approval_scope"},
	{name: "approval_runtime_fence", policy: "approval_fence_oss_only"},
	{name: "approval_worker_leases", policy: "approval_fence_oss_only"},
}

// MigrateForMode enforces startup schema compatibility for both legacy/Cloud
// modes and protected OSS approval-gate mode.
//
// When cloudMode is true or protectedOSS is false, MigrateForMode delegates
// directly to Migrate with zero behavioral change.
// When cloudMode is false and protectedOSS is true:
//   - apply-to-max is permitted only for migrator/owner roles and targets Core 33 + Cloud 3;
//   - verify and off ALWAYS run VerifyProtectedApprovalSchema so protected OSS
//     never starts against Core < 33 or missing RLS/triggers/columns.
func MigrateForMode(ctx context.Context, db *sql.DB, cloudMode, protectedOSS bool) error {
	if cloudMode || !protectedOSS {
		return Migrate(ctx, db, cloudMode)
	}

	mode, err := store.ParseStartupMigrationMode(os.Getenv("NM_MIGRATE_ON_START"), false)
	if err != nil {
		return err
	}
	window, err := EffectiveMigrationWindow()
	if err != nil {
		return err
	}
	if CompiledSchemaWindow != "" && mode != store.StartupMigrationVerify {
		return fmt.Errorf("successor services require NM_MIGRATE_ON_START=verify; only nerve-migrate owns migrations")
	}
	if db == nil {
		return errors.New("startup migration: nil database handle")
	}

	protectedWindow := store.MigrationWindow{
		CoreMinRequired:   ProtectedOSSCoreVersion,
		CoreMaxSupported:  ProtectedOSSCoreVersion,
		IncludeCloud:      true,
		CloudMinRequired:  RuntimeCloudMinRequired,
		CloudMaxSupported: RuntimeCloudMaxSupported,
	}
	if CompiledSchemaWindow != "" {
		if window.CoreMaxSupported < ProtectedOSSCoreVersion {
			return fmt.Errorf("compiled schema window max %d is below protected OSS requirement %d", window.CoreMaxSupported, ProtectedOSSCoreVersion)
		}
		protectedWindow.CoreMaxSupported = window.CoreMaxSupported
		if window.CoreMinRequired > protectedWindow.CoreMinRequired {
			protectedWindow.CoreMinRequired = window.CoreMinRequired
		}
	}

	switch mode {
	case store.StartupMigrationApplyToMax:
		if err := verifyMigratorRoleForApply(ctx, db); err != nil {
			return err
		}
		if err := store.MigrateOnStart(ctx, db, mode, protectedWindow); err != nil {
			return fmt.Errorf("startup migration policy %s: %w", mode, err)
		}
		return VerifyProtectedApprovalSchema(ctx, db)
	case store.StartupMigrationVerify:
		if err := store.MigrateOnStart(ctx, db, mode, protectedWindow); err != nil {
			return fmt.Errorf("startup migration policy %s: %w", mode, err)
		}
		return VerifyProtectedApprovalSchema(ctx, db)
	case store.StartupMigrationOff:
		return VerifyProtectedApprovalSchema(ctx, db)
	default:
		return fmt.Errorf("invalid startup migration mode %q", mode)
	}
}

func verifyMigratorRoleForApply(ctx context.Context, db *sql.DB) error {
	var (
		currentUser string
		isSuper     bool
	)
	if err := db.QueryRowContext(ctx, `
		SELECT current_user, r.rolsuper
		FROM pg_roles r
		WHERE r.rolname = current_user
	`).Scan(&currentUser, &isSuper); err != nil {
		return fmt.Errorf("inspect migrator role: %w", err)
	}
	if isSuper {
		return nil
	}

	var hasExistingSchema bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relname IN ('schema_migrations_core', 'outbound_approvals', 'outbox_messages')
		)
	`).Scan(&hasExistingSchema); err != nil {
		return fmt.Errorf("inspect existing schema ownership: %w", err)
	}

	if hasExistingSchema {
		var foreignTable, ownerName string
		err := db.QueryRowContext(ctx, `
			SELECT c.relname, pg_get_userbyid(c.relowner)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relname IN ('schema_migrations_core', 'outbound_approvals', 'outbox_messages')
			  AND NOT pg_has_role(current_user, c.relowner, 'MEMBER')
			ORDER BY c.relname
			LIMIT 1
		`).Scan(&foreignTable, &ownerName)
		if err == nil {
			return fmt.Errorf(
				"NM_MIGRATE_ON_START=apply-to-max is forbidden for non-owner runtime role %q (table %q owned by %q); run nerve-migrate as migrator and set NM_MIGRATE_ON_START=verify",
				currentUser,
				foreignTable,
				ownerName,
			)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("verify schema table ownership: %w", err)
		}
		return nil
	}

	var canCreate bool
	if err := db.QueryRowContext(ctx, `SELECT has_schema_privilege(current_user, 'public', 'CREATE')`).Scan(&canCreate); err != nil {
		return fmt.Errorf("check public schema CREATE privilege: %w", err)
	}
	if !canCreate {
		return fmt.Errorf(
			"NM_MIGRATE_ON_START=apply-to-max requires migrator privileges: role %q lacks CREATE on schema public",
			currentUser,
		)
	}
	return nil
}

// VerifyProtectedApprovalSchema verifies that Core >= 33 and all Core 33
// tables, columns, constraints, triggers, functions, and forced RLS policies
// are intact in the public schema.
func VerifyProtectedApprovalSchema(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("verify protected approval schema: nil database handle")
	}

	coreVersion, err := store.CurrentVersionCore(ctx, db)
	if err != nil {
		return fmt.Errorf("verify protected approval schema version: %w", err)
	}
	if coreVersion < ProtectedOSSCoreVersion {
		return fmt.Errorf(
			"protected OSS approval gate requires Core schema >= %d (current: %d)",
			ProtectedOSSCoreVersion,
			coreVersion,
		)
	}

	for _, tbl := range protectedApprovalTables {
		var (
			rowSecurity      bool
			forceRowSecurity bool
			policyExists     bool
		)
		err := db.QueryRowContext(ctx, `
			SELECT c.relrowsecurity,
			       c.relforcerowsecurity,
			       EXISTS (
			         SELECT 1
			         FROM pg_policies p
			         WHERE p.schemaname = n.nspname
			           AND p.tablename = c.relname
			           AND p.policyname = $2
			       )
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relkind IN ('r', 'p')
			  AND c.relname = $1
		`, tbl.name, tbl.policy).Scan(&rowSecurity, &forceRowSecurity, &policyExists)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("protected approval table public.%s is missing", tbl.name)
		}
		if err != nil {
			return fmt.Errorf("inspect protected approval table public.%s: %w", tbl.name, err)
		}
		if !rowSecurity || !forceRowSecurity || !policyExists {
			return fmt.Errorf(
				"protected approval table public.%s RLS invalid: enabled=%t forced=%t policy(%s)=%t",
				tbl.name,
				rowSecurity,
				forceRowSecurity,
				tbl.policy,
				policyExists,
			)
		}
	}

	var hasApprovalIDCol bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_attribute a
			JOIN pg_class c ON c.oid = a.attrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relname = 'outbox_messages'
			  AND a.attname = 'approval_id'
			  AND NOT a.attisdropped
		)
	`).Scan(&hasApprovalIDCol); err != nil {
		return fmt.Errorf("inspect outbox_messages.approval_id: %w", err)
	}
	if !hasApprovalIDCol {
		return errors.New("protected approval column outbox_messages.approval_id is missing")
	}

	var hasDeferredFK bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_constraint con
			JOIN pg_class c ON c.oid = con.conrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relname = 'outbox_messages'
			  AND con.conname = 'approved_dispatch_fk'
			  AND con.contype = 'f'
			  AND con.condeferrable
			  AND con.condeferred
		)
	`).Scan(&hasDeferredFK); err != nil {
		return fmt.Errorf("inspect outbox_messages.approved_dispatch_fk: %w", err)
	}
	if !hasDeferredFK {
		return errors.New("protected approval deferred FK outbox_messages.approved_dispatch_fk is missing")
	}

	var hasTrigger bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relname = 'outbound_approvals'
			  AND t.tgname = 'approval_transition'
			  AND NOT t.tgisinternal
			  AND t.tgenabled <> 'D'
		)
	`).Scan(&hasTrigger); err != nil {
		return fmt.Errorf("inspect approval_transition trigger: %w", err)
	}
	if !hasTrigger {
		return errors.New("protected approval trigger approval_transition on outbound_approvals is missing or disabled")
	}

	var publicExec bool
	err = db.QueryRowContext(ctx, `
		SELECT has_function_privilege('public', p.oid, 'EXECUTE')
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public'
		  AND p.proname = 'guard_approval_transition'
		  AND p.pronargs = 0
	`).Scan(&publicExec)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("protected approval function public.guard_approval_transition() is missing")
	}
	if err != nil {
		return fmt.Errorf("inspect guard_approval_transition function: %w", err)
	}
	if publicExec {
		return errors.New("protected approval function public.guard_approval_transition() must not grant EXECUTE to PUBLIC")
	}

	return nil
}

// VerifyNonOwnerRuntimeRole refuses protected OSS runtime startup when the
// connected database role is a superuser, holds BYPASSRLS, or owns (directly
// or via role membership) any Core 33 approval table or outbox_messages.
func VerifyNonOwnerRuntimeRole(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("verify runtime role: nil database handle")
	}

	var (
		currentUser  string
		isSuper      bool
		hasBypassRLS bool
	)
	if err := db.QueryRowContext(ctx, `
		SELECT current_user, r.rolsuper, r.rolbypassrls
		FROM pg_roles r
		WHERE r.rolname = current_user
	`).Scan(&currentUser, &isSuper, &hasBypassRLS); err != nil {
		return fmt.Errorf("inspect current database role: %w", err)
	}
	if isSuper {
		return fmt.Errorf("protected OSS runtime role %q must not be a PostgreSQL superuser", currentUser)
	}
	if hasBypassRLS {
		return fmt.Errorf("protected OSS runtime role %q must not have BYPASSRLS", currentUser)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT c.relname,
		       pg_get_userbyid(c.relowner),
		       pg_has_role(current_user, c.relowner, 'MEMBER')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relkind IN ('r', 'p')
		  AND c.relname IN (
		    'outbound_approvals',
		    'approval_payloads',
		    'approval_events',
		    'approval_attempts',
		    'approval_runtime_fence',
		    'approval_worker_leases',
		    'outbox_messages'
		  )
	`)
	if err != nil {
		return fmt.Errorf("inspect approval table ownership: %w", err)
	}
	defer rows.Close()

	checked := 0
	for rows.Next() {
		var (
			tableName     string
			ownerName     string
			isOwnerMember bool
		)
		if err := rows.Scan(&tableName, &ownerName, &isOwnerMember); err != nil {
			return fmt.Errorf("scan table ownership: %w", err)
		}
		checked++
		if isOwnerMember {
			return fmt.Errorf(
				"protected OSS runtime role %q must not own (or inherit owner role %q of) table public.%s",
				currentUser,
				ownerName,
				tableName,
			)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate table ownership: %w", err)
	}
	if checked != 7 {
		return fmt.Errorf("expected 7 approval-related tables while verifying runtime role ownership, found %d", checked)
	}
	return nil
}

// ValidateRuntimeRoleName strictly validates a PostgreSQL identifier for a
// non-owner runtime role.
func ValidateRuntimeRoleName(roleName string) error {
	if !validRuntimeRoleNameRE.MatchString(roleName) {
		return fmt.Errorf("invalid runtime role name %q: must match ^[a-z_][a-z0-9_]{0,62}$", roleName)
	}
	if strings.HasPrefix(roleName, "pg_") {
		return fmt.Errorf("invalid runtime role name %q: reserved pg_ prefix", roleName)
	}
	switch roleName {
	case "postgres", "public", "none", "anon", "current_user", "session_user":
		return fmt.Errorf("invalid runtime role name %q: reserved identifier", roleName)
	}
	return nil
}

// ProvisionRuntimeRole idempotently creates or updates a non-owner runtime role
// (LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT) and grants
// least-privilege DML access on public schema tables, sequences, and EXECUTE on
// public.guard_approval_transition().
func ProvisionRuntimeRole(ctx context.Context, db *sql.DB, roleName, password string) error {
	if db == nil {
		return errors.New("provision runtime role: nil database handle")
	}
	if err := ValidateRuntimeRoleName(roleName); err != nil {
		return err
	}
	if password == "" {
		return errors.New("provision runtime role: password must be non-empty")
	}
	if strings.ContainsAny(password, "\x00\r\n") {
		return errors.New("provision runtime role: password contains forbidden control characters")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin runtime role provisioning transaction: %w", err)
	}
	defer tx.Rollback()

	var currentUser string
	if err := tx.QueryRowContext(ctx, `SELECT current_user`).Scan(&currentUser); err != nil {
		return fmt.Errorf("identify migrator role: %w", err)
	}
	if currentUser == roleName {
		return fmt.Errorf("refusing to provision currently connected migrator role %q as runtime role", roleName)
	}

	if _, err := tx.ExecContext(ctx,
		`SELECT set_config('app.nerve_provision_role', $1, true), set_config('app.nerve_provision_password', $2, true)`,
		roleName,
		password,
	); err != nil {
		return fmt.Errorf("stage runtime role provisioning parameters: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		DO $$
		DECLARE
			role_name text := current_setting('app.nerve_provision_role', true);
			role_pw   text := current_setting('app.nerve_provision_password', true);
		BEGIN
			IF EXISTS (
				SELECT 1
				FROM pg_class c
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'public'
				  AND c.relname IN (
				    'outbound_approvals',
				    'approval_payloads',
				    'approval_events',
				    'approval_attempts',
				    'approval_runtime_fence',
				    'approval_worker_leases',
				    'outbox_messages'
				  )
				  AND pg_get_userbyid(c.relowner) = role_name
			) THEN
				RAISE EXCEPTION 'refusing to provision role %: role already owns protected approval tables', role_name;
			END IF;

			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = role_name) THEN
				EXECUTE format(
					'CREATE ROLE %I WITH LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT',
					role_name,
					role_pw
				);
			ELSE
				EXECUTE format(
					'ALTER ROLE %I WITH LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT',
					role_name,
					role_pw
				);
			END IF;

			EXECUTE format('GRANT CONNECT ON DATABASE %I TO %I', current_database(), role_name);
			EXECUTE format('GRANT USAGE ON SCHEMA public TO %I', role_name);
			EXECUTE format('REVOKE CREATE ON SCHEMA public FROM %I', role_name);
			EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %I', role_name);
			EXECUTE format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %I', role_name);

			IF to_regclass('public.approval_payloads') IS NOT NULL THEN
				EXECUTE format('REVOKE UPDATE, DELETE ON TABLE public.approval_payloads FROM %I', role_name);
			END IF;
			IF to_regclass('public.approval_events') IS NOT NULL THEN
				EXECUTE format('REVOKE UPDATE, DELETE ON TABLE public.approval_events FROM %I', role_name);
			END IF;
			IF to_regclass('public.outbound_approvals') IS NOT NULL THEN
				EXECUTE format('REVOKE DELETE ON TABLE public.outbound_approvals FROM %I', role_name);
			END IF;
			IF to_regclass('public.approval_attempts') IS NOT NULL THEN
				EXECUTE format('REVOKE DELETE ON TABLE public.approval_attempts FROM %I', role_name);
			END IF;
			IF to_regclass('public.approval_runtime_fence') IS NOT NULL THEN
				EXECUTE format('REVOKE INSERT, DELETE ON TABLE public.approval_runtime_fence FROM %I', role_name);
			END IF;
			IF to_regclass('public.approval_worker_leases') IS NOT NULL THEN
				EXECUTE format('REVOKE DELETE ON TABLE public.approval_worker_leases FROM %I', role_name);
			END IF;
			IF to_regprocedure('public.guard_approval_transition()') IS NOT NULL THEN
				EXECUTE format('GRANT EXECUTE ON FUNCTION public.guard_approval_transition() TO %I', role_name);
			END IF;

			PERFORM set_config('app.nerve_provision_password', '', true);
		END $$;
	`)
	if err != nil {
		return fmt.Errorf("provision runtime role %q: %w", roleName, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit runtime role provisioning: %w", err)
	}
	return nil
}
