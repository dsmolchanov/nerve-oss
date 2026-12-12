package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"neuralmail/internal/approval"
	"neuralmail/internal/store"
)

func openSingleConnRuntimeStore(t *testing.T, ctx context.Context, runtimeDSN string) *store.Store {
	t.Helper()
	st, err := store.Open(runtimeDSN)
	if err != nil {
		t.Fatalf("open runtime store: %v", err)
	}
	st.DB().SetMaxOpenConns(1)
	st.DB().SetMaxIdleConns(1)
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RefreshOutboundFenceCapability(ctx); err != nil {
		t.Fatalf("refresh fence capability: %v", err)
	}
	if err := st.RefreshApprovalSchemaCapability(ctx); err != nil {
		t.Fatalf("refresh approval schema capability: %v", err)
	}
	return st
}

func TestConcurrentCreateApprovalSameKeyProducesSingleRow(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)
		stA := openSingleConnRuntimeStore(t, ctx, f.runtimeDSN)
		stB := openSingleConnRuntimeStore(t, ctx, f.runtimeDSN)

		// Align both independent PG16 connections past the fast-path replay check
		// and before LockOrgPolicy so both genuinely race under READ COMMITTED.
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		store.SetApprovalCreateBeforeLockHookForTest(t, func(hCtx context.Context) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-hCtx.Done():
			}
		})

		baseTime := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Microsecond)
		expTime := baseTime.Add(24 * time.Hour)
		paramsA := f.buildCreateParams(t, "race-create-key", "Re: Race", "identical body", baseTime, expTime)
		paramsB := f.buildCreateParams(t, "race-create-key", "Re: Race", "identical body", baseTime, expTime)

		type outcome struct {
			res store.CreateApprovalRequestResult
			err error
		}
		outA := make(chan outcome, 1)
		outB := make(chan outcome, 1)

		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		go func() {
			r, err := stA.CreateApprovalRequestTx(runCtx, paramsA)
			outA <- outcome{res: r, err: err}
		}()
		go func() {
			r, err := stB.CreateApprovalRequestTx(runCtx, paramsB)
			outB <- outcome{res: r, err: err}
		}()

		for i := 0; i < 2; i++ {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for goroutine %d to reach create barrier", i+1)
			}
		}
		close(release)

		resA := <-outA
		resB := <-outB
		if resA.err != nil || resB.err != nil {
			t.Fatalf("concurrent create errors: A=%v B=%v", resA.err, resB.err)
		}
		if resA.res.Approval.ID != resB.res.Approval.ID {
			t.Fatalf("concurrent create produced distinct IDs: A=%s B=%s", resA.res.Approval.ID, resB.res.Approval.ID)
		}
		if resA.res.Replayed == resB.res.Replayed {
			t.Fatalf("expected exactly one creator and one replay, got A.Replayed=%t B.Replayed=%t", resA.res.Replayed, resB.res.Replayed)
		}

		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbound_approvals WHERE org_id = $1`, f.orgID); n != 1 {
			t.Fatalf("outbound_approvals count = %d, want 1", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_payloads WHERE org_id = $1`, f.orgID); n != 1 {
			t.Fatalf("approval_payloads count = %d, want 1", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE org_id = $1 AND kind = 'requested'`, f.orgID); n != 1 {
			t.Fatalf("requested events count = %d, want 1", n)
		}

		// Concurrent conflicting request_sha256 with same key_digest:
		// exactly one creates, the other fails with ErrApprovalIdempotencyConflict.
		entered2 := make(chan struct{}, 2)
		release2 := make(chan struct{})
		store.SetApprovalCreateBeforeLockHookForTest(t, func(hCtx context.Context) {
			entered2 <- struct{}{}
			select {
			case <-release2:
			case <-hCtx.Done():
			}
		})
		conflictA := f.buildCreateParams(t, "race-conflict-key", "Re: Conflict", "body alpha", baseTime, expTime)
		conflictB := f.buildCreateParams(t, "race-conflict-key", "Re: Conflict", "body beta", baseTime, expTime)

		cOutA := make(chan outcome, 1)
		cOutB := make(chan outcome, 1)
		go func() {
			r, err := stA.CreateApprovalRequestTx(runCtx, conflictA)
			cOutA <- outcome{res: r, err: err}
		}()
		go func() {
			r, err := stB.CreateApprovalRequestTx(runCtx, conflictB)
			cOutB <- outcome{res: r, err: err}
		}()
		for i := 0; i < 2; i++ {
			select {
			case <-entered2:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for conflict goroutine %d", i+1)
			}
		}
		close(release2)

		cA := <-cOutA
		cB := <-cOutB
		wins := 0
		conflicts := 0
		for _, c := range []outcome{cA, cB} {
			if c.err == nil {
				wins++
			} else if errors.Is(c.err, store.ErrApprovalIdempotencyConflict) {
				conflicts++
			} else {
				t.Fatalf("unexpected conflict race error: %v", c.err)
			}
		}
		if wins != 1 || conflicts != 1 {
			t.Fatalf("conflict race: wins=%d conflicts=%d, want 1 and 1", wins, conflicts)
		}
	})
}

func TestCreateApprovalReplayBeforeAndAfterNewInboundAndDecision(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)

		// 1. Create initial pending approval.
		params := f.buildCreateParams(t, "k-replay-lifecycle", "Re: Lifecycle", "original reply", time.Time{}, time.Time{})
		first, err := f.st.CreateApprovalRequestTx(ctx, params)
		if err != nil || first.Replayed {
			t.Fatalf("initial create: res=%+v err=%v", first, err)
		}
		origExpires := first.Approval.ExpiresAt

		// 2. Immediate replay returns identical approval without extending TTL.
		replay1, err := f.st.CreateApprovalRequestTx(ctx, params)
		if err != nil || !replay1.Replayed || replay1.Approval.ID != first.Approval.ID {
			t.Fatalf("replay1: res=%+v err=%v", replay1, err)
		}
		if !replay1.Approval.ExpiresAt.Equal(origExpires) {
			t.Fatalf("replay extended expires_at: got %v want %v", replay1.Approval.ExpiresAt, origExpires)
		}

		// 3. New inbound message arrives in the thread; replay with identical input
		// MUST still return the original approval (never creating a second row).
		newInboundID := uuid.NewString()
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO messages (
				id, inbox_id, org_id, thread_id, direction, subject, text,
				provider_message_id, internet_message_id, from_json, to_json, cc_json
			)
			VALUES (
				$1, $2, $3, $4, 'inbound', 'Re: Support Inquiry', 'Follow-up from customer',
				$5, '<inbound-followup@example.test>', '{"name":"Customer","email":"customer@example.test"}',
				'[{"name":"Support","email":"support@local.neuralmail"}]', '[]'
			)
		`, newInboundID, f.inboxID, f.orgID, f.threadID, "in-"+newInboundID); err != nil {
			t.Fatalf("insert new inbound message: %v", err)
		}

		// Even if caller passes BuildEnvelope, replay MUST short-circuit before calling BuildEnvelope!
		calledBuilder := false
		replayAfterInbound, err := f.st.CreateApprovalRequestTx(ctx, store.CreateApprovalRequestParams{
			OrgID:         f.orgID,
			InboxID:       f.inboxID,
			ToolName:      approval.ToolNameSendReply,
			ThreadID:      f.threadID,
			RequestedBy:   f.actorID,
			KeyDigest:     params.KeyDigest,
			RequestSHA256: params.RequestSHA256,
			BuildEnvelope: func(ctx context.Context, scoped *store.Store, approvalID string, createdAt, expiresAt time.Time) (store.CreateApprovalSnapshot, error) {
				calledBuilder = true
				return store.CreateApprovalSnapshot{}, errors.New("builder must not run on replay")
			},
		})
		if err != nil || !replayAfterInbound.Replayed || replayAfterInbound.Approval.ID != first.Approval.ID || calledBuilder {
			t.Fatalf("replay after new inbound: res=%+v err=%v calledBuilder=%t", replayAfterInbound, err, calledBuilder)
		}

		// 4. Reusing same idempotency_key with different body MUST return ErrApprovalIdempotencyConflict.
		diffParams := f.buildCreateParams(t, "k-replay-lifecycle", "Re: Lifecycle", "modified reply body", time.Time{}, time.Time{})
		if _, err := f.st.CreateApprovalRequestTx(ctx, diffParams); !errors.Is(err, store.ErrApprovalIdempotencyConflict) {
			t.Fatalf("different body same key err = %v, want ErrApprovalIdempotencyConflict", err)
		}

		// 5. Approve -> replay reports status="approved", delivery_status="queued".
		dec, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            first.Approval.ID,
			Action:                store.ApprovalDecisionApprove,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &first.Approval.ContentSHA256,
		})
		if err != nil || dec.Outcome != store.ApprovalStatusApproved {
			t.Fatalf("approve: res=%+v err=%v", dec, err)
		}
		replayApproved, err := f.st.CreateApprovalRequestTx(ctx, params)
		if err != nil || !replayApproved.Replayed || replayApproved.Approval.Status != store.ApprovalStatusApproved ||
			replayApproved.Approval.DeliveryStatus != "queued" {
			t.Fatalf("replay after approve: status=%q delivery=%q err=%v", replayApproved.Approval.Status, replayApproved.Approval.DeliveryStatus, err)
		}

		// 6. Start & finish attempt as sent -> replay reflects live delivery_status="sent" (never stale "queued").
		lease, err := f.st.RegisterWorkerLease(ctx, "replay-worker")
		if err != nil {
			t.Fatalf("register lease: %v", err)
		}
		if _, err := f.st.StartApprovalAttemptTx(ctx, store.StartApprovalAttemptParams{
			OrgID:            f.orgID,
			InboxID:          f.inboxID,
			ApprovalID:       first.Approval.ID,
			DispatchID:       dec.DispatchID,
			LeaseID:          lease.LeaseID,
			WorkerGeneration: lease.WorkerGeneration,
			ActorID:          f.systemID,
		}); err != nil {
			t.Fatalf("start attempt: %v", err)
		}
		if err := f.st.FinishApprovalAttemptTx(ctx, store.FinishApprovalAttemptParams{
			OrgID:             f.orgID,
			InboxID:           f.inboxID,
			ApprovalID:        first.Approval.ID,
			DispatchID:        dec.DispatchID,
			LeaseID:           lease.LeaseID,
			Outcome:           store.ApprovalAttemptSent,
			ActorID:           f.systemID,
			ProviderMessageID: "smtp-msg-1",
		}); err != nil {
			t.Fatalf("finish attempt sent: %v", err)
		}
		replaySent, err := f.st.CreateApprovalRequestTx(ctx, params)
		if err != nil || !replaySent.Replayed || replaySent.Approval.DeliveryStatus != store.ApprovalAttemptSent {
			t.Fatalf("replay after sent: delivery=%q err=%v", replaySent.Approval.DeliveryStatus, err)
		}

		// 7. Replay after rejection and after expiry returns terminal status without re-creating or extending TTL.
		rejParams := f.buildCreateParams(t, "k-replay-rej", "Re: Rej", "rej body", time.Time{}, time.Time{})
		rejCreated, err := f.st.CreateApprovalRequestTx(ctx, rejParams)
		if err != nil {
			t.Fatalf("create rej: %v", err)
		}
		if _, err := f.st.DecideApprovalTx(ctx, store.DecideApprovalParams{
			OrgID:                 f.orgID,
			InboxID:               f.inboxID,
			ApprovalID:            rejCreated.Approval.ID,
			Action:                store.ApprovalDecisionReject,
			ActorID:               f.operatorID,
			ExpectedContentSHA256: &rejCreated.Approval.ContentSHA256,
		}); err != nil {
			t.Fatalf("reject: %v", err)
		}
		rejReplay, err := f.st.CreateApprovalRequestTx(ctx, rejParams)
		if err != nil || !rejReplay.Replayed || rejReplay.Approval.Status != store.ApprovalStatusRejected {
			t.Fatalf("replay after reject: status=%q replayed=%t err=%v", rejReplay.Approval.Status, rejReplay.Replayed, err)
		}

		pastCreated := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
		pastExpires := pastCreated.Add(2 * time.Minute)
		expParams := f.buildCreateParams(t, "k-replay-exp", "Re: Exp", "exp body", pastCreated, pastExpires)
		expCreated, err := f.st.CreateApprovalRequestTx(ctx, expParams)
		if err != nil {
			t.Fatalf("create exp: %v", err)
		}
		expReplay, err := f.st.CreateApprovalRequestTx(ctx, expParams)
		if err != nil || !expReplay.Replayed || expReplay.Approval.Status != store.ApprovalStatusExpired ||
			!expReplay.Approval.ExpiresAt.Equal(expCreated.Approval.ExpiresAt) {
			t.Fatalf("replay after expiry: status=%q replayed=%t exp=%v err=%v", expReplay.Approval.Status, expReplay.Replayed, expReplay.Approval.ExpiresAt, err)
		}
	})
}

