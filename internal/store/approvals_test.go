package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"neuralmail/internal/approval"
	"neuralmail/internal/startup"
	"neuralmail/internal/store"
)

type approvalTestFixture struct {
	adminDB    *sql.DB
	runtimeDB  *sql.DB
	st         *store.Store
	dsn        string
	runtimeDSN string
	roleName   string
	orgID      string
	inboxID    string
	threadID   string
	parentID   string
	actorID    string
	operatorID string
	systemID   string
}

func setupApprovalFixture(t *testing.T, ctx context.Context, adminDB *sql.DB, dsn string) *approvalTestFixture {
	t.Helper()
	if err := store.MigrateUpToCore(ctx, adminDB, startup.ProtectedOSSCoreVersion); err != nil {
		t.Fatalf("migrate core to 33: %v", err)
	}
	if err := store.MigrateUpToCloud(ctx, adminDB, startup.RuntimeCloudMaxSupported); err != nil {
		t.Fatalf("migrate cloud to 3: %v", err)
	}

	roleName := "nerve_rt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	rolePass := "RtPass!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if err := startup.ProvisionRuntimeRole(ctx, adminDB, roleName, rolePass); err != nil {
		t.Fatalf("provision runtime role: %v", err)
	}
	t.Cleanup(func() {
		if err := store.CleanupFixtureRoleForApprovalTests(
			context.Background(),
			adminDB,
			fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE IF EXISTS %s`, roleName, roleName),
		); err != nil {
			t.Errorf("cleanup runtime role %s: %v", roleName, err)
		}
	})

	runtimeDSN, err := store.DSNWithCredentialsForApprovalTests(dsn, roleName, rolePass)
	if err != nil {
		t.Fatalf("build runtime dsn: %v", err)
	}
	st, err := store.Open(runtimeDSN)
	if err != nil {
		t.Fatalf("open runtime store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RefreshOutboundFenceCapability(ctx); err != nil {
		t.Fatalf("refresh outbound fence capability: %v", err)
	}
	if err := st.RefreshApprovalSchemaCapability(ctx); err != nil {
		t.Fatalf("refresh approval schema capability: %v", err)
	}
	if !st.HasApprovalSchema() {
		t.Fatal("expected Core 33 store to report HasApprovalSchema() == true")
	}

	orgID := uuid.NewString()
	inboxID := uuid.NewString()
	threadID := uuid.NewString()
	parentID := uuid.NewString()
	actorID := uuid.NewString()
	operatorID := uuid.NewString()
	systemID := uuid.NewString()

	if _, err := adminDB.ExecContext(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'approval-org')`, orgID); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, `
		INSERT INTO inboxes (id, org_id, address, status)
		VALUES ($1, $2, 'support@local.neuralmail', 'active')
	`, inboxID, orgID); err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, `
		INSERT INTO threads (id, inbox_id, org_id, subject, status)
		VALUES ($1, $2, $3, 'Support Inquiry', 'open')
	`, threadID, inboxID, orgID); err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, `
		INSERT INTO messages (
			id, inbox_id, org_id, thread_id, direction, subject, text,
			provider_message_id, internet_message_id, from_json, to_json, cc_json
		)
		VALUES (
			$1, $2, $3, $4, 'inbound', 'Support Inquiry', 'Hello from customer',
			$5, '<inbound-1@example.test>', '{"name":"Customer","email":"customer@example.test"}',
			'[{"name":"Support","email":"support@local.neuralmail"}]', '[]'
		)
	`, parentID, inboxID, orgID, threadID, "in-"+parentID); err != nil {
		t.Fatalf("seed inbound parent message: %v", err)
	}

	return &approvalTestFixture{
		adminDB:    adminDB,
		runtimeDB:  st.DB(),
		st:         st,
		dsn:        dsn,
		runtimeDSN: runtimeDSN,
		roleName:   roleName,
		orgID:      orgID,
		inboxID:    inboxID,
		threadID:   threadID,
		parentID:   parentID,
		actorID:    actorID,
		operatorID: operatorID,
		systemID:   systemID,
	}
}

func (f *approvalTestFixture) buildCreateParams(t *testing.T, idempKey, subject, body string, createdAt, expiresAt time.Time) store.CreateApprovalRequestParams {
	t.Helper()
	return f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, f.actorID, idempKey, "customer@example.test", subject, body, createdAt, expiresAt)
}

func (f *approvalTestFixture) buildCreateParamsFor(
	t *testing.T,
	orgID, inboxID, threadID, parentID, actorID, idempKey, toAddr, subject, body string,
	createdAt, expiresAt time.Time,
) store.CreateApprovalRequestParams {
	t.Helper()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC().Add(-2 * time.Second).Truncate(time.Microsecond)
	}
	if expiresAt.IsZero() {
		expiresAt = createdAt.Add(24 * time.Hour).Truncate(time.Microsecond)
	}
	keyDigest, err := approval.ValidateIdempotencyKey(idempKey)
	if err != nil {
		t.Fatalf("validate idempotency key %q: %v", idempKey, err)
	}
	reqDigest := approval.RequestDigestV1(threadID, body, true)
	routeRev := approval.ComputeRouteRevision(approval.RouteRevisionInput{
		Provider: "smtp",
		Host:     "127.0.0.1",
		Port:     1025,
	})
	policyHex := approval.ComputePolicySHA256(approval.PolicyDigestInput{
		PolicyID:         "oss-default",
		PolicyVersion:    1,
		ApprovalMode:     "required",
		AllowOutbound:    true,
		MaxTextBodyBytes: approval.MaxTextBodyBytes,
	})
	policyRaw, err := hex.DecodeString(policyHex)
	if err != nil || len(policyRaw) != 32 {
		t.Fatalf("decode policy sha256: %v", err)
	}
	var policySHA [32]byte
	copy(policySHA[:], policyRaw)

	approvalID := uuid.NewString()
	env := approval.CanonicalEnvelopeV1{
		Version:         approval.EnvelopeVersionV1,
		ApprovalID:      approvalID,
		OrgID:           orgID,
		InboxID:         inboxID,
		RequestedBy:     actorID,
		ToolName:        approval.ToolNameSendReply,
		ThreadID:        threadID,
		ParentMessageID: parentID,
		Provider:        approval.ProviderSMTP,
		RouteRevision:   routeRev,
		EnvelopeFrom:    "support@local.neuralmail",
		FromAddress:     "support@local.neuralmail",
		FromName:        "Support",
		ToAddress:       toAddr,
		Subject:         subject,
		MediaType:       approval.MediaTypeTextPlain,
		TextBody:        body,
		InReplyTo:       "<inbound-1@example.test>",
		References:      []string{"<root-0@example.test>"},
		PolicyID:        "oss-default",
		PolicyVersion:   1,
		PolicySHA256:    policyHex,
		RiskFlags:       []string{},
		CreatedAt:       approval.FormatCanonicalTimestamp(createdAt),
		ExpiresAt:       approval.FormatCanonicalTimestamp(expiresAt),
	}
	raw, contentSHA, err := approval.MarshalCanonical(env)
	if err != nil {
		t.Fatalf("marshal canonical envelope: %v", err)
	}
	return store.CreateApprovalRequestParams{
		ApprovalID:     approvalID,
		OrgID:          orgID,
		InboxID:        inboxID,
		ToolName:       approval.ToolNameSendReply,
		ThreadID:       threadID,
		RequestedBy:    actorID,
		KeyDigest:      keyDigest,
		RequestSHA256:  reqDigest,
		ContentSHA256:  contentSHA,
		PolicySHA256:   policySHA,
		PolicyID:       "oss-default",
		PolicyVersion:  1,
		CanonicalBytes: raw,
		CreatedAt:      createdAt,
		ExpiresAt:      expiresAt,
	}
}

