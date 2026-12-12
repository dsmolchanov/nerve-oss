package store

import (
	"context"
	"database/sql"
	"testing"
)

// WithApprovalTempDB exposes withTempDatabase + tempDatabaseDSN to package
// store_test so OSS approval tests can import internal/startup without an
// import cycle while still using the shared zero-skip PG16 fixture.
func WithApprovalTempDB(t *testing.T, fn func(ctx context.Context, db *sql.DB, dsn string)) {
	t.Helper()
	withTempDatabase(t, func(ctx context.Context, db *sql.DB) {
		fn(ctx, db, tempDatabaseDSN(t, db))
	})
}

// DSNWithCredentialsForApprovalTests exposes dsnWithCredentials to package store_test.
func DSNWithCredentialsForApprovalTests(rawDSN, user, password string) (string, error) {
	return dsnWithCredentials(rawDSN, user, password)
}

// CleanupFixtureRoleForApprovalTests exposes fixtureRoleCleanup to package store_test.
func CleanupFixtureRoleForApprovalTests(ctx context.Context, db *sql.DB, statement string) error {
	return fixtureRoleCleanup(ctx, db, statement)
}

// SetApprovalCommitFaultHookForTest installs an atomic commit fault-injection
// hook for the duration of a test and restores the previous hook via t.Cleanup.
func SetApprovalCommitFaultHookForTest(t *testing.T, hook func(stage string) error) {
	t.Helper()
	approvalTestHooksMu.Lock()
	prev := approvalCommitFaultHook
	approvalCommitFaultHook = hook
	approvalTestHooksMu.Unlock()
	t.Cleanup(func() {
		approvalTestHooksMu.Lock()
		approvalCommitFaultHook = prev
		approvalTestHooksMu.Unlock()
	})
}

// SetApprovalCreateBeforeLockHookForTest installs a barrier hook in
// CreateApprovalRequestTx for deterministic concurrency tests.
func SetApprovalCreateBeforeLockHookForTest(t *testing.T, hook func(ctx context.Context)) {
	t.Helper()
	approvalTestHooksMu.Lock()
	prev := approvalCreateBeforeLockHook
	approvalCreateBeforeLockHook = hook
	approvalTestHooksMu.Unlock()
	t.Cleanup(func() {
		approvalTestHooksMu.Lock()
		approvalCreateBeforeLockHook = prev
		approvalTestHooksMu.Unlock()
	})
}

// SetApprovalDecideBeforeLockHookForTest installs a barrier hook in
// DecideApprovalTx for deterministic concurrency tests.
func SetApprovalDecideBeforeLockHookForTest(t *testing.T, hook func(ctx context.Context, action string)) {
	t.Helper()
	approvalTestHooksMu.Lock()
	prev := approvalDecideBeforeLockHook
	approvalDecideBeforeLockHook = hook
	approvalTestHooksMu.Unlock()
	t.Cleanup(func() {
		approvalTestHooksMu.Lock()
		approvalDecideBeforeLockHook = prev
		approvalTestHooksMu.Unlock()
	})
}