func TestConcurrentDecisionsMatrix(t *testing.T) {
	cases := []string{
		"approve_vs_approve",
		"approve_vs_reject",
		"approve_vs_cancel",
		"approve_vs_expire",
		"reject_vs_reject",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
				f := setupApprovalFixture(t, ctx, adminDB, dsn)
				stA := openSingleConnRuntimeStore(t, ctx, f.runtimeDSN)
				stB := openSingleConnRuntimeStore(t, ctx, f.runtimeDSN)

				var created store.CreateApprovalRequestResult
				var err error
				if tc == "approve_vs_expire" {
					// Seed an approval whose expires_at is already past clock_timestamp().
					var pgNow time.Time
					if err := adminDB.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&pgNow); err != nil {
						t.Fatalf("read clock_timestamp: %v", err)
					}
					cAt := pgNow.UTC().Add(-3 * time.Minute).Truncate(time.Microsecond)
					eAt := pgNow.UTC().Add(-1 * time.Second).Truncate(time.Microsecond)
					created, err = f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-race-"+tc, "Re: "+tc, "body "+tc, cAt, eAt))
				} else {
					created, err = f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-race-"+tc, "Re: "+tc, "body "+tc, time.Time{}, time.Time{}))
				}
				if err != nil {
					t.Fatalf("create approval for %s: %v", tc, err)
				}

				runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()

				if tc == "approve_vs_expire" {
					// Race DecideApprovalTx(approve) on stA vs ExpirePendingApprovalsBatch on stB.
					startBarrier := make(chan struct{})
					var ready atomic.Int32
					readyCh := make(chan struct{}, 2)

					var wg sync.WaitGroup
					var appRes store.DecideApprovalResult
					var appErr error
					var expCount int
					var expErr error

					wg.Add(2)
					go func() {
						defer wg.Done()
						ready.Add(1)
						readyCh <- struct{}{}
						<-startBarrier
						appRes, appErr = stA.DecideApprovalTx(runCtx, store.DecideApprovalParams{
							OrgID:                 f.orgID,
							InboxID:               f.inboxID,
							ApprovalID:            created.Approval.ID,
							Action:                store.ApprovalDecisionApprove,
							ActorID:               f.operatorID,
							ExpectedContentSHA256: &created.Approval.ContentSHA256,
						})
					}()
					go func() {
						defer wg.Done()
						ready.Add(1)
						readyCh <- struct{}{}
						<-startBarrier
						expCount, expErr = stB.ExpirePendingApprovalsBatch(runCtx, f.orgID, f.inboxID, f.systemID, 100)
					}()

					for i := 0; i < 2; i++ {
						select {
						case <-readyCh:
						case <-time.After(5 * time.Second):
							t.Fatal("timed out waiting for approve_vs_expire goroutines")
						}
					}
					close(startBarrier)
					wg.Wait()

					if !errors.Is(appErr, store.ErrApprovalExpired) || appRes.Outcome != store.ApprovalStatusExpired {
						t.Fatalf("approve_vs_expire: approve got res=%+v err=%v, want Outcome=expired & ErrApprovalExpired", appRes, appErr)
					}
					if expErr != nil {
						t.Fatalf("approve_vs_expire: batch expire err=%v", expErr)
					}
					_ = expCount

					if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE approval_id = $1 AND kind IN ('approved','rejected','cancelled','expired','invalidated')`, created.Approval.ID); n != 1 {
						t.Fatalf("decision events = %d, want 1", n)
					}
					if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID); n != 0 {
						t.Fatalf("outbox rows = %d, want 0", n)
					}
					if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE org_id = $1 AND direction = 'outbound'`, f.orgID); n != 0 {
						t.Fatalf("outbound messages = %d, want 0", n)
					}
					return
				}

				entered := make(chan struct{}, 2)
				release := make(chan struct{})
				store.SetApprovalDecideBeforeLockHookForTest(t, func(hCtx context.Context, _ string) {
					entered <- struct{}{}
					select {
					case <-release:
					case <-hCtx.Done():
					}
				})

				operator2 := uuid.NewString()
				var paramsA, paramsB store.DecideApprovalParams
				switch tc {
				case "approve_vs_approve":
					paramsA = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionApprove, ActorID: f.operatorID,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
					paramsB = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionApprove, ActorID: operator2,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
				case "reject_vs_reject":
					paramsA = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionReject, ActorID: f.operatorID,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
					paramsB = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionReject, ActorID: operator2,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
				case "approve_vs_reject":
					paramsA = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionApprove, ActorID: f.operatorID,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
					paramsB = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionReject, ActorID: operator2,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
				case "approve_vs_cancel":
					paramsA = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionApprove, ActorID: f.operatorID,
						ExpectedContentSHA256: &created.Approval.ContentSHA256,
					}
					paramsB = store.DecideApprovalParams{
						OrgID: f.orgID, InboxID: f.inboxID, ApprovalID: created.Approval.ID,
						Action: store.ApprovalDecisionCancel, ActorID: f.actorID,
					}
				}

				type decOut struct {
					res store.DecideApprovalResult
					err error
				}
				chA := make(chan decOut, 1)
				chB := make(chan decOut, 1)
				go func() {
					r, e := stA.DecideApprovalTx(runCtx, paramsA)
					chA <- decOut{res: r, err: e}
				}()
				go func() {
					r, e := stB.DecideApprovalTx(runCtx, paramsB)
					chB <- decOut{res: r, err: e}
				}()

				for i := 0; i < 2; i++ {
					select {
					case <-entered:
					case <-time.After(5 * time.Second):
						t.Fatalf("%s: timed out waiting for goroutine %d at decision barrier", tc, i+1)
					}
				}
				close(release)

				oA := <-chA
				oB := <-chB

				decisionEvents := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE approval_id = $1 AND kind IN ('approved','rejected','cancelled','expired','invalidated')`, created.Approval.ID)
				if decisionEvents != 1 {
					t.Fatalf("%s: decision events = %d, want exactly 1", tc, decisionEvents)
				}
				outboxRows := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID)
				outboundMsgs := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE org_id = $1 AND direction = 'outbound'`, f.orgID)

				switch tc {
				case "approve_vs_approve":
					if oA.err != nil || oB.err != nil {
						t.Fatalf("approve_vs_approve errors: A=%v B=%v", oA.err, oB.err)
					}
					if oA.res.DispatchID == "" || oA.res.DispatchID != oB.res.DispatchID || oA.res.MessageID != oB.res.MessageID {
						t.Fatalf("approve_vs_approve dispatch mismatch: A=%+v B=%+v", oA.res, oB.res)
					}
					if oA.res.AlreadyResolved == oB.res.AlreadyResolved {
						t.Fatalf("approve_vs_approve expected 1 fresh + 1 replay: A=%t B=%t", oA.res.AlreadyResolved, oB.res.AlreadyResolved)
					}
					if outboxRows != 1 || outboundMsgs != 1 {
						t.Fatalf("approve_vs_approve outbox=%d outboundMsgs=%d, want 1 and 1", outboxRows, outboundMsgs)
					}
				case "reject_vs_reject":
					if oA.err != nil || oB.err != nil {
						t.Fatalf("reject_vs_reject errors: A=%v B=%v", oA.err, oB.err)
					}
					if oA.res.AlreadyResolved == oB.res.AlreadyResolved {
						t.Fatalf("reject_vs_reject expected 1 fresh + 1 replay: A=%t B=%t", oA.res.AlreadyResolved, oB.res.AlreadyResolved)
					}
					if outboxRows != 0 || outboundMsgs != 0 {
						t.Fatalf("reject_vs_reject outbox=%d outboundMsgs=%d, want 0 and 0", outboxRows, outboundMsgs)
					}
				case "approve_vs_reject", "approve_vs_cancel":
					wins := 0
					conflicts := 0
					var winnerOutcome string
					for _, o := range []decOut{oA, oB} {
						if o.err == nil {
							wins++
							winnerOutcome = o.res.Outcome
						} else if errors.Is(o.err, store.ErrApprovalAlreadyResolved) {
							conflicts++
						} else {
							t.Fatalf("%s: unexpected error %v", tc, o.err)
						}
					}
					if wins != 1 || conflicts != 1 {
						t.Fatalf("%s: wins=%d conflicts=%d, want 1 and 1 (A=%+v/%v B=%+v/%v)", tc, wins, conflicts, oA.res, oA.err, oB.res, oB.err)
					}
					if winnerOutcome == store.ApprovalStatusApproved {
						if outboxRows != 1 || outboundMsgs != 1 {
							t.Fatalf("%s approve won but outbox=%d outboundMsgs=%d", tc, outboxRows, outboundMsgs)
						}
					} else {
						if outboxRows != 0 || outboundMsgs != 0 {
							t.Fatalf("%s %s won but outbox=%d outboundMsgs=%d", tc, winnerOutcome, outboxRows, outboundMsgs)
						}
					}
				}
			})
		})
	}
}