func countTableRows(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

func TestPendingRejectedCancelledExpiredInvalidatedProduceZeroOutbox(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// 1. Pending (untouched)
		pendingRes, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-pending", "Re: Pending", "pending body", time.Time{}, time.Time{}))
		if err != nil || pendingRes.Replayed {
			t.Fatalf("create pending: res=%+v err=%v", pendingRes, err)
		}
		if pendingRes.Approval.Status != store.ApprovalStatusPending || pendingRes.Approval.DeliveryStatus != "" {
			t.Fatalf("unexpected pending status=%q delivery=%q", pendingRes.Approval.Status, pendingRes.Approval.DeliveryStatus)
		}

		// 2. Rejected
		rejCreate, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-rejected", "Re: Reject", "reject body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create rejected: %v", err)
		}
		rejDec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            rejCreate.Approval.ID,
			Action:                store.ApprovalDecisionReject,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &rejCreate.Approval.ContentSHA256,
			ReasonCode:            "operator_declined",
		})
		if err != nil || rejDec.Outcome != store.ApprovalStatusRejected {
			t.Fatalf("reject: res=%+v err=%v", rejDec, err)
		}

		// 3. Cancelled by proposer
		canCreate, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-cancelled", "Re: Cancel", "cancel body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create cancelled: %v", err)
		}
		canDec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: canCreate.Approval.ID,
			Action:     store.ApprovalDecisionCancel,
			ActorID:    f.actorID,
			ReasonCode: "agent_cancelled",
		})
		if err != nil || canDec.Outcome != store.ApprovalStatusCancelled {
			t.Fatalf("cancel: res=%+v err=%v", canDec, err)
		}

		// 4. Expired via batch sweeper
		pastCreated := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
		pastExpires := pastCreated.Add(2 * time.Minute)
		expCreate, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-expired", "Re: Expire", "expire body", pastCreated, pastExpires))
		if err != nil {
			t.Fatalf("create expired: %v", err)
		}
		// Live projection must already report expired before sweeper persists it.
		liveExp, err := f.st.GetApprovalForActor(ctx, f.orgID, f.inboxID, f.actorID, expCreate.Approval.ID)
		if err != nil || liveExp.Status != store.ApprovalStatusExpired {
			t.Fatalf("live expired projection: status=%q err=%v", liveExp.Status, err)
		}
		expiredN, err := f.st.ExpirePendingApprovalsBatch(ctx, f.orgID, f.inboxID, f.systemID, 100)
		if err != nil || expiredN != 1 {
			t.Fatalf("ExpirePendingApprovalsBatch: n=%d err=%v", expiredN, err)
		}

		// 5. Invalidated
		invCreate, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-invalidated", "Re: Invalidate", "inv body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create invalidated: %v", err)
		}
		invDec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: invCreate.Approval.ID,
			Action:     store.ApprovalDecisionInvalidate,
			ActorID:    f.operatorID,
			ReasonCode: "parent_changed",
		})
		if err != nil || invDec.Outcome != store.ApprovalStatusInvalidated {
			t.Fatalf("invalidate: res=%+v err=%v", invDec, err)
		}

		// Verify zero outbox rows and zero outbound message rows across all 5 states.
		outboxRows := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID)
		outboundMsgs := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE org_id = $1 AND direction = 'outbound'`, f.orgID)
		if outboxRows != 0 || outboundMsgs != 0 {
			t.Fatalf("expected 0 outbox and 0 outbound messages, got outbox=%d outboundMsgs=%d", outboxRows, outboundMsgs)
		}

		// Verify keyset pagination and status filters on ListApprovalsForOperator & ListApprovalsForActor.
		page1, err := f.st.ListApprovalsForOperator(ctx, store.ListApprovalsParams{
			OrgID:   f.orgID,
			InboxID: f.inboxID,
			Limit:   2,
		})
		if err != nil || len(page1.Items) != 2 || page1.NextCursor == "" {
			t.Fatalf("page1: len=%d cursor=%q err=%v", len(page1.Items), page1.NextCursor, err)
		}
		page2, err := f.st.ListApprovalsForOperator(ctx, store.ListApprovalsParams{
			OrgID:   f.orgID,
			InboxID: f.inboxID,
			Limit:   2,
			Cursor:  page1.NextCursor,
		})
		if err != nil || len(page2.Items) != 2 || page2.NextCursor == "" {
			t.Fatalf("page2: len=%d cursor=%q err=%v", len(page2.Items), page2.NextCursor, err)
		}
		page3, err := f.st.ListApprovalsForOperator(ctx, store.ListApprovalsParams{
			OrgID:   f.orgID,
			InboxID: f.inboxID,
			Limit:   2,
			Cursor:  page2.NextCursor,
		})
		if err != nil || len(page3.Items) != 1 || page3.NextCursor != "" {
			t.Fatalf("page3: len=%d cursor=%q err=%v", len(page3.Items), page3.NextCursor, err)
		}
		seen := map[string]bool{}
		for _, item := range append(append(page1.Items, page2.Items...), page3.Items...) {
			if seen[item.ID] {
				t.Fatalf("duplicate item %s across cursor pages", item.ID)
			}
			seen[item.ID] = true
		}
		if len(seen) != 5 {
			t.Fatalf("expected 5 distinct items across pages, got %d", len(seen))
		}

		// Foreign actor cannot read or cancel actorID's approvals.
		otherActor := uuid.NewString()
		if _, err := f.st.GetApprovalForActor(ctx, f.orgID, f.inboxID, otherActor, pendingRes.Approval.ID); !errors.Is(err, store.ErrApprovalNotFound) {
			t.Fatalf("foreign actor read err = %v, want ErrApprovalNotFound", err)
		}
		if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: pendingRes.Approval.ID,
			Action:     store.ApprovalDecisionCancel,
			ActorID:    otherActor,
		}); !errors.Is(err, store.ErrApprovalNotFound) {
			t.Fatalf("foreign actor cancel err = %v, want ErrApprovalNotFound", err)
		}
	})
}

func TestSQLConstraintsBlockSelfApprovalAndPendingFKLink(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-constraints", "Re: Constraints", "body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}

		// 1. Direct SQL inserting outbox_messages linked to a pending approval MUST fail deferred FK at COMMIT.
		fakeDispatch := uuid.NewString()
		txErr := f.st.RunInApprovalScope(ctx, f.orgID, f.inboxID, func(scoped *store.Store) error {
			_, err := scoped.EnqueueApprovedOutboxMessage(ctx, store.OutboxMessage{
				ID:             fakeDispatch,
				OrgID:          f.orgID,
				InboxID:        f.inboxID,
				ApprovalID:     sql.NullString{String: created.Approval.ID, Valid: true},
				Provider:       "smtp",
				IdempotencyKey: "approval:" + fakeDispatch,
				To:             "customer@example.test",
				From:           "support@local.neuralmail",
				Subject:        "Re: Constraints",
				TextBody:       "body",
			})
			return err
		})
		var pgErr *pgconn.PgError
		if !errors.As(txErr, &pgErr) || pgErr.Code != "23503" {
			t.Fatalf("expected deferred FK 23503 at COMMIT for pending approval link, got %v", txErr)
		}

		// 2. Self-approval rejected at both store API and raw SQL CHECK constraint.
		if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.actorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		}); !errors.Is(err, store.ErrApprovalSelfDecisionForbidden) {
			t.Fatalf("store self-approve err = %v, want ErrApprovalSelfDecisionForbidden", err)
		}

		_, selfApproveSQLErr := adminDB.ExecContext(ctx, `
			UPDATE outbound_approvals
			SET status = 'approved', decided_at = clock_timestamp(), decided_by = requested_by, dispatch_id = $2
			WHERE id = $1
		`, created.Approval.ID, uuid.NewString())
		if !errors.As(selfApproveSQLErr, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("expected SQL CHECK 23514 on self-approval, got %v", selfApproveSQLErr)
		}

		_, selfRejectSQLErr := adminDB.ExecContext(ctx, `
			UPDATE outbound_approvals
			SET status = 'rejected', decided_at = clock_timestamp(), decided_by = requested_by
			WHERE id = $1
		`, created.Approval.ID)
		if !errors.As(selfRejectSQLErr, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("expected SQL CHECK 23514 on self-reject, got %v", selfRejectSQLErr)
		}

		// 3. Mutating content_sha256 MUST fail guard_approval_transition trigger.
		otherHash := sha256.Sum256([]byte("tampered"))
		_, mutateErr := adminDB.ExecContext(ctx, `
			UPDATE outbound_approvals
			SET status = 'rejected', decided_at = clock_timestamp(), decided_by = $2, content_sha256 = $3
			WHERE id = $1
		`, created.Approval.ID, f.operatorID, otherHash[:])
		if mutateErr == nil || !strings.Contains(mutateErr.Error(), "approval_transition") {
			t.Fatalf("expected guard_approval_transition failure on content_sha256 mutation, got %v", mutateErr)
		}

		// 4. Reject with wrong ExpectedContentSHA256 MUST fail with ErrApprovalContentMismatch and leave row pending.
		if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionReject,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &otherHash,
		}); !errors.Is(err, store.ErrApprovalContentMismatch) {
			t.Fatalf("mismatched content_sha256 err = %v, want ErrApprovalContentMismatch", err)
		}

		// 5. Transition to rejected, then verify trigger forbids reopening terminal state.
		if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionReject,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		}); err != nil {
			t.Fatalf("reject: %v", err)
		}
		_, reopenErr := adminDB.ExecContext(ctx, `
			UPDATE outbound_approvals
			SET status = 'pending', decided_at = NULL, decided_by = NULL
			WHERE id = $1
		`, created.Approval.ID)
		if reopenErr == nil || !strings.Contains(reopenErr.Error(), "approval_transition") {
			t.Fatalf("expected guard_approval_transition failure on reopening terminal row, got %v", reopenErr)
		}
	})
}

func TestApprovalSameTextAcrossTwoThreadsNeverReusesOutboxID(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Seed second thread in the SAME inbox.
		thread2 := uuid.NewString()
		parent2 := uuid.NewString()
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO threads (id, inbox_id, org_id, subject, status)
			VALUES ($1, $2, $3, 'Support Inquiry', 'open')
		`, thread2, f.inboxID, f.orgID); err != nil {
			t.Fatalf("seed thread 2: %v", err)
		}
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO messages (
				id, inbox_id, org_id, thread_id, direction, subject, text,
				provider_message_id, internet_message_id, from_json, to_json, cc_json
			)
			VALUES (
				$1, $2, $3, $4, 'inbound', 'Support Inquiry', 'Second thread inbound',
				$5, '<inbound-2@example.test>', '{"name":"Customer","email":"customer@example.test"}',
				'[{"name":"Support","email":"support@local.neuralmail"}]', '[]'
			)
		`, parent2, f.inboxID, f.orgID, thread2, "in-"+parent2); err != nil {
			t.Fatalf("seed thread 2 message: %v", err)
		}

		// Create approvals on thread 1 and thread 2 with IDENTICAL recipient, subject, and body.
		req1 := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, f.actorID, "same-text-1", "customer@example.test", "Re: Support Inquiry", "Thanks, we will check.", time.Time{}, time.Time{})
		req2 := f.buildCreateParamsFor(t, f.orgID, f.inboxID, thread2, parent2, f.actorID, "same-text-2", "customer@example.test", "Re: Support Inquiry", "Thanks, we will check.", time.Time{}, time.Time{})

		app1, err := f.st.CreateApprovalRequestTx(ctx, req1)
		if err != nil {
			t.Fatalf("create approval 1: %v", err)
		}
		app2, err := f.st.CreateApprovalRequestTx(ctx, req2)
		if err != nil {
			t.Fatalf("create approval 2: %v", err)
		}
		if app1.Approval.ContentSHA256 == app2.Approval.ContentSHA256 {
			t.Fatal("distinct threads produced identical content_sha256")
		}

		// Approve thread 1 -> creates active queued outbox row.
		dec1, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app1.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app1.Approval.ContentSHA256,
		})
		if err != nil || dec1.Outcome != store.ApprovalStatusApproved {
			t.Fatalf("approve thread 1: res=%+v err=%v", dec1, err)
		}

		// While thread 1's outbox row is active (queued), approving thread 2 hits
		// idx_outbox_content_dedup -> MUST fail with ErrApprovalDispatchConflict
		// (NEVER reusing thread 1's outbox ID!) and roll back thread 2 completely!
		_, err = f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app2.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app2.Approval.ContentSHA256,
		})
		if !errors.Is(err, store.ErrApprovalDispatchConflict) {
			t.Fatalf("approve thread 2 err = %v, want ErrApprovalDispatchConflict", err)
		}

		// Thread 2 approval MUST remain pending with 0 approved events, 0 outbound messages in thread 2,
		// and thread 1's outbox row untouched.
		got2, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, app2.Approval.ID)
		if err != nil {
			t.Fatalf("read approval 2: %v", err)
		}
		if got2.Status != store.ApprovalStatusPending || got2.DispatchID.Valid {
			t.Fatalf("approval 2 mutated after conflict: status=%q dispatch=%+v", got2.Status, got2.DispatchID)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID); n != 1 {
			t.Fatalf("outbox rows = %d, want 1", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE thread_id = $1 AND direction = 'outbound'`, thread2); n != 0 {
			t.Fatalf("thread 2 outbound messages = %d, want 0", n)
		}
		var outboxApprovalID string
		if err := adminDB.QueryRowContext(ctx, `SELECT approval_id::text FROM outbox_messages WHERE id = $1`, dec1.DispatchID).Scan(&outboxApprovalID); err != nil {
			t.Fatalf("check thread 1 outbox row: %v", err)
		}
		if outboxApprovalID != app1.Approval.ID {
			t.Fatalf("thread 1 outbox approval_id = %q, want %q", outboxApprovalID, app1.Approval.ID)
		}
	})
}