func TestApproveWaitingOnLockPastTTLExpiresInsteadOfApproving(t *testing.T) {
	store.WithApprovalTempDB(t, func(ctx context.Context, adminDB *sql.DB, dsn string) {
		f := setupApprovalFixture(t, ctx, adminDB, dsn)
		stB := openSingleConnRuntimeStore(t, ctx, f.runtimeDSN)

		// Compute timestamps from PostgreSQL's own clock_timestamp() so host/PG skew cannot flake.
		var pgNow time.Time
		if err := adminDB.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&pgNow); err != nil {
			t.Fatalf("read pg clock_timestamp: %v", err)
		}
		createdAt := pgNow.UTC().Add(-60 * time.Second).Truncate(time.Microsecond)
		expiresAt := pgNow.UTC().Add(1 * time.Second).Truncate(time.Microsecond)

		created, err := f.st.CreateApprovalRequestTx(ctx, f.buildCreateParams(t, "k-lock-ttl", "Re: Lock TTL", "ttl lock wait body", createdAt, expiresAt))
		if err != nil {
			t.Fatalf("create short-ttl approval: %v", err)
		}

		lockedCh := make(chan int, 1)
		releaseLock := make(chan struct{})
		holderDone := make(chan error, 1)

		// Open a dedicated non-owner raw connection for connA so it holds ONLY the row lock on outbound_approvals
		// (not LockOrgPolicy) and rolls back cleanly on releaseLock.
		connADB, err := store.OpenDB(f.runtimeDSN)
		if err != nil {
			t.Fatalf("open connA db: %v", err)
		}
		defer connADB.Close()
		connADB.SetMaxOpenConns(1)

		go func() {
			tx, err := connADB.BeginTx(ctx, nil)
			if err != nil {
				holderDone <- err
				return
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `
				SELECT set_config('app.cloud_mode', 'false', true),
				       set_config('app.current_org_id', $1, true),
				       set_config('app.approval_inbox_id', $2, true)
			`, f.orgID, f.inboxID); err != nil {
				holderDone <- err
				return
			}
			var holderPID int
			var rowID string
			if err := tx.QueryRowContext(ctx, `
				SELECT pg_backend_pid(), id::text
				FROM outbound_approvals
				WHERE org_id = $1 AND inbox_id = $2 AND id = $3
				FOR UPDATE
			`, f.orgID, f.inboxID, created.Approval.ID).Scan(&holderPID, &rowID); err != nil {
				holderDone <- err
				return
			}
			lockedCh <- holderPID
			<-releaseLock
			holderDone <- tx.Rollback()
		}()

		var holderPID int
		select {
		case holderPID = <-lockedCh:
		case err := <-holderDone:
			t.Fatalf("lock holder exited early: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for connA to acquire row lock")
		}

		// Start connB's DecideApprovalTx(approve) BEFORE expires_at so connB's transaction-start now() < expires_at!
		type approveResult struct {
			res store.DecideApprovalResult
			err error
		}
		approveDone := make(chan approveResult, 1)
		go func() {
			res, err := stB.DecideApprovalTx(ctx, store.DecideApprovalParams{
				OrgID:                 f.orgID,
				InboxID:               f.inboxID,
				ApprovalID:            created.Approval.ID,
				Action:                store.ApprovalDecisionApprove,
				ActorID:               f.operatorID,
				ExpectedContentSHA256: &created.Approval.ContentSHA256,
			})
			approveDone <- approveResult{res: res, err: err}
		}()

		// Confirm connB is genuinely blocked waiting on holderPID in pg_locks!
		blocked := false
		blockDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(blockDeadline) {
			if err := adminDB.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_locks
					WHERE NOT granted
					  AND $1 = ANY(pg_blocking_pids(pid))
				)
			`, holderPID).Scan(&blocked); err != nil {
				close(releaseLock)
				t.Fatalf("poll pg_locks: %v", err)
			}
			if blocked {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !blocked {
			close(releaseLock)
			t.Fatal("connB did not block on connA's FOR UPDATE lock")
		}

		// Wait until PostgreSQL's clock_timestamp() is strictly past expires_at while connB is still waiting on lock!
		ttlDeadline := time.Now().Add(5 * time.Second)
		pastTTL := false
		for time.Now().Before(ttlDeadline) {
			if err := adminDB.QueryRowContext(ctx, `SELECT clock_timestamp() >= $1`, expiresAt).Scan(&pastTTL); err != nil {
				close(releaseLock)
				t.Fatalf("check clock_timestamp >= expires_at: %v", err)
			}
			if pastTTL {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !pastTTL {
			close(releaseLock)
			t.Fatal("timed out waiting for clock_timestamp() >= expires_at")
		}

		// Release connA's lock -> connB unblocks past TTL!
		close(releaseLock)
		if err := <-holderDone; err != nil {
			t.Fatalf("connA rollback: %v", err)
		}

		var got approveResult
		select {
		case got = <-approveDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for connB DecideApprovalTx to complete")
		}

		if !errors.Is(got.err, store.ErrApprovalExpired) {
			t.Fatalf("expected ErrApprovalExpired when lock wait crosses TTL, got res=%+v err=%v", got.res, got.err)
		}
		if got.res.Outcome != store.ApprovalStatusExpired || got.res.DispatchID != "" {
			t.Fatalf("expected Outcome=expired and empty DispatchID, got %+v", got.res)
		}

		// Verify DB committed status='expired' + expired event + 0 outbox + 0 outbound messages!
		persisted, err := f.st.GetApprovalForOperator(ctx, f.orgID, f.inboxID, created.Approval.ID)
		if err != nil {
			t.Fatalf("read persisted approval: %v", err)
		}
		if persisted.StoredStatus != store.ApprovalStatusExpired || !persisted.DecidedAt.Valid || persisted.DecidedAt.Time.Before(expiresAt) {
			t.Fatalf("persisted row not durably expired past TTL: stored=%q decided_at=%+v expires_at=%v",
				persisted.StoredStatus, persisted.DecidedAt, expiresAt)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM approval_events WHERE approval_id = $1 AND kind = 'expired'`, created.Approval.ID); n != 1 {
			t.Fatalf("expired events = %d, want 1", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM outbox_messages WHERE org_id = $1`, f.orgID); n != 0 {
			t.Fatalf("outbox rows = %d, want 0", n)
		}
		if n := countTableRows(t, ctx, adminDB, `SELECT count(*) FROM messages WHERE org_id = $1 AND direction = 'outbound'`, f.orgID); n != 0 {
			t.Fatalf("outbound messages = %d, want 0", n)
		}
		_ = fmt.Sprintf("verified post-lock clock_timestamp() expiry for %s", created.Approval.ID)
	})
}