func TestApprovalStrictEnqueueAndMessageConflictRollback(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Case 1: Pre-existing collision on messages(inbox_id, provider_message_id) in another thread
		// MUST fail with ErrApprovalDispatchConflict without reassigning the existing message's thread_id.
		otherThread := uuid.NewString()
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO threads (id, inbox_id, org_id, subject, status)
			VALUES ($1, $2, $3, 'Other Thread', 'open')
		`, otherThread, f.inboxID, f.orgID); err != nil {
			t.Fatalf("seed other thread: %v", err)
		}
		collidingID := uuid.NewString()
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO messages (id, inbox_id, org_id, thread_id, direction, subject, text, provider_message_id, from_json, to_json, cc_json)
			VALUES ($1, $2, $3, $4, 'outbound', 'Existing', 'existing text', $5, '{}', '[]', '[]')
		`, uuid.NewString(), f.inboxID, f.orgID, otherThread, collidingID); err != nil {
			t.Fatalf("seed colliding message: %v", err)
		}

		app1, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-msg-conflict", "Re: Msg Conflict", "body1", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval 1: %v", err)
		}
		_, err = f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app1.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app1.Approval.ContentSHA256,
			PrepareApprove: func(ctx context.Context, scoped *store.Store, rec store.ApprovalRecord, env approval.CanonicalEnvelopeV1, _ string) (store.ApproveDispatchPlan, error) {
				return store.ApproveDispatchPlan{
					Outbox: store.OutboxMessage{
						ID:             collidingID,
						OrgID:          rec.OrgID,
						InboxID:        rec.InboxID,
						ApprovalID:     sql.NullString{String: rec.ID, Valid: true},
						Provider:       "smtp",
						IdempotencyKey: "approval:" + collidingID,
						To:             env.ToAddress,
						From:           env.FromAddress,
						Subject:        env.Subject,
						TextBody:       env.TextBody,
					},
					OutboundMessage: store.Message{
						ID:                collidingID,
						OrgID:             rec.OrgID,
						InboxID:           rec.InboxID,
						ThreadID:          env.ThreadID,
						Direction:         "outbound",
						Subject:           env.Subject,
						Text:              env.TextBody,
						ProviderMessageID: collidingID,
						From:              store.Participant{Email: env.FromAddress},
						To:                []store.Participant{{Email: env.ToAddress}},
					},
				}, nil
			},
		})
		if !errors.Is(err, store.ErrApprovalDispatchConflict) {
			t.Fatalf("message conflict err = %v, want ErrApprovalDispatchConflict", err)
		}

		// Verify existing message kept its original thread_id and approval 1 rolled back to pending with 0 outbox rows!
		var existingThread string
		if err := adminDB.QueryRowContext(ctx, `SELECT thread_id::text FROM messages WHERE inbox_id = $1 AND provider_message_id = $2`, f.inboxID, collidingID).Scan(&existingThread); err != nil {
			t.Fatalf("read colliding message: %v", err)
		}
		if existingThread != otherThread {
			t.Fatalf("existing message thread hijacked: got %s want %s", existingThread, otherThread)
		}
		got1, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, app1.Approval.ID)
		if err != nil || got1.Status != store.ApprovalStatusPending {
			t.Fatalf("approval 1 after message conflict: status=%q err=%v", got1.Status, err)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID); n != 0 {
			t.Fatalf("outbox rows after message conflict rollback = %d, want 0", n)
		}

		// Case 2: Pre-existing collision on outbox_messages(org_id, idempotency_key) rolls back cleanly.
		collidingOutboxID := uuid.NewString()
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO outbox_messages (id, org_id, inbox_id, provider, idempotency_key, "to", "from", subject, text_body, status)
			VALUES ($1, $2, $3, 'smtp', $4, 'other@example.test', 'support@local.neuralmail', 'Legacy', 'legacy', 'sent')
		`, uuid.NewString(), f.orgID, f.inboxID, "approval:"+collidingOutboxID); err != nil {
			t.Fatalf("seed colliding outbox key: %v", err)
		}
		_, err = f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app1.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app1.Approval.ContentSHA256,
			PrepareApprove: func(ctx context.Context, scoped *store.Store, rec store.ApprovalRecord, env approval.CanonicalEnvelopeV1, _ string) (store.ApproveDispatchPlan, error) {
				return store.ApproveDispatchPlan{
					Outbox: store.OutboxMessage{
						ID:             collidingOutboxID,
						OrgID:          rec.OrgID,
						InboxID:        rec.InboxID,
						ApprovalID:     sql.NullString{String: rec.ID, Valid: true},
						Provider:       "smtp",
						IdempotencyKey: "approval:" + collidingOutboxID,
						To:             env.ToAddress,
						From:           env.FromAddress,
						Subject:        env.Subject,
						TextBody:       env.TextBody,
					},
					OutboundMessage: store.Message{
						ID:                collidingOutboxID,
						OrgID:             rec.OrgID,
						InboxID:           rec.InboxID,
						ThreadID:          env.ThreadID,
						Direction:         "outbound",
						Subject:           env.Subject,
						Text:              env.TextBody,
						ProviderMessageID: collidingOutboxID,
						From:              store.Participant{Email: env.FromAddress},
						To:                []store.Participant{{Email: env.ToAddress}},
					},
				}, nil
			},
		})
		if !errors.Is(err, store.ErrApprovalDispatchConflict) {
			t.Fatalf("outbox key conflict err = %v, want ErrApprovalDispatchConflict", err)
		}

		// Case 3: Suppressed recipient refuses enqueue WITHOUT inserting a failed/suppressed outbox row.
		if err := f.st.AddSuppression(ctx, f.orgID, "customer@example.test", "hard_bounce", "manual"); err != nil {
			t.Fatalf("add suppression: %v", err)
		}
		_, err = f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app1.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app1.Approval.ContentSHA256,
		})
		if !errors.Is(err, store.ErrRecipientSuppressed) {
			t.Fatalf("suppressed recipient err = %v, want ErrRecipientSuppressed", err)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1 AND approval_id IS NOT NULL`, f.orgID); n != 0 {
			t.Fatalf("suppressed enqueue must not create outbox row, got %d", n)
		}
	})
}

func TestProtectedRowsBlockedFromReplayAndResendMigration(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Create and approve a protected message.
		appRes, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-replay-guard", "Re: Protected", "protected body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}
		dec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            appRes.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &appRes.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve: %v", err)
		}

		// Also enqueue a legacy (non-approval) SMTP row in the same DB.
		legacyID, err := f.st.EnqueueOutboxMessage(ctx, store.OutboxMessage{
			OrgID:          f.orgID,
			InboxID:        f.inboxID,
			Provider:       "smtp",
			IdempotencyKey: "legacy-resend-mig",
			To:             "legacy@example.test",
			From:           "support@local.neuralmail",
			Subject:        "Legacy",
			TextBody:       "legacy body",
		})
		if err != nil {
			t.Fatalf("enqueue legacy: %v", err)
		}

		// MigrateOutboxProviderToResend MUST migrate ONLY the legacy row, leaving protected row on smtp!
		migrated, err := f.st.MigrateOutboxProviderToResend(ctx)
		if err != nil {
			t.Fatalf("MigrateOutboxProviderToResend: %v", err)
		}
		if migrated != 1 {
			t.Fatalf("migrated = %d, want 1 (only legacy row)", migrated)
		}
		var protectedProvider, legacyProvider string
		if err := adminDB.QueryRowContext(ctx, `SELECT provider FROM outbox_messages WHERE id = $1`, dec.DispatchID).Scan(&protectedProvider); err != nil {
			t.Fatalf("read protected provider: %v", err)
		}
		if err := adminDB.QueryRowContext(ctx, `SELECT provider FROM outbox_messages WHERE id = $1`, legacyID).Scan(&legacyProvider); err != nil {
			t.Fatalf("read legacy provider: %v", err)
		}
		if protectedProvider != "smtp" || legacyProvider != "resend" {
			t.Fatalf("providers: protected=%q legacy=%q, want smtp & resend", protectedProvider, legacyProvider)
		}

		// Fail the protected row and verify ReplayOutboxMessage refuses with ErrProtectedOutboxOperationForbidden.
		if _, err := adminDB.ExecContext(ctx, `UPDATE outbox_messages SET status = 'failed', last_error = 'smtp_550' WHERE id = $1`, dec.DispatchID); err != nil {
			t.Fatalf("fail protected outbox row: %v", err)
		}
		replayed, err := f.st.ReplayOutboxMessage(ctx, f.orgID, dec.DispatchID)
		if !errors.Is(err, store.ErrProtectedOutboxOperationForbidden) || replayed {
			t.Fatalf("ReplayOutboxMessage(protected) = (%t, %v), want (false, ErrProtectedOutboxOperationForbidden)", replayed, err)
		}
		var statusAfter string
		if err := adminDB.QueryRowContext(ctx, `SELECT status FROM outbox_messages WHERE id = $1`, dec.DispatchID).Scan(&statusAfter); err != nil {
			t.Fatalf("read status: %v", err)
		}
		if statusAfter != "failed" {
			t.Fatalf("protected row status changed to %q after refused replay", statusAfter)
		}
	})
}

func TestApprovalCommitFaultInjectionRollsBackAtomically(t *testing.T) {
	stages := []string{"after_outbox", "after_message", "after_update", "after_event", "after_audit"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
				f := setupApprovalFixture(t, ctx, adminDB, dsn)
				created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-fault-"+stage, "Re: Fault", "fault body", time.Time{}, time.Time{}))
				if err != nil {
					t.Fatalf("create approval: %v", err)
				}

				injectedErr := errors.New("injected fault at " + stage)
				store.SetApprovalCommitFaultHookForTest(t, func(gotStage string) error {
					if gotStage == stage {
						return injectedErr
					}
					return nil
				})

				_, err = f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
					OrgID:                 f.orgID,
					InboxID:               f.inboxID,
					ApprovalID:            created.Approval.ID,
					Action:                store.ApprovalDecisionApprove,
					ActorID:               f.operatorID,
					ExpectedContentSHA256: &created.Approval.ContentSHA256,
				})
				if !errors.Is(err, injectedErr) {
					t.Fatalf("stage %s err = %v, want %v", stage, err, injectedErr)
				}

				got, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, created.Approval.ID)
				if err != nil {
					t.Fatalf("read approval after fault: %v", err)
				}
				if got.Status != store.ApprovalStatusPending || got.DispatchID.Valid {
					t.Fatalf("stage %s did not roll back approval: status=%q dispatch=%+v", stage, got.Status, got.DispatchID)
				}
				if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID); n != 0 {
					t.Fatalf("stage %s leaked %d outbox rows", stage, n)
				}
				if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE org_id = $1 AND direction = 'outbound'`, f.orgID); n != 0 {
					t.Fatalf("stage %s leaked %d outbound messages", stage, n)
				}
				if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE approval_id = $1 AND kind IN ('approved','rejected','cancelled','expired','invalidated')`, created.Approval.ID); n != 0 {
					t.Fatalf("stage %s leaked %d decision events", stage, n)
				}
				if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM audit_log WHERE replay_id = $1`, "approval:"+created.Approval.ID+":approved"); n != 0 {
					t.Fatalf("stage %s leaked %d audit_log rows", stage, n)
				}
			})
		})
	}
}

func TestApprovalAuditWriteFailureAbortsDecision(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)
		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-audit-fail", "Re: Audit Fail", "audit fail body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}

		// Force a real PostgreSQL failure on audit_log INSERT via trigger.
		if _, err := adminDB.ExecContext(ctx, `
			CREATE FUNCTION fail_audit_insert() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'simulated audit_log write failure';
			END $$;
			CREATE TRIGGER trg_fail_audit_insert BEFORE INSERT ON audit_log
			FOR EACH ROW EXECUTE FUNCTION fail_audit_insert();
		`); err != nil {
			t.Fatalf("install audit fail trigger: %v", err)
		}

		_, err = f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		})
		if err == nil || !strings.Contains(err.Error(), "simulated audit_log write failure") {
			t.Fatalf("expected audit_log write failure, got %v", err)
		}

		// Entire approval transaction MUST roll back cleanly.
		got, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, created.Approval.ID)
		if err != nil {
			t.Fatalf("read approval: %v", err)
		}
		if got.Status != store.ApprovalStatusPending || got.DispatchID.Valid {
			t.Fatalf("expected pending after audit failure, got status=%q dispatch=%+v", got.Status, got.DispatchID)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID); n != 0 {
			t.Fatalf("outbox rows after audit failure = %d, want 0", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE org_id = $1 AND direction = 'outbound'`, f.orgID); n != 0 {
			t.Fatalf("outbound messages after audit failure = %d, want 0", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE approval_id = $1 AND kind = 'approved'`, created.Approval.ID); n != 0 {
			t.Fatalf("approved events after audit failure = %d, want 0", n)
		}

		// Remove the failing trigger -> retry succeeds cleanly with 1 audit_log entry!
		if _, err := adminDB.ExecContext(ctx, `DROP TRIGGER trg_fail_audit_insert ON audit_log; DROP FUNCTION fail_audit_insert();`); err != nil {
			t.Fatalf("drop audit fail trigger: %v", err)
		}
		dec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		})
		if err != nil || dec.Outcome != store.ApprovalStatusApproved {
			t.Fatalf("approve after removing trigger: res=%+v err=%v", dec, err)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM audit_log WHERE replay_id = $1 AND tool_call_id IS NULL AND actor = $2`, "approval:"+created.Approval.ID+":approved", f.operatorID); n != 1 {
			t.Fatalf("audit_log rows = %d, want 1", n)
		}
	})
}

func TestApprovalLostCommitResponseConvergesIdempotently(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)
		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-lost-commit", "Re: Lost Commit", "lost commit body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}

		// First approve commits on DB (caller simulates lost HTTP response and retries).
		first, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		})
		if err != nil || first.AlreadyResolved || first.DispatchID == "" {
			t.Fatalf("first approve: res=%+v err=%v", first, err)
		}

		// Replay with identical content_sha256 converges idempotently.
		second, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &created.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("replay approve failed: %v", err)
		}
		if !second.AlreadyResolved || second.Outcome != store.ApprovalStatusApproved ||
			second.DispatchID != first.DispatchID || second.MessageID != first.MessageID {
			t.Fatalf("replay did not converge: first=%+v second=%+v", first, second)
		}

		// Replay with mismatched content_sha256 MUST still fail with ErrApprovalContentMismatch!
		wrongHash := sha256.Sum256([]byte("wrong"))
		if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            created.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &wrongHash,
		}); !errors.Is(err, store.ErrApprovalContentMismatch) {
			t.Fatalf("replay with wrong hash err = %v, want ErrApprovalContentMismatch", err)
		}

		// Verify zero duplicate outbox/message/event rows.
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE approval_id = $1`, created.Approval.ID); n != 1 {
			t.Fatalf("outbox rows = %d, want 1", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE id = $1 AND direction = 'outbound'`, first.DispatchID); n != 1 {
			t.Fatalf("outbound messages = %d, want 1", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE approval_id = $1 AND kind = 'approved'`, created.Approval.ID); n != 1 {
			t.Fatalf("approved events = %d, want 1", n)
		}
	})
}

func TestApprovalQuotasPerInboxPerActorAndPerMinute(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// 1. Per-actor pending quota: 20 pending allowed, 21st rejected with ErrApprovalLimitExceeded.
		actor1 := f.actorID
		var firstParams store.CreateApprovalRequestParams
		var firstID string
		for i := 0; i < store.ApprovalMaxPendingPerActor; i++ {
			p := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, actor1,
				fmt.Sprintf("quota-a1-%02d", i), "customer@example.test", "Re: Quota", fmt.Sprintf("body %d", i), time.Time{}, time.Time{})
			res, err := f.st.CreateApprovalRequestTx(ctx, p)
			if err != nil {
				t.Fatalf("create actor1 #%d: %v", i, err)
			}
			if i == 0 {
				firstParams = p
				firstID = res.Approval.ID
			}
		}
		p21 := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, actor1,
			"quota-a1-overflow", "customer@example.test", "Re: Quota", "overflow", time.Time{}, time.Time{})
		if _, err := f.st.CreateApprovalRequestTx(ctx, p21); !errors.Is(err, store.ErrApprovalLimitExceeded) {
			t.Fatalf("21st pending for actor1 err = %v, want ErrApprovalLimitExceeded", err)
		}

		// Idempotent replay MUST STILL SUCCEED while actor queue is full!
		replayRes, err := f.st.CreateApprovalRequestTx(ctx, firstParams)
		if err != nil || !replayRes.Replayed || replayRes.Approval.ID != firstID {
			t.Fatalf("idempotent replay while full: res=%+v err=%v", replayRes, err)
		}

		// Operator decisions MUST STILL SUCCEED while queue is full!
		decRes, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            firstID,
			Action:                store.ApprovalDecisionReject,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &firstParams.ContentSHA256,
			ReasonCode:            "quota_test_reject",
		})
		if err != nil || decRes.Outcome != store.ApprovalStatusRejected {
			t.Fatalf("operator reject while full: res=%+v err=%v", decRes, err)
		}

		// 2. Per-minute creation quota (30 created/min/actor):
		// actor1 has 20 created in last minute (19 pending + 1 rejected).
		// Create + cancel 10 more -> reaches 30 created/min, 31st MUST fail even with <20 pending!
		for i := 0; i < 10; i++ {
			p := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, actor1,
				fmt.Sprintf("quota-rate-%02d", i), "customer@example.test", "Re: Rate", fmt.Sprintf("rate %d", i), time.Time{}, time.Time{})
			res, err := f.st.CreateApprovalRequestTx(ctx, p)
			if err != nil {
				t.Fatalf("create rate #%d: %v", i, err)
			}
			if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
				OrgID:      f.orgID,
				InboxID:    f.inboxID,
				ApprovalID: res.Approval.ID,
				Action:     store.ApprovalDecisionCancel,
				ActorID:    actor1,
			}); err != nil {
				t.Fatalf("cancel rate #%d: %v", i, err)
			}
		}
		pRateOverflow := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, actor1,
			"quota-rate-overflow", "customer@example.test", "Re: Rate", "rate overflow", time.Time{}, time.Time{})
		if _, err := f.st.CreateApprovalRequestTx(ctx, pRateOverflow); !errors.Is(err, store.ErrApprovalLimitExceeded) {
			t.Fatalf("31st created/min for actor1 err = %v, want ErrApprovalLimitExceeded", err)
		}

		// 3. Per-inbox pending quota (100 pending/inbox across distinct actors):
		// Currently 19 pending in inbox (from actor1). Add 4 actors x 20 = 80 more (total 99),
		// plus 1 from actor6 = 100, then 101st from actor6 MUST fail with ErrApprovalLimitExceeded!
		for a := 0; a < 4; a++ {
			act := uuid.NewString()
			for i := 0; i < 20; i++ {
				p := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, act,
					fmt.Sprintf("inbox-a%d-%02d", a, i), "customer@example.test", "Re: Inbox", fmt.Sprintf("b %d %d", a, i), time.Time{}, time.Time{})
				if _, err := f.st.CreateApprovalRequestTx(ctx, p); err != nil {
					t.Fatalf("create inbox filler a%d #%d: %v", a, i, err)
				}
			}
		}
		actor6 := uuid.NewString()
		p100 := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, actor6,
			"inbox-100", "customer@example.test", "Re: Inbox", "hundredth", time.Time{}, time.Time{})
		if _, err := f.st.CreateApprovalRequestTx(ctx, p100); err != nil {
			t.Fatalf("100th pending in inbox failed: %v", err)
		}
		p101 := f.buildCreateParamsFor(t, f.orgID, f.inboxID, f.threadID, f.parentID, actor6,
			"inbox-101", "customer@example.test", "Re: Inbox", "hundred-first", time.Time{}, time.Time{})
		if _, err := f.st.CreateApprovalRequestTx(ctx, p101); !errors.Is(err, store.ErrApprovalLimitExceeded) {
			t.Fatalf("101st pending in inbox err = %v, want ErrApprovalLimitExceeded", err)
		}
	})
}

func TestLegacyClaimExcludesApprovalRowsAndOSSWorkerRequiresGate(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Enqueue 1 protected approval-backed outbox row.
		appRes, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-mixed-prot", "Re: Protected", "protected body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}
		dec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            appRes.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &appRes.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve: %v", err)
		}

		// Enqueue 1 legacy (approval_id IS NULL) outbox row.
		legacyID, err := f.st.EnqueueOutboxMessage(ctx, store.OutboxMessage{
			OrgID:          f.orgID,
			InboxID:        f.inboxID,
			Provider:       "smtp",
			IdempotencyKey: "k-mixed-legacy",
			To:             "legacy@example.test",
			From:           "support@local.neuralmail",
			Subject:        "Legacy Mail",
			TextBody:       "legacy body",
		})
		if err != nil {
			t.Fatalf("enqueue legacy: %v", err)
		}

		// Legacy ClaimOutboxMessages MUST return ONLY the legacy row and leave protected row queued!
		claimed, err := f.st.ClaimOutboxMessages(ctx, 10, "legacy-worker", time.Now().UTC().Add(time.Minute), 5*time.Minute)
		if err != nil {
			t.Fatalf("legacy ClaimOutboxMessages: %v", err)
		}
		if len(claimed) != 1 || claimed[0].ID != legacyID {
			t.Fatalf("legacy claim returned %+v, want only legacyID=%s", claimed, legacyID)
		}

		// Also verify a fresh Store without RefreshApprovalSchemaCapability called still excludes approval rows on Core 33!
		uninitializedStore, err := store.Open(f.runtimeDSN)
		if err != nil {
			t.Fatalf("open uninitialized store: %v", err)
		}
		defer uninitializedStore.Close()
		claimed2, err := uninitializedStore.ClaimOutboxMessages(ctx, 10, "legacy-worker-2", time.Now().UTC().Add(time.Minute), 5*time.Minute)
		if err != nil {
			t.Fatalf("uninitialized ClaimOutboxMessages: %v", err)
		}
		if len(claimed2) != 0 {
			t.Fatalf("uninitialized legacy claimer unexpectedly claimed protected rows: %+v", claimed2)
		}

		var protectedStatus string
		if err := adminDB.QueryRowContext(ctx, `SELECT status FROM outbox_messages WHERE id = $1`, dec.DispatchID).Scan(&protectedStatus); err != nil {
			t.Fatalf("read protected outbox status: %v", err)
		}
		if protectedStatus != "queued" {
			t.Fatalf("protected row status = %q, want queued", protectedStatus)
		}

		// ClaimApprovedOutboxMessages claims ONLY approval_id IS NOT NULL rows and populates ApprovalID.
		approvedClaimed, err := f.st.ClaimApprovedOutboxMessages(ctx, 10, "protected-worker-lease", time.Now().UTC().Add(time.Minute), 5*time.Minute)
		if err != nil {
			t.Fatalf("ClaimApprovedOutboxMessages: %v", err)
		}
		if len(approvedClaimed) != 1 || approvedClaimed[0].ID != dec.DispatchID ||
			!approvedClaimed[0].ApprovalID.Valid || approvedClaimed[0].ApprovalID.String != appRes.Approval.ID {
			t.Fatalf("ClaimApprovedOutboxMessages returned %+v, want dispatch=%s approval=%s", approvedClaimed, dec.DispatchID, appRes.Approval.ID)
		}
	})
}

func TestApprovalRestoreQuarantineTxAndWorkerGenerationFence(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// Register worker lease at generation 1.
		lease, err := f.st.RegisterWorkerLease(ctx, "worker-gen1")
		if err != nil || lease.WorkerGeneration != 1 {
			t.Fatalf("RegisterWorkerLease: lease=%+v err=%v", lease, err)
		}
		if err := f.st.HeartbeatWorkerLease(ctx, lease.LeaseID, lease.WorkerGeneration); err != nil {
			t.Fatalf("HeartbeatWorkerLease: %v", err)
		}
		if err := f.st.VerifyWorkerLeaseAndGeneration(ctx, lease.LeaseID, lease.WorkerGeneration); err != nil {
			t.Fatalf("VerifyWorkerLeaseAndGeneration: %v", err)
		}

		// Approval 1: approved and left unstarted (queued) — simulates backup snapshot before delivery.
		app1, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-quarantine-1", "Re: Q1", "body q1", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create app1: %v", err)
		}
		dec1, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app1.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app1.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve app1: %v", err)
		}

		// Approval 2: approved AND attempt started by live worker-gen1.
		app2, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-quarantine-2", "Re: Q2", "body q2", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create app2: %v", err)
		}
		dec2, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app2.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app2.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve app2: %v", err)
		}
		if _, err := f.st.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
			OrgID:            f.orgID,
			InboxID:          f.inboxID,
			ApprovalID:       app2.Approval.ID,
			DispatchID:       dec2.DispatchID,
			LeaseID:          lease.LeaseID,
			WorkerGeneration: lease.WorkerGeneration,
			ActorID:          f.systemID,
		}); err != nil {
			t.Fatalf("StartApprovalAttemptTx(app2): %v", err)
		}

		// Second StartApprovalAttemptTx on same dispatch MUST fail with ErrApprovalDispatchConflict!
		if _, err := f.st.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
			OrgID:            f.orgID,
			InboxID:          f.inboxID,
			ApprovalID:       app2.Approval.ID,
			DispatchID:       dec2.DispatchID,
			LeaseID:          lease.LeaseID,
			WorkerGeneration: lease.WorkerGeneration,
			ActorID:          f.systemID,
		}); !errors.Is(err, store.ErrApprovalDispatchConflict) {
			t.Fatalf("second StartApprovalAttemptTx err = %v, want ErrApprovalDispatchConflict", err)
		}

		// While worker-gen1 is still live, ReconcileApprovalAttemptTx MUST fail with ErrReconcileBlockedActiveWorker!
		ev2 := uuid.NewString()
		if _, err := f.st.ReconcileApprovalAttemptTx(ctx, store.ReconcileApprovalAttemptParams{
			OrgID:                  f.orgID,
			InboxID:                f.inboxID,
			ApprovalID:             app2.Approval.ID,
			DispatchID:             dec2.DispatchID,
			ActorID:                f.operatorID,
			Resolution:             store.ApprovalAttemptFailed,
			EvidenceID:             ev2,
			AttemptQuarantineDelay: 120 * time.Second,
		}); !errors.Is(err, store.ErrReconcileBlockedActiveWorker) {
			t.Fatalf("reconcile while worker active err = %v, want ErrReconcileBlockedActiveWorker", err)
		}

		// Fence workers: advances deployment_generation to 2 and revokes worker-gen1!
		newGen, revokedN, err := f.st.RevokeWorkersAndAdvanceGenerationTx(ctx)
		if err != nil || newGen != 2 || revokedN != 1 {
			t.Fatalf("RevokeWorkersAndAdvanceGenerationTx = (gen=%d, revoked=%d, err=%v), want (2, 1, nil)", newGen, revokedN, err)
		}
		if err := f.st.VerifyWorkerLeaseAndGeneration(ctx, lease.LeaseID, lease.WorkerGeneration); !errors.Is(err, store.ErrWorkerFenceRevoked) {
			t.Fatalf("VerifyWorkerLeaseAndGeneration after fence = %v, want ErrWorkerFenceRevoked", err)
		}
		if err := f.st.HeartbeatWorkerLease(ctx, lease.LeaseID, lease.WorkerGeneration); !errors.Is(err, store.ErrWorkerFenceRevoked) {
			t.Fatalf("HeartbeatWorkerLease after fence = %v, want ErrWorkerFenceRevoked", err)
		}

		// Run QuarantinePendingDispatchesTx: quarantines BOTH unstarted app1 AND lingering started app2!
		qRes, err := f.st.QuarantinePendingDispatchesTx(ctx, f.orgID, f.inboxID, f.operatorID)
		if err != nil {
			t.Fatalf("QuarantinePendingDispatchesTx: %v", err)
		}
		if qRes.QuarantinedUnstarted != 1 || qRes.QuarantinedStarted != 1 {
			t.Fatalf("QuarantinePendingDispatchesTx = %+v, want {Unstarted:1, Started:1}", qRes)
		}

		// Re-running QuarantinePendingDispatchesTx MUST be completely idempotent (0 new rows/events)!
		qRes2, err := f.st.QuarantinePendingDispatchesTx(ctx, f.orgID, f.inboxID, f.operatorID)
		if err != nil || qRes2.QuarantinedUnstarted != 0 || qRes2.QuarantinedStarted != 0 {
			t.Fatalf("idempotent QuarantinePendingDispatchesTx = %+v, err=%v", qRes2, err)
		}

		// Paused old worker waking up CANNOT overwrite unknown via FinishApprovalAttemptTx!
		if err := f.st.FinishApprovalAttemptTx(ctx, store.FinishApprovalAttemptParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: app2.Approval.ID,
			DispatchID: dec2.DispatchID,
			LeaseID:    lease.LeaseID,
			Outcome:    store.ApprovalAttemptSent,
			ActorID:    f.systemID,
		}); !errors.Is(err, store.ErrApprovalInvalidState) {
			t.Fatalf("late FinishApprovalAttemptTx after quarantine = %v, want ErrApprovalInvalidState", err)
		}

		// Both approvals report DeliveryStatus == "unknown" (overriding outbox.status == "failed")
		// and ClaimApprovedOutboxMessages returns 0 claimable rows!
		for _, appID := range []string{app1.Approval.ID, app2.Approval.ID} {
			rec, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, appID)
			if err != nil {
				t.Fatalf("get quarantined approval %s: %v", appID, err)
			}
			if rec.DeliveryStatus != store.ApprovalAttemptUnknown {
				t.Fatalf("approval %s delivery_status = %q, want unknown", appID, rec.DeliveryStatus)
			}
			if !rec.OutboxStatus.Valid || rec.OutboxStatus.String != "failed" {
				t.Fatalf("approval %s outbox status = %+v, want failed", appID, rec.OutboxStatus)
			}
		}
		if claimed, err := f.st.ClaimApprovedOutboxMessages(ctx, 10, "new-worker", time.Now().UTC().Add(time.Hour), time.Second); err != nil || len(claimed) != 0 {
			t.Fatalf("quarantined rows must not be claimable: claimed=%+v err=%v", claimed, err)
		}

		// Reconcile app1 (restore-quarantined -> sent) and app2 (fenced worker -> failed).
		ev1 := uuid.NewString()
		rec1, err := f.st.ReconcileApprovalAttemptTx(ctx, store.ReconcileApprovalAttemptParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: app1.Approval.ID,
			DispatchID: dec1.DispatchID,
			ActorID:    f.operatorID,
			Resolution: store.ApprovalAttemptSent,
			EvidenceID: ev1,
			ReasonCode: "verified_in_smtp_log",
		})
		if err != nil || rec1.AlreadyReconciled || rec1.Approval.DeliveryStatus != store.ApprovalAttemptSent {
			t.Fatalf("reconcile app1: res=%+v err=%v", rec1, err)
		}
		// Identical replay is idempotent.
		rec1Replay, err := f.st.ReconcileApprovalAttemptTx(ctx, store.ReconcileApprovalAttemptParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: app1.Approval.ID,
			DispatchID: dec1.DispatchID,
			ActorID:    f.operatorID,
			Resolution: store.ApprovalAttemptSent,
			EvidenceID: ev1,
		})
		if err != nil || !rec1Replay.AlreadyReconciled {
			t.Fatalf("reconcile app1 replay: res=%+v err=%v", rec1Replay, err)
		}
		// Contradictory reconcile MUST fail with ErrReconcileConflict!
		if _, err := f.st.ReconcileApprovalAttemptTx(ctx, store.ReconcileApprovalAttemptParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: app1.Approval.ID,
			DispatchID: dec1.DispatchID,
			ActorID:    f.operatorID,
			Resolution: store.ApprovalAttemptFailed,
			EvidenceID: uuid.NewString(),
		}); !errors.Is(err, store.ErrReconcileConflict) {
			t.Fatalf("contradictory reconcile err = %v, want ErrReconcileConflict", err)
		}

		// Reconcile app2 now succeeds since worker-gen1 was fenced!
		rec2, err := f.st.ReconcileApprovalAttemptTx(ctx, store.ReconcileApprovalAttemptParams{
			OrgID:      f.orgID,
			InboxID:    f.inboxID,
			ApprovalID: app2.Approval.ID,
			DispatchID: dec2.DispatchID,
			ActorID:    f.operatorID,
			Resolution: store.ApprovalAttemptFailed,
			EvidenceID: ev2,
		})
		if err != nil || rec2.AlreadyReconciled || rec2.Approval.DeliveryStatus != store.ApprovalAttemptFailed {
			t.Fatalf("reconcile app2: res=%+v err=%v", rec2, err)
		}

		// Also verify ExpireStaleStartedAttemptsBatch quarantines stale started attempts past quarantineDelay!
		lease2, err := f.st.RegisterWorkerLease(ctx, "worker-gen2")
		if err != nil || lease2.WorkerGeneration != 2 {
			t.Fatalf("register worker-gen2: lease=%+v err=%v", lease2, err)
		}
		app3, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-stale-sweep", "Re: Stale", "stale body", time.Time{}, time.Time{}))
		if err != nil {
			t.Fatalf("create app3: %v", err)
		}
		dec3, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            app3.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &app3.Approval.ContentSHA256,
		})
		if err != nil {
			t.Fatalf("approve app3: %v", err)
		}
		if _, err := f.st.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
			OrgID:            f.orgID,
			InboxID:          f.inboxID,
			ApprovalID:       app3.Approval.ID,
			DispatchID:       dec3.DispatchID,
			LeaseID:          lease2.LeaseID,
			WorkerGeneration: lease2.WorkerGeneration,
			ActorID:          f.systemID,
		}); err != nil {
			t.Fatalf("start attempt app3: %v", err)
		}
		// Backdate started_at past 120s delay and run ExpireStaleStartedAttemptsBatch.
		if _, err := adminDB.ExecContext(ctx, `UPDATE approval_attempts SET started_at = clock_timestamp() - interval '180 seconds' WHERE dispatch_id = $1`, dec3.DispatchID); err != nil {
			t.Fatalf("backdate started_at: %v", err)
		}
		swept, err := f.st.ExpireStaleStartedAttemptsBatch(ctx, f.orgID, f.inboxID, f.systemID, 120*time.Second, 100)
		if err != nil || swept != 1 {
			t.Fatalf("ExpireStaleStartedAttemptsBatch = (%d, %v), want (1, nil)", swept, err)
		}
		rec3, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, app3.Approval.ID)
		if err != nil || rec3.DeliveryStatus != store.ApprovalAttemptUnknown {
			t.Fatalf("app3 after stale sweep: delivery=%q err=%v", rec3.DeliveryStatus, err)
		}
		if err := f.st.StopWorkerLease(ctx, lease2.LeaseID); err != nil {
			t.Fatalf("StopWorkerLease: %v", err)
		}
	})
}
