package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"neuralmail/internal/approval"
)

const (
	ApprovalStatusPending     = "pending"
	ApprovalStatusApproved    = "approved"
	ApprovalStatusRejected    = "rejected"
	ApprovalStatusCancelled   = "cancelled"
	ApprovalStatusExpired     = "expired"
	ApprovalStatusInvalidated = "invalidated"

	ApprovalAttemptStarted = "started"
	ApprovalAttemptSent    = "sent"
	ApprovalAttemptFailed  = "failed"
	ApprovalAttemptUnknown = "unknown"

	ApprovalDecisionApprove    = "approve"
	ApprovalDecisionReject     = "reject"
	ApprovalDecisionCancel     = "cancel"
	ApprovalDecisionInvalidate = "invalidate"

	ApprovalMaxPendingPerInbox    = 100
	ApprovalMaxPendingPerActor    = 20
	ApprovalMaxCreatedPerMinActor = 30

	ApprovalDefaultListLimit = 20
	ApprovalMaxListLimit     = 100

	ApprovalDefaultExpireBatchLimit = 100
	ApprovalMaxExpireBatchLimit     = 100

	ApprovalDefaultQuarantineDelay      = 120 * time.Second
	ApprovalRestoreQuarantineLeaseID    = "restore-quarantine"
	ApprovalRestoreQuarantineReasonCode = "backup_restore_quarantine"
	ApprovalDeliveryUnknownError        = "approval_delivery_unknown"
)

var (
	ErrApprovalNotFound              = errors.New("approval not found")
	ErrApprovalIdempotencyConflict   = errors.New("approval idempotency conflict")
	ErrApprovalLimitExceeded         = errors.New("approval limit exceeded")
	ErrApprovalContentMismatch       = errors.New("approval content sha256 mismatch")
	ErrApprovalAlreadyResolved       = errors.New("approval already resolved")
	ErrApprovalExpired               = errors.New("approval expired")
	ErrApprovalSelfDecisionForbidden = errors.New("approval self decision forbidden")
	ErrApprovalInvalidState          = errors.New("approval invalid state")
	ErrReconcileBlockedActiveWorker  = errors.New("approval reconcile blocked by active worker")
	ErrReconcileConflict             = errors.New("approval reconcile conflict")
	ErrWorkerFenceRevoked            = errors.New("approval worker lease or generation fence revoked")

	errApprovalConditionalUpdateMissed = errors.New("approval conditional update matched zero rows")
	approvalReasonCodeRE               = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

// Unexported test hooks synchronized with RWMutex for deterministic concurrency
// and commit-atomicity fault injection tests. Production code leaves these nil.
var (
	approvalTestHooksMu          sync.RWMutex
	approvalCommitFaultHook      func(stage string) error
	approvalCreateBeforeLockHook func(ctx context.Context)
	approvalDecideBeforeLockHook func(ctx context.Context, action string)
)

func runApprovalCommitFaultHook(stage string) error {
	approvalTestHooksMu.RLock()
	hook := approvalCommitFaultHook
	approvalTestHooksMu.RUnlock()
	if hook == nil {
		return nil
	}
	return hook(stage)
}

func runApprovalCreateBeforeLockHook(ctx context.Context) {
	approvalTestHooksMu.RLock()
	hook := approvalCreateBeforeLockHook
	approvalTestHooksMu.RUnlock()
	if hook != nil {
		hook(ctx)
	}
}

func runApprovalDecideBeforeLockHook(ctx context.Context, action string) {
	approvalTestHooksMu.RLock()
	hook := approvalDecideBeforeLockHook
	approvalTestHooksMu.RUnlock()
	if hook != nil {
		hook(ctx, action)
	}
}

// ApprovalRecord is the full projected view of an outbound approval row,
// including live expiry projection (clock_timestamp() >= expires_at) and
// effective delivery status COALESCE(reconciled, attempt, outbox).
type ApprovalRecord struct {
	ID                   string
	OrgID                string
	InboxID              string
	ToolName             string
	ThreadID             string
	RequestedBy          string
	KeyDigest            [32]byte
	RequestSHA256        [32]byte
	ContentSHA256        [32]byte
	PolicySHA256         [32]byte
	CreatedAt            time.Time
	ExpiresAt            time.Time
	Status               string
	StoredStatus         string
	DecidedAt            sql.NullTime
	DecidedBy            sql.NullString
	DispatchID           sql.NullString
	DeliveryStatus       string
	OutboxStatus         sql.NullString
	AttemptOutcome       sql.NullString
	AttemptStartedAt     sql.NullTime
	AttemptLeaseID       sql.NullString
	ReconciledOutcome    sql.NullString
	ReconciledEvidenceID sql.NullString
	CanonicalPayload     []byte
}

// ApprovalEventRecord represents one row from approval_events.
type ApprovalEventRecord struct {
	EventID           string
	OrgID             string
	InboxID           string
	ApprovalID        string
	ActorID           string
	Kind              string
	PolicyID          sql.NullString
	PolicyVersion     sql.NullInt32
	DecisionPolicyVer sql.NullInt32
	ReasonCode        sql.NullString
	Resolution        sql.NullString
	EvidenceID        sql.NullString
	OccurredAt        time.Time
}

// CreateApprovalSnapshot holds the canonical payload and digests built under
// canonical transaction locks by CreateApprovalRequestParams.BuildEnvelope.
type CreateApprovalSnapshot struct {
	ContentSHA256  [32]byte
	PolicySHA256   [32]byte
	PolicyID       string
	PolicyVersion  int
	CanonicalBytes []byte
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// CreateApprovalRequestParams defines inputs for CreateApprovalRequestTx.
type CreateApprovalRequestParams struct {
	ApprovalID     string
	OrgID          string
	InboxID        string
	ToolName       string
	ThreadID       string
	RequestedBy    string
	KeyDigest      [32]byte
	RequestSHA256  [32]byte
	ContentSHA256  [32]byte
	PolicySHA256   [32]byte
	PolicyID       string
	PolicyVersion  int
	CanonicalBytes []byte
	CreatedAt      time.Time
	ExpiresAt      time.Time
	TTL            time.Duration
	BuildEnvelope  func(ctx context.Context, scoped *Store, approvalID string, createdAt, expiresAt time.Time) (CreateApprovalSnapshot, error)
}

// CreateApprovalRequestResult is returned by CreateApprovalRequestTx.
type CreateApprovalRequestResult struct {
	Approval ApprovalRecord
	Replayed bool
}

// ListApprovalsParams configures keyset-paginated approval listing.
type ListApprovalsParams struct {
	OrgID   string
	InboxID string
	ActorID string
	Status  string
	Limit   int
	Cursor  string
}

// ListApprovalsPage holds one keyset-paginated slice of approvals.
type ListApprovalsPage struct {
	Items      []ApprovalRecord
	NextCursor string
}

// ApproveDispatchPlan describes the outbox and message rows (or invalidation
// reason) computed under lock during DecideApprovalTx(approve).
type ApproveDispatchPlan struct {
	InvalidateReason string
	Outbox           OutboxMessage
	OutboundMessage  Message
}

// DecideApprovalParams defines inputs for DecideApprovalTx.
type DecideApprovalParams struct {
	OrgID                 string
	InboxID               string
	ApprovalID            string
	Action                string
	ActorID               string
	ExpectedContentSHA256 *[32]byte
	PolicyID              string
	PolicyVersion         int
	DecisionPolicyVer     int
	ReasonCode            string
	PrepareApprove        func(ctx context.Context, scoped *Store, rec ApprovalRecord, env approval.CanonicalEnvelopeV1, dispatchID string) (ApproveDispatchPlan, error)
}

// DecideApprovalResult describes the committed or idempotently replayed outcome
// of DecideApprovalTx.
type DecideApprovalResult struct {
	Approval        ApprovalRecord
	Outcome         string
	AlreadyResolved bool
	DispatchID      string
	MessageID       string
}

// ApprovalWorkerLease represents one row in approval_worker_leases.
type ApprovalWorkerLease struct {
	LeaseID          string
	WorkerGeneration int64
	StartedAt        time.Time
	HeartbeatAt      time.Time
	RevokedAt        sql.NullTime
	StoppedAt        sql.NullTime
}

// StartApprovalAttemptParams defines inputs for StartApprovalAttemptTx.
type StartApprovalAttemptParams struct {
	OrgID             string
	InboxID           string
	ApprovalID        string
	DispatchID        string
	LeaseID           string
	WorkerGeneration  int64
	ActorID           string
	ClaimLockedBy     string
	BeforeStartCommit func(ctx context.Context, scoped *Store, rec ApprovalRecord, outbox OutboxMessage) error
}

// StartApprovalAttemptResult is returned by StartApprovalAttemptTx.
type StartApprovalAttemptResult struct {
	DispatchID       string
	ApprovalID       string
	LeaseID          string
	WorkerGeneration int64
	StartedAt        time.Time
}

// FinishApprovalAttemptParams defines inputs for FinishApprovalAttemptTx.
type FinishApprovalAttemptParams struct {
	OrgID             string
	InboxID           string
	ApprovalID        string
	DispatchID        string
	LeaseID           string
	Outcome           string // sent | failed | unknown
	ActorID           string
	ProviderMessageID string
	ReasonCode        string
	LastError         string
}

// QuarantinePendingDispatchesResult summarizes rows quarantined by
// QuarantinePendingDispatchesTx.
type QuarantinePendingDispatchesResult struct {
	QuarantinedUnstarted int
	QuarantinedStarted   int
}

// ReconcileApprovalAttemptParams defines inputs for ReconcileApprovalAttemptTx.
type ReconcileApprovalAttemptParams struct {
	OrgID                  string
	InboxID                string
	ApprovalID             string
	DispatchID             string
	ActorID                string
	Resolution             string // sent | failed
	EvidenceID             string
	ReasonCode             string
	AttemptQuarantineDelay time.Duration
}

// ReconcileApprovalAttemptResult is returned by ReconcileApprovalAttemptTx.
type ReconcileApprovalAttemptResult struct {
	Approval          ApprovalRecord
	Resolution        string
	EvidenceID        string
	AlreadyReconciled bool
}

type approvalListCursor struct {
	CreatedAt string `json:"created_at"`
	ID        string `json:"id"`
}

func encodeApprovalCursor(createdAt time.Time, id string) (string, error) {
	raw, err := json.Marshal(approvalListCursor{
		CreatedAt: approval.FormatCanonicalTimestamp(createdAt),
		ID:        id,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeApprovalCursor(encoded string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid approval cursor: %w", err)
	}
	var c approvalListCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return time.Time{}, "", fmt.Errorf("invalid approval cursor payload: %w", err)
	}
	ts, err := approval.ParseCanonicalTimestamp(c.CreatedAt)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid approval cursor timestamp: %w", err)
	}
	canonID, err := parseCanonicalUUID(c.ID)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid approval cursor id: %w", err)
	}
	return ts, canonID, nil
}

func validateReasonCode(code string) error {
	if code == "" {
		return nil
	}
	if !approvalReasonCodeRE.MatchString(code) {
		return fmt.Errorf("invalid reason_code %q: must match ^[a-z0-9_]{1,64}$", code)
	}
	return nil
}

func decodeDigest32(raw []byte) ([32]byte, error) {
	var out [32]byte
	if len(raw) != 32 {
		return out, fmt.Errorf("expected 32-byte digest, got %d", len(raw))
	}
	copy(out[:], raw)
	return out, nil
}

const approvalSelectColumns = `
	oa.id::text,
	oa.org_id::text,
	oa.inbox_id::text,
	oa.tool_name,
	oa.thread_id::text,
	oa.requested_by::text,
	oa.key_digest,
	oa.request_sha256,
	oa.content_sha256,
	oa.policy_sha256,
	oa.created_at,
	oa.expires_at,
	CASE
		WHEN oa.status = 'pending' AND clock_timestamp() >= oa.expires_at THEN 'expired'
		ELSE oa.status
	END AS effective_status,
	oa.status AS stored_status,
	oa.decided_at,
	oa.decided_by::text,
	oa.dispatch_id::text,
	COALESCE(rec.resolution, att.outcome, ob.status, '') AS delivery_status,
	ob.status AS outbox_status,
	att.outcome AS attempt_outcome,
	att.started_at AS attempt_started_at,
	att.lease_id AS attempt_lease_id,
	rec.resolution AS reconciled_outcome,
	rec.evidence_id::text AS reconciled_evidence_id,
	ap.canonical_bytes
`

const approvalSelectJoins = `
	FROM outbound_approvals oa
	LEFT JOIN approval_payloads ap
		ON ap.org_id = oa.org_id AND ap.inbox_id = oa.inbox_id AND ap.approval_id = oa.id
	LEFT JOIN outbox_messages ob
		ON ob.org_id = oa.org_id AND ob.inbox_id = oa.inbox_id AND ob.id = oa.dispatch_id
	LEFT JOIN approval_attempts att
		ON att.org_id = oa.org_id AND att.inbox_id = oa.inbox_id AND att.approval_id = oa.id AND att.dispatch_id = oa.dispatch_id
	LEFT JOIN approval_events rec
		ON rec.org_id = oa.org_id AND rec.inbox_id = oa.inbox_id AND rec.approval_id = oa.id AND rec.kind = 'reconciled'
`

func scanApprovalRecord(scan func(dest ...any) error) (ApprovalRecord, error) {
	var (
		rec        ApprovalRecord
		keyRaw     []byte
		reqRaw     []byte
		contentRaw []byte
		policyRaw  []byte
		payloadRaw []byte
	)
	if err := scan(
		&rec.ID,
		&rec.OrgID,
		&rec.InboxID,
		&rec.ToolName,
		&rec.ThreadID,
		&rec.RequestedBy,
		&keyRaw,
		&reqRaw,
		&contentRaw,
		&policyRaw,
		&rec.CreatedAt,
		&rec.ExpiresAt,
		&rec.Status,
		&rec.StoredStatus,
		&rec.DecidedAt,
		&rec.DecidedBy,
		&rec.DispatchID,
		&rec.DeliveryStatus,
		&rec.OutboxStatus,
		&rec.AttemptOutcome,
		&rec.AttemptStartedAt,
		&rec.AttemptLeaseID,
		&rec.ReconciledOutcome,
		&rec.ReconciledEvidenceID,
		&payloadRaw,
	); err != nil {
		return ApprovalRecord{}, err
	}
	var err error
	if rec.KeyDigest, err = decodeDigest32(keyRaw); err != nil {
		return ApprovalRecord{}, fmt.Errorf("key_digest: %w", err)
	}
	if rec.RequestSHA256, err = decodeDigest32(reqRaw); err != nil {
		return ApprovalRecord{}, fmt.Errorf("request_sha256: %w", err)
	}
	if rec.ContentSHA256, err = decodeDigest32(contentRaw); err != nil {
		return ApprovalRecord{}, fmt.Errorf("content_sha256: %w", err)
	}
	if rec.PolicySHA256, err = decodeDigest32(policyRaw); err != nil {
		return ApprovalRecord{}, fmt.Errorf("policy_sha256: %w", err)
	}
	if len(payloadRaw) > 0 {
		rec.CanonicalPayload = append([]byte(nil), payloadRaw...)
	}
	return rec, nil
}

func (s *Store) getApprovalByIDTx(ctx context.Context, orgID, inboxID, approvalID string) (ApprovalRecord, error) {
	row := s.q.QueryRowContext(ctx, `SELECT `+approvalSelectColumns+approvalSelectJoins+`
		WHERE oa.org_id = $1 AND oa.inbox_id = $2 AND oa.id = $3
	`, orgID, inboxID, approvalID)
	rec, err := scanApprovalRecord(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalRecord{}, ErrApprovalNotFound
	}
	return rec, err
}

func (s *Store) getApprovalByKeyDigestTx(ctx context.Context, orgID, inboxID, requestedBy, toolName string, keyDigest [32]byte) (ApprovalRecord, bool, error) {
	row := s.q.QueryRowContext(ctx, `SELECT `+approvalSelectColumns+approvalSelectJoins+`
		WHERE oa.org_id = $1
		  AND oa.inbox_id = $2
		  AND oa.requested_by = $3
		  AND oa.tool_name = $4
		  AND oa.key_digest = $5
	`, orgID, inboxID, requestedBy, toolName, keyDigest[:])
	rec, err := scanApprovalRecord(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalRecord{}, false, nil
	}
	if err != nil {
		return ApprovalRecord{}, false, err
	}
	return rec, true, nil
}

type approvalEventInsert struct {
	OrgID             string
	InboxID           string
	ApprovalID        string
	ActorID           string
	Kind              string
	PolicyID          string
	PolicyVersion     int
	DecisionPolicyVer int
	ReasonCode        string
	Resolution        string
	EvidenceID        string
}

func insertApprovalEvent(ctx context.Context, q queryer, evt approvalEventInsert) error {
	if err := validateReasonCode(evt.ReasonCode); err != nil {
		return err
	}
	eventID := uuid.NewString()
	_, err := q.ExecContext(ctx, `
		INSERT INTO approval_events (
			event_id, org_id, inbox_id, approval_id, actor_id, kind,
			policy_id, policy_version, decision_policy_ver, reason_code,
			resolution, evidence_id
		)
		VALUES (
			$1, $2, $3, $4, $5, $6,
			nullif($7, ''), nullif($8, 0), nullif($9, 0), nullif($10, ''),
			nullif($11, ''), nullif($12, '')::uuid
		)
	`, eventID, evt.OrgID, evt.InboxID, evt.ApprovalID, evt.ActorID, evt.Kind,
		evt.PolicyID, evt.PolicyVersion, evt.DecisionPolicyVer, evt.ReasonCode,
		evt.Resolution, evt.EvidenceID)
	return err
}

func insertApprovalAuditLog(ctx context.Context, q queryer, actor, inputsHash, outputsHash, replayID string) error {
	_, err := q.ExecContext(ctx, `
		INSERT INTO audit_log (tool_call_id, actor, inputs_hash, outputs_hash, replay_id)
		VALUES (NULL, $1, $2, $3, $4)
	`, actor, inputsHash, outputsHash, replayID)
	return err
}

func approvalDecisionAuditHash(outcome, approvalID, extra string) string {
	sum := sha256.Sum256([]byte(outcome + "\x00" + approvalID + "\x00" + extra))
	return hex.EncodeToString(sum[:])
}

// CreateApprovalRequestTx atomically creates (or idempotently replays) a
// pending outbound approval request in canonical PG16 lock order:
//  1. Idempotency fast-path lookup on (org_id, inbox_id, requested_by, tool_name, key_digest)
//  2. LockOrgPolicy -> inboxes FOR SHARE -> threads FOR SHARE
//  3. Post-lock idempotency re-check (exempt from quota limits!)
//  4. Quotas: 100 pending/inbox, 20 pending/actor, 30 created/min/actor
//  5. INSERT outbound_approvals ON CONFLICT DO NOTHING (+ READ COMMITTED fresh re-read)
//  6. INSERT approval_payloads + approval_events('requested')
func (s *Store) CreateApprovalRequestTx(ctx context.Context, params CreateApprovalRequestParams) (CreateApprovalRequestResult, error) {
	if _, err := parseCanonicalUUID(params.OrgID); err != nil {
		return CreateApprovalRequestResult{}, fmt.Errorf("create approval org_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.InboxID); err != nil {
		return CreateApprovalRequestResult{}, fmt.Errorf("create approval inbox_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ThreadID); err != nil {
		return CreateApprovalRequestResult{}, fmt.Errorf("create approval thread_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.RequestedBy); err != nil {
		return CreateApprovalRequestResult{}, fmt.Errorf("create approval requested_by: %w", err)
	}
	if params.ToolName == "" {
		params.ToolName = approval.ToolNameSendReply
	}
	if params.ToolName != approval.ToolNameSendReply {
		return CreateApprovalRequestResult{}, fmt.Errorf("%w: unsupported tool_name %q", ErrApprovalInvalidState, params.ToolName)
	}
	if params.ApprovalID != "" {
		if _, err := parseCanonicalUUID(params.ApprovalID); err != nil {
			return CreateApprovalRequestResult{}, fmt.Errorf("create approval id: %w", err)
		}
	}

	var result CreateApprovalRequestResult
	err := s.RunInApprovalScope(ctx, params.OrgID, params.InboxID, func(scoped *Store) error {
		// Step 1: Fast-path idempotency replay check BEFORE taking org lock or checking quotas.
		if existing, found, err := scoped.getApprovalByKeyDigestTx(
			ctx, params.OrgID, params.InboxID, params.RequestedBy, params.ToolName, params.KeyDigest,
		); err != nil {
			return err
		} else if found {
			if subtle.ConstantTimeCompare(existing.RequestSHA256[:], params.RequestSHA256[:]) != 1 {
				return ErrApprovalIdempotencyConflict
			}
			result = CreateApprovalRequestResult{Approval: existing, Replayed: true}
			return nil
		}

		runApprovalCreateBeforeLockHook(ctx)

		// Step 2: Canonical lock order: LockOrgPolicy -> inboxes FOR SHARE -> threads FOR SHARE.
		if err := scoped.LockOrgPolicy(ctx, params.OrgID); err != nil {
			return err
		}
		var (
			orgActive   bool
			inboxStatus string
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT o.deleted_at IS NULL, i.status
			FROM inboxes i
			JOIN orgs o ON o.id = i.org_id
			WHERE i.id = $1 AND i.org_id = $2
			FOR SHARE OF i
		`, params.InboxID, params.OrgID).Scan(&orgActive, &inboxStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		if !orgActive || inboxStatus != "active" {
			return fmt.Errorf("%w: org or inbox is not active", ErrApprovalInvalidState)
		}
		var threadExists int
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT 1
			FROM threads
			WHERE id = $1 AND inbox_id = $2 AND org_id = $3
			FOR SHARE
		`, params.ThreadID, params.InboxID, params.OrgID).Scan(&threadExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}

		// Step 3: Post-lock idempotency check under READ COMMITTED visibility
		// BEFORE enforcing quotas so idempotent replays always succeed even when queues are full.
		if existing, found, err := scoped.getApprovalByKeyDigestTx(
			ctx, params.OrgID, params.InboxID, params.RequestedBy, params.ToolName, params.KeyDigest,
		); err != nil {
			return err
		} else if found {
			if subtle.ConstantTimeCompare(existing.RequestSHA256[:], params.RequestSHA256[:]) != 1 {
				return ErrApprovalIdempotencyConflict
			}
			result = CreateApprovalRequestResult{Approval: existing, Replayed: true}
			return nil
		}

		// Step 4: Quota checks under LockOrgPolicy + inboxes FOR SHARE.
		var pendingInbox, pendingActor, createdLastMin int
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT
				count(*) FILTER (WHERE status = 'pending' AND expires_at > clock_timestamp()),
				count(*) FILTER (WHERE requested_by = $3 AND status = 'pending' AND expires_at > clock_timestamp()),
				count(*) FILTER (WHERE requested_by = $3 AND created_at > clock_timestamp() - interval '1 minute')
			FROM outbound_approvals
			WHERE org_id = $1 AND inbox_id = $2
		`, params.OrgID, params.InboxID, params.RequestedBy).Scan(&pendingInbox, &pendingActor, &createdLastMin); err != nil {
			return err
		}
		if pendingInbox >= ApprovalMaxPendingPerInbox ||
			pendingActor >= ApprovalMaxPendingPerActor ||
			createdLastMin >= ApprovalMaxCreatedPerMinActor {
			return ErrApprovalLimitExceeded
		}

		// Step 5: Validate or build canonical snapshot.
		approvalID := params.ApprovalID
		if approvalID == "" {
			approvalID = uuid.NewString()
		}
		createdAt := params.CreatedAt
		expiresAt := params.ExpiresAt
		contentSHA := params.ContentSHA256
		policySHA := params.PolicySHA256
		policyID := params.PolicyID
		policyVersion := params.PolicyVersion
		canonicalBytes := params.CanonicalBytes

		if params.BuildEnvelope != nil {
			if createdAt.IsZero() {
				if err := scoped.q.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&createdAt); err != nil {
					return err
				}
				createdAt = createdAt.UTC().Truncate(time.Microsecond)
			}
			if expiresAt.IsZero() {
				ttl := params.TTL
				if ttl == 0 {
					ttl = 24 * time.Hour
				}
				expiresAt = createdAt.Add(ttl).UTC().Truncate(time.Microsecond)
			}
			snap, err := params.BuildEnvelope(ctx, scoped, approvalID, createdAt, expiresAt)
			if err != nil {
				return err
			}
			contentSHA = snap.ContentSHA256
			policySHA = snap.PolicySHA256
			policyID = snap.PolicyID
			policyVersion = snap.PolicyVersion
			canonicalBytes = snap.CanonicalBytes
			if !snap.CreatedAt.IsZero() {
				createdAt = snap.CreatedAt
			}
			if !snap.ExpiresAt.IsZero() {
				expiresAt = snap.ExpiresAt
			}
		}

		env, err := approval.UnmarshalAndVerifyCanonical(canonicalBytes, contentSHA)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrApprovalInvalidState, err)
		}
		if env.OrgID != params.OrgID || env.InboxID != params.InboxID ||
			env.ThreadID != params.ThreadID || env.RequestedBy != params.RequestedBy ||
			env.ToolName != params.ToolName {
			return fmt.Errorf("%w: canonical envelope identity does not match request", ErrApprovalInvalidState)
		}
		if params.ApprovalID != "" && env.ApprovalID != params.ApprovalID {
			return fmt.Errorf("%w: canonical envelope approval_id does not match request", ErrApprovalInvalidState)
		}
		approvalID = env.ApprovalID
		if hex.EncodeToString(policySHA[:]) != env.PolicySHA256 {
			return fmt.Errorf("%w: policy_sha256 does not match canonical envelope", ErrApprovalInvalidState)
		}
		if createdAt.IsZero() {
			parsedCreated, err := approval.ParseCanonicalTimestamp(env.CreatedAt)
			if err != nil {
				return err
			}
			createdAt = parsedCreated
		}
		if expiresAt.IsZero() {
			parsedExpires, err := approval.ParseCanonicalTimestamp(env.ExpiresAt)
			if err != nil {
				return err
			}
			expiresAt = parsedExpires
		}
		if policyID == "" {
			policyID = env.PolicyID
		}
		if policyVersion == 0 {
			policyVersion = env.PolicyVersion
		}

		// Step 6: Insert outbound_approvals with ON CONFLICT DO NOTHING and fresh re-read fallback.
		var insertedID string
		err = scoped.q.QueryRowContext(ctx, `
			INSERT INTO outbound_approvals (
				id, org_id, inbox_id, tool_name, thread_id, requested_by,
				key_digest, request_sha256, content_sha256, policy_sha256,
				created_at, expires_at, status
			)
			VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10,
				$11, $12, 'pending'
			)
			ON CONFLICT (org_id, inbox_id, requested_by, tool_name, key_digest) DO NOTHING
			RETURNING id::text
		`, approvalID, params.OrgID, params.InboxID, params.ToolName, params.ThreadID, params.RequestedBy,
			params.KeyDigest[:], params.RequestSHA256[:], contentSHA[:], policySHA[:],
			createdAt, expiresAt).Scan(&insertedID)
		if errors.Is(err, sql.ErrNoRows) {
			existing, found, rereadErr := scoped.getApprovalByKeyDigestTx(
				ctx, params.OrgID, params.InboxID, params.RequestedBy, params.ToolName, params.KeyDigest,
			)
			if rereadErr != nil {
				return rereadErr
			}
			if !found {
				return ErrApprovalIdempotencyConflict
			}
			if subtle.ConstantTimeCompare(existing.RequestSHA256[:], params.RequestSHA256[:]) != 1 {
				return ErrApprovalIdempotencyConflict
			}
			result = CreateApprovalRequestResult{Approval: existing, Replayed: true}
			return nil
		}
		if err != nil {
			return err
		}

		if _, err := scoped.q.ExecContext(ctx, `
			INSERT INTO approval_payloads (org_id, inbox_id, approval_id, canonical_bytes)
			VALUES ($1, $2, $3, $4)
		`, params.OrgID, params.InboxID, insertedID, canonicalBytes); err != nil {
			return err
		}
		if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
			OrgID:         params.OrgID,
			InboxID:       params.InboxID,
			ApprovalID:    insertedID,
			ActorID:       params.RequestedBy,
			Kind:          "requested",
			PolicyID:      policyID,
			PolicyVersion: policyVersion,
		}); err != nil {
			return err
		}

		createdRec, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, insertedID)
		if err != nil {
			return err
		}
		result = CreateApprovalRequestResult{Approval: createdRec, Replayed: false}
		return nil
	})
	if err != nil {
		return CreateApprovalRequestResult{}, err
	}
	return result, nil
}

// GetApprovalForActor loads one approval strictly scoped to (orgID, inboxID, actorID).
func (s *Store) GetApprovalForActor(ctx context.Context, orgID, inboxID, actorID, approvalID string) (ApprovalRecord, error) {
	if _, err := parseCanonicalUUID(actorID); err != nil {
		return ApprovalRecord{}, ErrApprovalNotFound
	}
	if _, err := parseCanonicalUUID(approvalID); err != nil {
		return ApprovalRecord{}, ErrApprovalNotFound
	}
	var rec ApprovalRecord
	err := s.RunInApprovalScope(ctx, orgID, inboxID, func(scoped *Store) error {
		row := scoped.q.QueryRowContext(ctx, `SELECT `+approvalSelectColumns+approvalSelectJoins+`
			WHERE oa.org_id = $1
			  AND oa.inbox_id = $2
			  AND oa.id = $3
			  AND oa.requested_by = $4
		`, orgID, inboxID, approvalID, actorID)
		var scanErr error
		rec, scanErr = scanApprovalRecord(row.Scan)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrApprovalNotFound
		}
		return scanErr
	})
	return rec, err
}

// GetApprovalForOperator loads one approval strictly scoped to (orgID, inboxID).
func (s *Store) GetApprovalForOperator(ctx context.Context, orgID, inboxID, approvalID string) (ApprovalRecord, error) {
	if _, err := parseCanonicalUUID(approvalID); err != nil {
		return ApprovalRecord{}, ErrApprovalNotFound
	}
	var rec ApprovalRecord
	err := s.RunInApprovalScope(ctx, orgID, inboxID, func(scoped *Store) error {
		var err error
		rec, err = scoped.getApprovalByIDTx(ctx, orgID, inboxID, approvalID)
		return err
	})
	return rec, err
}

// ListApprovalsForActor lists approvals created by actorID in (orgID, inboxID)
// using keyset pagination on (created_at DESC, id DESC).
func (s *Store) ListApprovalsForActor(ctx context.Context, params ListApprovalsParams) (ListApprovalsPage, error) {
	if _, err := parseCanonicalUUID(params.ActorID); err != nil {
		return ListApprovalsPage{}, fmt.Errorf("list actor approvals actor_id: %w", err)
	}
	return s.listApprovalsScoped(ctx, params, true)
}

// ListApprovalsForOperator lists approvals in (orgID, inboxID) using keyset
// pagination on (created_at DESC, id DESC).
func (s *Store) ListApprovalsForOperator(ctx context.Context, params ListApprovalsParams) (ListApprovalsPage, error) {
	if params.ActorID != "" {
		if _, err := parseCanonicalUUID(params.ActorID); err != nil {
			return ListApprovalsPage{}, fmt.Errorf("list operator approvals actor_id: %w", err)
		}
	}
	return s.listApprovalsScoped(ctx, params, false)
}

func (s *Store) listApprovalsScoped(ctx context.Context, params ListApprovalsParams, requireActor bool) (ListApprovalsPage, error) {
	limit := params.Limit
	if limit == 0 {
		limit = ApprovalDefaultListLimit
	}
	if limit < 1 || limit > ApprovalMaxListLimit {
		return ListApprovalsPage{}, fmt.Errorf("list approvals limit %d out of range [1,%d]", limit, ApprovalMaxListLimit)
	}

	var (
		hasCursor  bool
		cursorTime time.Time
		cursorID   string
	)
	if params.Cursor != "" {
		var err error
		cursorTime, cursorID, err = decodeApprovalCursor(params.Cursor)
		if err != nil {
			return ListApprovalsPage{}, err
		}
		hasCursor = true
	}

	if params.Status != "" {
		switch params.Status {
		case ApprovalStatusPending, ApprovalStatusApproved, ApprovalStatusRejected,
			ApprovalStatusCancelled, ApprovalStatusExpired, ApprovalStatusInvalidated:
		default:
			return ListApprovalsPage{}, fmt.Errorf("invalid approval status filter %q", params.Status)
		}
	}

	var page ListApprovalsPage
	err := s.RunInApprovalScope(ctx, params.OrgID, params.InboxID, func(scoped *Store) error {
		var where []string
		args := []any{params.OrgID, params.InboxID}
		where = append(where, "oa.org_id = $1", "oa.inbox_id = $2")

		if requireActor || params.ActorID != "" {
			args = append(args, params.ActorID)
			where = append(where, fmt.Sprintf("oa.requested_by = $%d", len(args)))
		}
		if params.Status != "" {
			switch params.Status {
			case ApprovalStatusPending:
				where = append(where, "oa.status = 'pending' AND clock_timestamp() < oa.expires_at")
			case ApprovalStatusExpired:
				where = append(where, "(oa.status = 'expired' OR (oa.status = 'pending' AND clock_timestamp() >= oa.expires_at))")
			default:
				args = append(args, params.Status)
				where = append(where, fmt.Sprintf("oa.status = $%d", len(args)))
			}
		}
		if hasCursor {
			args = append(args, cursorTime, cursorID)
			where = append(where, fmt.Sprintf("(oa.created_at, oa.id) < ($%d, $%d::uuid)", len(args)-1, len(args)))
		}

		args = append(args, limit+1)
		query := `SELECT ` + approvalSelectColumns + approvalSelectJoins +
			` WHERE ` + strings.Join(where, " AND ") +
			fmt.Sprintf(` ORDER BY oa.created_at DESC, oa.id DESC LIMIT $%d`, len(args))

		rows, err := scoped.q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		items := make([]ApprovalRecord, 0, limit+1)
		for rows.Next() {
			rec, err := scanApprovalRecord(rows.Scan)
			if err != nil {
				return err
			}
			items = append(items, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(items) > limit {
			items = items[:limit]
			nextCursor, err := encodeApprovalCursor(items[limit-1].CreatedAt, items[limit-1].ID)
			if err != nil {
				return err
			}
			page.NextCursor = nextCursor
		}
		page.Items = items
		return nil
	})
	if err != nil {
		return ListApprovalsPage{}, err
	}
	return page, nil
}

// ListApprovalEvents returns the append-only event timeline for an approval in
// chronological order within (orgID, inboxID).
func (s *Store) ListApprovalEvents(ctx context.Context, orgID, inboxID, approvalID string) ([]ApprovalEventRecord, error) {
	if _, err := parseCanonicalUUID(approvalID); err != nil {
		return nil, ErrApprovalNotFound
	}
	var events []ApprovalEventRecord
	err := s.RunInApprovalScope(ctx, orgID, inboxID, func(scoped *Store) error {
		rows, err := scoped.q.QueryContext(ctx, `
			SELECT event_id::text, org_id::text, inbox_id::text, approval_id::text, actor_id::text,
			       kind, policy_id, policy_version, decision_policy_ver, reason_code,
			       resolution, evidence_id::text, occurred_at
			FROM approval_events
			WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3
			ORDER BY occurred_at ASC, event_id ASC
		`, orgID, inboxID, approvalID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var evt ApprovalEventRecord
			if err := rows.Scan(
				&evt.EventID, &evt.OrgID, &evt.InboxID, &evt.ApprovalID, &evt.ActorID,
				&evt.Kind, &evt.PolicyID, &evt.PolicyVersion, &evt.DecisionPolicyVer,
				&evt.ReasonCode, &evt.Resolution, &evt.EvidenceID, &evt.OccurredAt,
			); err != nil {
				return err
			}
			events = append(events, evt)
		}
		return rows.Err()
	})
	return events, err
}

func defaultApproveDispatchPlan(rec ApprovalRecord, env approval.CanonicalEnvelopeV1, dispatchID string) ApproveDispatchPlan {
	return ApproveDispatchPlan{
		Outbox: OutboxMessage{
			ID:                 dispatchID,
			OrgID:              rec.OrgID,
			InboxID:            rec.InboxID,
			ApprovalID:         sql.NullString{String: rec.ID, Valid: true},
			Provider:           env.Provider,
			IdempotencyKey:     "approval:" + dispatchID,
			To:                 env.ToAddress,
			From:               env.FromAddress,
			Subject:            env.Subject,
			TextBody:           env.TextBody,
			HTMLBody:           "",
			InReplyToMessageID: env.InReplyTo,
			References:         strings.Join(env.References, " "),
		},
		OutboundMessage: Message{
			ID:                dispatchID,
			OrgID:             rec.OrgID,
			InboxID:           rec.InboxID,
			ThreadID:          env.ThreadID,
			Direction:         "outbound",
			Subject:           env.Subject,
			Text:              env.TextBody,
			HTML:              "",
			CreatedAt:         time.Now().UTC(),
			ProviderMessageID: dispatchID,
			From:              Participant{Name: env.FromName, Email: env.FromAddress},
			To:                []Participant{{Email: env.ToAddress}},
			CC:                []Participant{},
			InReplyTo:         env.InReplyTo,
			References:        append([]string(nil), env.References...),
		},
	}
}

// DecideApprovalTx executes approve, reject, cancel, or invalidate inside
// RunInApprovalScope using PG16 canonical lock ordering:
//
//	LockOrgPolicy -> inboxes FOR SHARE -> threads FOR SHARE -> outbound_approvals FOR UPDATE.
//
// Post-lock expiry checks always evaluate clock_timestamp() (never now()).
// When a pending row is past expires_at after locking, DecideApprovalTx commits
// status='expired' + approval_events('expired') + audit_log without rolling
// back and returns Outcome="expired" alongside ErrApprovalExpired.
func (s *Store) DecideApprovalTx(ctx context.Context, params DecideApprovalParams) (DecideApprovalResult, error) {
	if _, err := parseCanonicalUUID(params.OrgID); err != nil {
		return DecideApprovalResult{}, fmt.Errorf("decide approval org_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.InboxID); err != nil {
		return DecideApprovalResult{}, fmt.Errorf("decide approval inbox_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ApprovalID); err != nil {
		return DecideApprovalResult{}, ErrApprovalNotFound
	}
	if _, err := parseCanonicalUUID(params.ActorID); err != nil {
		return DecideApprovalResult{}, fmt.Errorf("decide approval actor_id: %w", err)
	}
	switch params.Action {
	case ApprovalDecisionApprove, ApprovalDecisionReject:
		if params.ExpectedContentSHA256 == nil {
			return DecideApprovalResult{}, fmt.Errorf("%w: expected content_sha256 required", ErrApprovalContentMismatch)
		}
	case ApprovalDecisionCancel, ApprovalDecisionInvalidate:
	default:
		return DecideApprovalResult{}, fmt.Errorf("%w: unsupported action %q", ErrApprovalInvalidState, params.Action)
	}
	if err := validateReasonCode(params.ReasonCode); err != nil {
		return DecideApprovalResult{}, err
	}

	res, postCommitErr, err := s.decideApprovalOnce(ctx, params)
	if errors.Is(err, errApprovalConditionalUpdateMissed) {
		// Conditional UPDATE affected 0 rows (e.g. TTL elapsed between lock and
		// UPDATE). Transaction rolled back cleanly; re-resolve state in a fresh tx.
		res, postCommitErr, err = s.decideApprovalOnce(ctx, params)
	}
	if err != nil {
		return DecideApprovalResult{}, err
	}
	return res, postCommitErr
}

func (s *Store) decideApprovalOnce(ctx context.Context, params DecideApprovalParams) (DecideApprovalResult, error, error) {
	var (
		res           DecideApprovalResult
		postCommitErr error
	)
	txErr := s.RunInApprovalScope(ctx, params.OrgID, params.InboxID, func(scoped *Store) error {
		runApprovalDecideBeforeLockHook(ctx, params.Action)

		// Plain unlocked read of immutable thread_id so canonical lock order
		// (LockOrgPolicy -> inboxes FOR SHARE -> threads FOR SHARE -> outbound_approvals FOR UPDATE)
		// is strictly preserved.
		var threadID string
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT thread_id::text
			FROM outbound_approvals
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3
		`, params.OrgID, params.InboxID, params.ApprovalID).Scan(&threadID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}

		// Step 1: LockOrgPolicy
		if err := scoped.LockOrgPolicy(ctx, params.OrgID); err != nil {
			return err
		}
		// Step 2: inboxes FOR SHARE
		var (
			orgActive   bool
			inboxStatus string
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT o.deleted_at IS NULL, i.status
			FROM inboxes i
			JOIN orgs o ON o.id = i.org_id
			WHERE i.id = $1 AND i.org_id = $2
			FOR SHARE OF i
		`, params.InboxID, params.OrgID).Scan(&orgActive, &inboxStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		// Step 3: threads FOR SHARE
		var threadExists bool
		var threadProbe int
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT 1
			FROM threads
			WHERE id = $1 AND inbox_id = $2 AND org_id = $3
			FOR SHARE
		`, threadID, params.InboxID, params.OrgID).Scan(&threadProbe); err == nil {
			threadExists = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// Step 4: outbound_approvals FOR UPDATE.
		var (
			requestedBy  string
			storedStatus string
			contentRaw   []byte
			expiresAt    time.Time
			dispatchID   sql.NullString
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT requested_by::text, status, content_sha256, expires_at, dispatch_id::text
			FROM outbound_approvals
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			FOR UPDATE
		`, params.OrgID, params.InboxID, params.ApprovalID).Scan(
			&requestedBy, &storedStatus, &contentRaw, &expiresAt, &dispatchID,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		// Evaluate clock_timestamp() strictly AFTER acquiring the FOR UPDATE row lock
		// in a separate statement so PostgreSQL's scan/LockRows ordering can never
		// evaluate the clock before the lock wait finishes.
		var expiredNow bool
		if err := scoped.q.QueryRowContext(ctx, `SELECT clock_timestamp() >= $1::timestamptz`, expiresAt).Scan(&expiredNow); err != nil {
			return err
		}
		storedContentSHA, err := decodeDigest32(contentRaw)
		if err != nil {
			return err
		}

		// Role & actor checks BEFORE exposing or replaying state.
		switch params.Action {
		case ApprovalDecisionApprove, ApprovalDecisionReject:
			if subtle.ConstantTimeCompare(params.ExpectedContentSHA256[:], storedContentSHA[:]) != 1 {
				return ErrApprovalContentMismatch
			}
			if requestedBy == params.ActorID {
				return ErrApprovalSelfDecisionForbidden
			}
		case ApprovalDecisionCancel:
			if requestedBy != params.ActorID {
				return ErrApprovalNotFound
			}
		}

		// Handle already-terminal states.
		if storedStatus != ApprovalStatusPending {
			rec, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
			if err != nil {
				return err
			}
			res = DecideApprovalResult{
				Approval:   rec,
				Outcome:    storedStatus,
				DispatchID: rec.DispatchID.String,
				MessageID:  rec.DispatchID.String,
			}
			switch {
			case params.Action == ApprovalDecisionApprove && storedStatus == ApprovalStatusApproved:
				res.AlreadyResolved = true
				return nil
			case params.Action == ApprovalDecisionReject && storedStatus == ApprovalStatusRejected:
				res.AlreadyResolved = true
				return nil
			case params.Action == ApprovalDecisionCancel && storedStatus == ApprovalStatusCancelled:
				res.AlreadyResolved = true
				return nil
			case params.Action == ApprovalDecisionInvalidate && storedStatus == ApprovalStatusInvalidated:
				res.AlreadyResolved = true
				return nil
			case storedStatus == ApprovalStatusExpired:
				postCommitErr = ErrApprovalExpired
				return nil
			default:
				postCommitErr = ErrApprovalAlreadyResolved
				return nil
			}
		}

		// Pending row past expires_at under clock_timestamp() AFTER acquiring FOR UPDATE lock:
		// commit expired + approval_events('expired') + audit_log without rolling back!
		if expiredNow {
			if err := scoped.commitTerminalDecisionTx(ctx, params, storedContentSHA, ApprovalStatusExpired, "ttl_expired"); err != nil {
				return err
			}
			rec, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
			if err != nil {
				return err
			}
			res = DecideApprovalResult{
				Approval: rec,
				Outcome:  ApprovalStatusExpired,
			}
			postCommitErr = ErrApprovalExpired
			return nil
		}

		// Non-approve terminal transitions: reject, cancel, invalidate.
		if params.Action != ApprovalDecisionApprove {
			var targetStatus string
			switch params.Action {
			case ApprovalDecisionReject:
				targetStatus = ApprovalStatusRejected
			case ApprovalDecisionCancel:
				targetStatus = ApprovalStatusCancelled
			case ApprovalDecisionInvalidate:
				targetStatus = ApprovalStatusInvalidated
			}
			if err := scoped.commitTerminalDecisionTx(ctx, params, storedContentSHA, targetStatus, params.ReasonCode); err != nil {
				return err
			}
			rec, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
			if err != nil {
				return err
			}
			res = DecideApprovalResult{
				Approval: rec,
				Outcome:  targetStatus,
			}
			return nil
		}

		// Approve path: verify canonical payload integrity and active org/inbox/thread.
		recBefore, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
		if err != nil {
			return err
		}
		if len(recBefore.CanonicalPayload) == 0 {
			return fmt.Errorf("%w: approval payload missing", ErrApprovalInvalidState)
		}
		env, err := approval.UnmarshalAndVerifyCanonical(recBefore.CanonicalPayload, storedContentSHA)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrApprovalContentMismatch, err)
		}
		if env.ApprovalID != params.ApprovalID || env.OrgID != params.OrgID ||
			env.InboxID != params.InboxID || env.ThreadID != threadID ||
			env.RequestedBy != requestedBy {
			return fmt.Errorf("%w: canonical envelope mismatch", ErrApprovalContentMismatch)
		}

		if !orgActive || inboxStatus != "active" || !threadExists {
			if err := scoped.commitTerminalDecisionTx(ctx, params, storedContentSHA, ApprovalStatusInvalidated, "scope_inactive"); err != nil {
				return err
			}
			recAfter, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
			if err != nil {
				return err
			}
			res = DecideApprovalResult{
				Approval: recAfter,
				Outcome:  ApprovalStatusInvalidated,
			}
			postCommitErr = ErrApprovalInvalidState
			return nil
		}

		newDispatchID := uuid.NewString()
		var plan ApproveDispatchPlan
		if params.PrepareApprove != nil {
			plan, err = params.PrepareApprove(ctx, scoped, recBefore, env, newDispatchID)
			if err != nil {
				return err
			}
		} else {
			plan = defaultApproveDispatchPlan(recBefore, env, newDispatchID)
		}

		if plan.InvalidateReason != "" {
			if err := scoped.commitTerminalDecisionTx(ctx, params, storedContentSHA, ApprovalStatusInvalidated, plan.InvalidateReason); err != nil {
				return err
			}
			recAfter, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
			if err != nil {
				return err
			}
			res = DecideApprovalResult{
				Approval: recAfter,
				Outcome:  ApprovalStatusInvalidated,
			}
			postCommitErr = ErrApprovalInvalidState
			return nil
		}

		// Enforce strict approved dispatch identity before writing.
		if plan.Outbox.ID == "" {
			plan.Outbox.ID = newDispatchID
		}
		newDispatchID = plan.Outbox.ID
		plan.Outbox.OrgID = params.OrgID
		plan.Outbox.InboxID = params.InboxID
		plan.Outbox.ApprovalID = sql.NullString{String: params.ApprovalID, Valid: true}
		plan.Outbox.IdempotencyKey = "approval:" + newDispatchID
		plan.Outbox.Provider = approval.ProviderSMTP
		plan.Outbox.HTMLBody = ""
		plan.Outbox.Attachments = nil

		if plan.OutboundMessage.ID == "" {
			plan.OutboundMessage.ID = newDispatchID
		}
		if plan.OutboundMessage.ProviderMessageID == "" {
			plan.OutboundMessage.ProviderMessageID = newDispatchID
		}
		plan.OutboundMessage.OrgID = params.OrgID
		plan.OutboundMessage.InboxID = params.InboxID
		plan.OutboundMessage.ThreadID = threadID
		plan.OutboundMessage.Direction = "outbound"
		plan.OutboundMessage.HTML = ""

		// Step A: Strict outbox insert (deferred FK approved_dispatch_fk validated at COMMIT).
		outboxID, err := scoped.EnqueueApprovedOutboxMessage(ctx, plan.Outbox)
		if err != nil {
			return err
		}
		if outboxID != newDispatchID {
			return ErrApprovalDispatchConflict
		}
		if err := runApprovalCommitFaultHook("after_outbox"); err != nil {
			return err
		}

		// Step B: Strict outbound message insert (no ON CONFLICT DO UPDATE).
		msgID, err := scoped.InsertApprovedOutboundMessage(ctx, plan.OutboundMessage)
		if err != nil {
			return err
		}
		if msgID != newDispatchID {
			return ErrApprovalDispatchConflict
		}
		if err := runApprovalCommitFaultHook("after_message"); err != nil {
			return err
		}

		// Step C: Conditional UPDATE outbound_approvals using materialized clock_timestamp().
		var decidedAt time.Time
		err = scoped.q.QueryRowContext(ctx, `
			WITH tick AS MATERIALIZED (SELECT clock_timestamp() AS t)
			UPDATE outbound_approvals
			SET status = 'approved',
			    decided_at = GREATEST(tick.t, created_at),
			    decided_by = $4,
			    dispatch_id = $5
			FROM tick
			WHERE org_id = $1
			  AND inbox_id = $2
			  AND id = $3
			  AND status = 'pending'
			  AND tick.t < expires_at
			RETURNING decided_at
		`, params.OrgID, params.InboxID, params.ApprovalID, params.ActorID, newDispatchID).Scan(&decidedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return errApprovalConditionalUpdateMissed
		}
		if err != nil {
			return err
		}
		if err := runApprovalCommitFaultHook("after_update"); err != nil {
			return err
		}

		// Step D: Append approval_events('approved').
		policyID := params.PolicyID
		if policyID == "" {
			policyID = env.PolicyID
		}
		policyVer := params.PolicyVersion
		if policyVer == 0 {
			policyVer = env.PolicyVersion
		}
		decPolicyVer := params.DecisionPolicyVer
		if decPolicyVer == 0 {
			decPolicyVer = policyVer
		}
		if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
			OrgID:             params.OrgID,
			InboxID:           params.InboxID,
			ApprovalID:        params.ApprovalID,
			ActorID:           params.ActorID,
			Kind:              ApprovalStatusApproved,
			PolicyID:          policyID,
			PolicyVersion:     policyVer,
			DecisionPolicyVer: decPolicyVer,
			ReasonCode:        params.ReasonCode,
		}); err != nil {
			return err
		}
		if err := runApprovalCommitFaultHook("after_event"); err != nil {
			return err
		}

		// Step E: Write audit_log projection atomically inside the decision transaction.
		if err := insertApprovalAuditLog(
			ctx,
			scoped.q,
			params.ActorID,
			hex.EncodeToString(storedContentSHA[:]),
			approvalDecisionAuditHash(ApprovalStatusApproved, params.ApprovalID, newDispatchID),
			"approval:"+params.ApprovalID+":approved",
		); err != nil {
			return err
		}
		if err := runApprovalCommitFaultHook("after_audit"); err != nil {
			return err
		}

		recAfter, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
		if err != nil {
			return err
		}
		res = DecideApprovalResult{
			Approval:   recAfter,
			Outcome:    ApprovalStatusApproved,
			DispatchID: newDispatchID,
			MessageID:  newDispatchID,
		}
		return nil
	})
	return res, postCommitErr, txErr
}

func (s *Store) commitTerminalDecisionTx(
	ctx context.Context,
	params DecideApprovalParams,
	contentSHA [32]byte,
	targetStatus string,
	reasonCode string,
) error {
	var decidedAt time.Time
	var err error
	if targetStatus == ApprovalStatusExpired {
		err = s.q.QueryRowContext(ctx, `
			WITH tick AS MATERIALIZED (SELECT clock_timestamp() AS t)
			UPDATE outbound_approvals
			SET status = 'expired',
			    decided_at = GREATEST(tick.t, expires_at),
			    decided_by = $4
			FROM tick
			WHERE org_id = $1
			  AND inbox_id = $2
			  AND id = $3
			  AND status = 'pending'
			  AND tick.t >= expires_at
			RETURNING decided_at
		`, params.OrgID, params.InboxID, params.ApprovalID, params.ActorID).Scan(&decidedAt)
	} else {
		err = s.q.QueryRowContext(ctx, `
			WITH tick AS MATERIALIZED (SELECT clock_timestamp() AS t)
			UPDATE outbound_approvals
			SET status = $4,
			    decided_at = GREATEST(tick.t, created_at),
			    decided_by = $5
			FROM tick
			WHERE org_id = $1
			  AND inbox_id = $2
			  AND id = $3
			  AND status = 'pending'
			  AND tick.t < expires_at
			RETURNING decided_at
		`, params.OrgID, params.InboxID, params.ApprovalID, targetStatus, params.ActorID).Scan(&decidedAt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errApprovalConditionalUpdateMissed
	}
	if err != nil {
		return err
	}
	if err := insertApprovalEvent(ctx, s.q, approvalEventInsert{
		OrgID:             params.OrgID,
		InboxID:           params.InboxID,
		ApprovalID:        params.ApprovalID,
		ActorID:           params.ActorID,
		Kind:              targetStatus,
		PolicyID:          params.PolicyID,
		PolicyVersion:     params.PolicyVersion,
		DecisionPolicyVer: params.DecisionPolicyVer,
		ReasonCode:        reasonCode,
	}); err != nil {
		return err
	}
	return insertApprovalAuditLog(
		ctx,
		s.q,
		params.ActorID,
		hex.EncodeToString(contentSHA[:]),
		approvalDecisionAuditHash(targetStatus, params.ApprovalID, reasonCode),
		"approval:"+params.ApprovalID+":"+targetStatus,
	)
}

// ExpirePendingApprovalsBatch expires up to limit (max 100) pending approvals
// whose expires_at <= clock_timestamp() in (orgID, inboxID) using FOR UPDATE
// SKIP LOCKED.
func (s *Store) ExpirePendingApprovalsBatch(ctx context.Context, orgID, inboxID, systemActorID string, limit int) (int, error) {
	if _, err := parseCanonicalUUID(systemActorID); err != nil {
		return 0, fmt.Errorf("expire approvals actor_id: %w", err)
	}
	if limit <= 0 {
		limit = ApprovalDefaultExpireBatchLimit
	}
	if limit > ApprovalMaxExpireBatchLimit {
		limit = ApprovalMaxExpireBatchLimit
	}

	expiredCount := 0
	err := s.RunInApprovalScope(ctx, orgID, inboxID, func(scoped *Store) error {
		rows, err := scoped.q.QueryContext(ctx, `
			WITH picked AS (
				SELECT id
				FROM outbound_approvals
				WHERE org_id = $1
				  AND inbox_id = $2
				  AND status = 'pending'
				  AND expires_at <= clock_timestamp()
				ORDER BY expires_at ASC, id ASC
				LIMIT $3
				FOR UPDATE SKIP LOCKED
			),
			tick AS MATERIALIZED (SELECT clock_timestamp() AS t)
			UPDATE outbound_approvals oa
			SET status = 'expired',
			    decided_at = GREATEST(tick.t, oa.expires_at),
			    decided_by = $4
			FROM picked, tick
			WHERE oa.id = picked.id
			  AND oa.status = 'pending'
			  AND tick.t >= oa.expires_at
			RETURNING oa.id::text, oa.content_sha256
		`, orgID, inboxID, limit, systemActorID)
		if err != nil {
			return err
		}
		type expiredRow struct {
			id         string
			contentSHA [32]byte
		}
		var expired []expiredRow
		for rows.Next() {
			var id string
			var shaRaw []byte
			if err := rows.Scan(&id, &shaRaw); err != nil {
				rows.Close()
				return err
			}
			sha32, err := decodeDigest32(shaRaw)
			if err != nil {
				rows.Close()
				return err
			}
			expired = append(expired, expiredRow{id: id, contentSHA: sha32})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, item := range expired {
			if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
				OrgID:      orgID,
				InboxID:    inboxID,
				ApprovalID: item.id,
				ActorID:    systemActorID,
				Kind:       ApprovalStatusExpired,
				ReasonCode: "ttl_expired",
			}); err != nil {
				return err
			}
			if err := insertApprovalAuditLog(
				ctx,
				scoped.q,
				systemActorID,
				hex.EncodeToString(item.contentSHA[:]),
				approvalDecisionAuditHash(ApprovalStatusExpired, item.id, "ttl_expired"),
				"approval:"+item.id+":expired",
			); err != nil {
				return err
			}
		}
		expiredCount = len(expired)
		return nil
	})
	return expiredCount, err
}

// CurrentDeploymentGeneration returns approval_runtime_fence.deployment_generation.
func (s *Store) CurrentDeploymentGeneration(ctx context.Context) (int64, error) {
	var gen int64
	err := s.RunInApprovalFenceScope(ctx, func(scoped *Store) error {
		return scoped.q.QueryRowContext(ctx, `
			SELECT deployment_generation
			FROM approval_runtime_fence
			WHERE singleton_id = true
		`).Scan(&gen)
	})
	return gen, err
}

// RegisterWorkerLease registers a live protected worker lease bound to the
// current approval_runtime_fence.deployment_generation.
func (s *Store) RegisterWorkerLease(ctx context.Context, leaseID string) (ApprovalWorkerLease, error) {
	if len(leaseID) < 1 || len(leaseID) > 256 {
		return ApprovalWorkerLease{}, errors.New("worker lease_id length must be between 1 and 256")
	}
	var lease ApprovalWorkerLease
	err := s.RunInApprovalFenceScope(ctx, func(scoped *Store) error {
		var gen int64
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT deployment_generation
			FROM approval_runtime_fence
			WHERE singleton_id = true
			FOR SHARE
		`).Scan(&gen); err != nil {
			return err
		}
		return scoped.q.QueryRowContext(ctx, `
			INSERT INTO approval_worker_leases (lease_id, worker_generation, started_at, heartbeat_at)
			VALUES ($1, $2, clock_timestamp(), clock_timestamp())
			RETURNING lease_id, worker_generation, started_at, heartbeat_at, revoked_at, stopped_at
		`, leaseID, gen).Scan(
			&lease.LeaseID, &lease.WorkerGeneration, &lease.StartedAt, &lease.HeartbeatAt,
			&lease.RevokedAt, &lease.StoppedAt,
		)
	})
	return lease, err
}

// HeartbeatWorkerLease refreshes heartbeat_at if and only if the lease is still
// active and matches the current deployment_generation.
func (s *Store) HeartbeatWorkerLease(ctx context.Context, leaseID string, workerGeneration int64) error {
	if leaseID == "" || workerGeneration <= 0 {
		return ErrWorkerFenceRevoked
	}
	return s.RunInApprovalFenceScope(ctx, func(scoped *Store) error {
		res, err := scoped.q.ExecContext(ctx, `
			UPDATE approval_worker_leases
			SET heartbeat_at = clock_timestamp()
			WHERE lease_id = $1
			  AND worker_generation = $2
			  AND revoked_at IS NULL
			  AND stopped_at IS NULL
			  AND EXISTS (
			    SELECT 1
			    FROM approval_runtime_fence
			    WHERE singleton_id = true
			      AND deployment_generation = $2
			  )
		`, leaseID, workerGeneration)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrWorkerFenceRevoked
		}
		return nil
	})
}

// StopWorkerLease marks a worker lease cleanly stopped.
func (s *Store) StopWorkerLease(ctx context.Context, leaseID string) error {
	if leaseID == "" {
		return errors.New("missing worker lease_id")
	}
	return s.RunInApprovalFenceScope(ctx, func(scoped *Store) error {
		_, err := scoped.q.ExecContext(ctx, `
			UPDATE approval_worker_leases
			SET stopped_at = COALESCE(stopped_at, clock_timestamp())
			WHERE lease_id = $1
		`, leaseID)
		return err
	})
}

// VerifyWorkerLeaseAndGeneration performs the lightweight pre-dial fence check
// asserting that the lease is neither revoked nor stopped and still matches
// approval_runtime_fence.deployment_generation.
func (s *Store) VerifyWorkerLeaseAndGeneration(ctx context.Context, leaseID string, workerGeneration int64) error {
	if leaseID == "" || workerGeneration <= 0 {
		return ErrWorkerFenceRevoked
	}
	return s.RunInApprovalFenceScope(ctx, func(scoped *Store) error {
		var ok bool
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM approval_worker_leases l
				JOIN approval_runtime_fence f ON f.singleton_id = true
				WHERE l.lease_id = $1
				  AND l.worker_generation = $2
				  AND l.revoked_at IS NULL
				  AND l.stopped_at IS NULL
				  AND f.deployment_generation = $2
			)
		`, leaseID, workerGeneration).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrWorkerFenceRevoked
		}
		return nil
	})
}

// RevokeWorkersAndAdvanceGenerationTx atomically increments
// approval_runtime_fence.deployment_generation and revokes every live worker
// lease so paused workers cannot pass VerifyWorkerLeaseAndGeneration before dial.
func (s *Store) RevokeWorkersAndAdvanceGenerationTx(ctx context.Context) (newGeneration int64, revokedCount int64, err error) {
	err = s.RunInApprovalFenceScope(ctx, func(scoped *Store) error {
		if err := scoped.q.QueryRowContext(ctx, `
			UPDATE approval_runtime_fence
			SET deployment_generation = deployment_generation + 1,
			    updated_at = clock_timestamp()
			WHERE singleton_id = true
			RETURNING deployment_generation
		`).Scan(&newGeneration); err != nil {
			return err
		}
		res, err := scoped.q.ExecContext(ctx, `
			UPDATE approval_worker_leases
			SET revoked_at = clock_timestamp()
			WHERE revoked_at IS NULL
			  AND stopped_at IS NULL
		`)
		if err != nil {
			return err
		}
		revokedCount, err = res.RowsAffected()
		return err
	})
	return newGeneration, revokedCount, err
}

// ClaimApprovedOutboxMessages claims due approval-backed outbox rows
// (approval_id IS NOT NULL) for a protected worker lease.
func (s *Store) ClaimApprovedOutboxMessages(ctx context.Context, limit int, leaseID string, now time.Time, staleLockAfter time.Duration) ([]OutboxMessage, error) {
	if err := s.requireNoOutboundFenceDrift(); err != nil {
		return nil, err
	}
	if leaseID == "" {
		return nil, errors.New("missing worker lease_id")
	}
	if limit <= 0 {
		limit = 10
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if staleLockAfter <= 0 {
		staleLockAfter = 5 * time.Minute
	}
	staleCutoff := now.Add(-staleLockAfter)

	rows, err := s.q.QueryContext(ctx, `
		WITH picked AS (
			SELECT outbox.id
			FROM outbox_messages outbox
			WHERE outbox.approval_id IS NOT NULL
			  AND (
				(outbox.status = 'queued' AND outbox.next_attempt_at <= $1)
				OR
				(outbox.status = 'sending' AND outbox.locked_at <= $4)
			  )
			  AND NOT EXISTS (
				SELECT 1
				FROM outbox_delivery_holds hold
				WHERE hold.org_id = outbox.org_id
				  AND hold.idempotency_key = outbox.idempotency_key
				  AND hold.released_at IS NULL
				  AND hold.expires_at > $1
			  )
			ORDER BY outbox.next_attempt_at ASC, outbox.id ASC
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_messages o
		SET status = 'sending',
		    locked_at = $1,
		    locked_by = $3,
		    attempt_count = o.attempt_count + 1,
		    last_attempt_at = $1
		FROM picked
		WHERE o.id = picked.id
		RETURNING o.id::text, o.org_id::text, o.inbox_id::text, o.approval_id::text,
		          o.provider, o.provider_message_id, o.idempotency_key,
		          o."to", o."from", o.subject, coalesce(o.text_body, ''), coalesce(o.html_body, ''),
		          o.status, o.attempt_count, o.next_attempt_at, o.last_attempt_at, o.last_error,
		          o.locked_at, o.locked_by,
		          coalesce(o.in_reply_to_message_id, ''), coalesce(o."references", '')
	`, now, limit, leaseID, staleCutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []OutboxMessage
	for rows.Next() {
		var msg OutboxMessage
		if err := rows.Scan(
			&msg.ID,
			&msg.OrgID,
			&msg.InboxID,
			&msg.ApprovalID,
			&msg.Provider,
			&msg.ProviderMessageID,
			&msg.IdempotencyKey,
			&msg.To,
			&msg.From,
			&msg.Subject,
			&msg.TextBody,
			&msg.HTMLBody,
			&msg.Status,
			&msg.AttemptCount,
			&msg.NextAttemptAt,
			&msg.LastAttemptAt,
			&msg.LastError,
			&msg.LockedAt,
			&msg.LockedBy,
			&msg.InReplyToMessageID,
			&msg.References,
		); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

// StartApprovalAttemptTx records the durable single-attempt start barrier in
// approval_attempts(outcome='started', lease_id, worker_generation) strictly
// before any SMTP network I/O. Uses FOR SHARE on inboxes and outbound_approvals
// (compatible with SELECT-only nerve_worker role in PG16) and FOR UPDATE on
// outbox_messages.
func (s *Store) StartApprovalAttemptTx(ctx context.Context, params StartApprovalAttemptParams) (StartApprovalAttemptResult, error) {
	if _, err := parseCanonicalUUID(params.OrgID); err != nil {
		return StartApprovalAttemptResult{}, fmt.Errorf("start attempt org_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.InboxID); err != nil {
		return StartApprovalAttemptResult{}, fmt.Errorf("start attempt inbox_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ApprovalID); err != nil {
		return StartApprovalAttemptResult{}, fmt.Errorf("start attempt approval_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.DispatchID); err != nil {
		return StartApprovalAttemptResult{}, fmt.Errorf("start attempt dispatch_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ActorID); err != nil {
		return StartApprovalAttemptResult{}, fmt.Errorf("start attempt actor_id: %w", err)
	}
	if len(params.LeaseID) < 1 || len(params.LeaseID) > 256 || params.WorkerGeneration <= 0 {
		return StartApprovalAttemptResult{}, ErrWorkerFenceRevoked
	}

	var res StartApprovalAttemptResult
	err := s.RunInApprovalScope(ctx, params.OrgID, params.InboxID, func(scoped *Store) error {
		// Verify active lease and current deployment_generation under FOR SHARE.
		var fenceGen int64
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT f.deployment_generation
			FROM approval_runtime_fence f
			JOIN approval_worker_leases l ON l.lease_id = $1
			WHERE f.singleton_id = true
			  AND f.deployment_generation = $2
			  AND l.worker_generation = $2
			  AND l.revoked_at IS NULL
			  AND l.stopped_at IS NULL
			FOR SHARE OF f, l
		`, params.LeaseID, params.WorkerGeneration).Scan(&fenceGen); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrWorkerFenceRevoked
			}
			return err
		}

		// Step 2: inboxes FOR SHARE (active org & inbox check).
		var (
			orgActive   bool
			inboxStatus string
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT o.deleted_at IS NULL, i.status
			FROM inboxes i
			JOIN orgs o ON o.id = i.org_id
			WHERE i.id = $1 AND i.org_id = $2
			FOR SHARE OF i
		`, params.InboxID, params.OrgID).Scan(&orgActive, &inboxStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		if !orgActive || inboxStatus != "active" {
			return fmt.Errorf("%w: org or inbox inactive", ErrApprovalInvalidState)
		}

		// Step 4: outbound_approvals FOR SHARE (PG16 SELECT-only compatible for nerve_worker).
		var (
			approvalStatus string
			approvalDispID sql.NullString
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT status, dispatch_id::text
			FROM outbound_approvals
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			FOR SHARE
		`, params.OrgID, params.InboxID, params.ApprovalID).Scan(&approvalStatus, &approvalDispID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		if approvalStatus != ApprovalStatusApproved || !approvalDispID.Valid || approvalDispID.String != params.DispatchID {
			return fmt.Errorf("%w: approval is not approved for dispatch", ErrApprovalInvalidState)
		}

		// Step 5: outbox_messages FOR UPDATE.
		var outbox OutboxMessage
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT id::text, org_id::text, inbox_id::text, approval_id::text,
			       provider, idempotency_key, "to", "from", subject,
			       coalesce(text_body, ''), coalesce(html_body, ''),
			       status, locked_by, coalesce(in_reply_to_message_id, ''), coalesce("references", '')
			FROM outbox_messages
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3 AND approval_id = $4
			FOR UPDATE
		`, params.OrgID, params.InboxID, params.DispatchID, params.ApprovalID).Scan(
			&outbox.ID, &outbox.OrgID, &outbox.InboxID, &outbox.ApprovalID,
			&outbox.Provider, &outbox.IdempotencyKey, &outbox.To, &outbox.From, &outbox.Subject,
			&outbox.TextBody, &outbox.HTMLBody,
			&outbox.Status, &outbox.LockedBy, &outbox.InReplyToMessageID, &outbox.References,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		if outbox.Status != "queued" && outbox.Status != "sending" {
			return fmt.Errorf("%w: outbox status=%s", ErrApprovalInvalidState, outbox.Status)
		}
		if params.ClaimLockedBy != "" && (!outbox.LockedBy.Valid || outbox.LockedBy.String != params.ClaimLockedBy) {
			return ErrOutboxClaimLost
		}

		if params.BeforeStartCommit != nil {
			rec, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
			if err != nil {
				return err
			}
			if err := params.BeforeStartCommit(ctx, scoped, rec, outbox); err != nil {
				return err
			}
		}

		// Strict single-attempt INSERT (PK on dispatch_id guarantees at most 1 attempt ever).
		var startedAt time.Time
		if err := scoped.q.QueryRowContext(ctx, `
			INSERT INTO approval_attempts (
				org_id, inbox_id, approval_id, dispatch_id, lease_id, worker_generation, started_at, outcome
			)
			VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp(), 'started')
			RETURNING started_at
		`, params.OrgID, params.InboxID, params.ApprovalID, params.DispatchID,
			params.LeaseID, params.WorkerGeneration).Scan(&startedAt); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return ErrApprovalDispatchConflict
			}
			return err
		}

		if _, err := scoped.q.ExecContext(ctx, `
			UPDATE outbox_messages
			SET status = 'sending',
			    locked_at = clock_timestamp(),
			    locked_by = $4
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3 AND approval_id = $5
		`, params.OrgID, params.InboxID, params.DispatchID, params.LeaseID, params.ApprovalID); err != nil {
			return err
		}

		if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
			OrgID:      params.OrgID,
			InboxID:    params.InboxID,
			ApprovalID: params.ApprovalID,
			ActorID:    params.ActorID,
			Kind:       ApprovalAttemptStarted,
		}); err != nil {
			return err
		}

		res = StartApprovalAttemptResult{
			DispatchID:       params.DispatchID,
			ApprovalID:       params.ApprovalID,
			LeaseID:          params.LeaseID,
			WorkerGeneration: params.WorkerGeneration,
			StartedAt:        startedAt,
		}
		return nil
	})
	return res, err
}

// FinishApprovalAttemptTx transitions a started attempt owned by LeaseID to a
// terminal outcome (sent | failed | unknown). A paused worker waking after the
// stale sweeper marked the attempt unknown fails the CAS with
// ErrApprovalInvalidState and cannot overwrite unknown.
func (s *Store) FinishApprovalAttemptTx(ctx context.Context, params FinishApprovalAttemptParams) error {
	if _, err := parseCanonicalUUID(params.OrgID); err != nil {
		return fmt.Errorf("finish attempt org_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.InboxID); err != nil {
		return fmt.Errorf("finish attempt inbox_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ApprovalID); err != nil {
		return fmt.Errorf("finish attempt approval_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.DispatchID); err != nil {
		return fmt.Errorf("finish attempt dispatch_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ActorID); err != nil {
		return fmt.Errorf("finish attempt actor_id: %w", err)
	}
	if params.LeaseID == "" {
		return ErrApprovalInvalidState
	}
	switch params.Outcome {
	case ApprovalAttemptSent, ApprovalAttemptFailed, ApprovalAttemptUnknown:
	default:
		return fmt.Errorf("%w: unsupported finish outcome %q", ErrApprovalInvalidState, params.Outcome)
	}
	if err := validateReasonCode(params.ReasonCode); err != nil {
		return err
	}

	return s.RunInApprovalScope(ctx, params.OrgID, params.InboxID, func(scoped *Store) error {
		// Step 5: outbox_messages FOR UPDATE.
		var outboxExists int
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT 1
			FROM outbox_messages
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3 AND approval_id = $4
			FOR UPDATE
		`, params.OrgID, params.InboxID, params.DispatchID, params.ApprovalID).Scan(&outboxExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}

		// Step 6: approval_attempts FOR UPDATE + CAS on outcome='started' AND lease_id.
		var currentOutcome, currentLease string
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT outcome, lease_id
			FROM approval_attempts
			WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3 AND dispatch_id = $4
			FOR UPDATE
		`, params.OrgID, params.InboxID, params.ApprovalID, params.DispatchID).Scan(&currentOutcome, &currentLease); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		if currentOutcome != ApprovalAttemptStarted || currentLease != params.LeaseID {
			return fmt.Errorf("%w: attempt outcome=%s lease=%s", ErrApprovalInvalidState, currentOutcome, currentLease)
		}

		res, err := scoped.q.ExecContext(ctx, `
			UPDATE approval_attempts
			SET outcome = $5
			WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3 AND dispatch_id = $4
			  AND outcome = 'started'
			  AND lease_id = $6
		`, params.OrgID, params.InboxID, params.ApprovalID, params.DispatchID, params.Outcome, params.LeaseID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrApprovalInvalidState
		}

		switch params.Outcome {
		case ApprovalAttemptSent:
			if _, err := scoped.q.ExecContext(ctx, `
				UPDATE outbox_messages
				SET status = 'sent',
				    provider_message_id = nullif($4, ''),
				    last_error = NULL,
				    locked_at = NULL,
				    locked_by = NULL,
				    terminal_at = clock_timestamp()
				WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			`, params.OrgID, params.InboxID, params.DispatchID, params.ProviderMessageID); err != nil {
				return err
			}
		case ApprovalAttemptFailed:
			lastErr := params.LastError
			if lastErr == "" {
				lastErr = params.ReasonCode
			}
			if _, err := scoped.q.ExecContext(ctx, `
				UPDATE outbox_messages
				SET status = 'failed',
				    last_error = nullif($4, ''),
				    locked_at = NULL,
				    locked_by = NULL,
				    terminal_at = clock_timestamp()
				WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			`, params.OrgID, params.InboxID, params.DispatchID, lastErr); err != nil {
				return err
			}
		case ApprovalAttemptUnknown:
			if _, err := scoped.q.ExecContext(ctx, `
				UPDATE outbox_messages
				SET status = 'failed',
				    last_error = $4,
				    locked_at = NULL,
				    locked_by = NULL,
				    terminal_at = clock_timestamp()
				WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			`, params.OrgID, params.InboxID, params.DispatchID, ApprovalDeliveryUnknownError); err != nil {
				return err
			}
		}

		return insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
			OrgID:      params.OrgID,
			InboxID:    params.InboxID,
			ApprovalID: params.ApprovalID,
			ActorID:    params.ActorID,
			Kind:       params.Outcome,
			ReasonCode: params.ReasonCode,
		})
	})
}

// ExpireStaleStartedAttemptsBatch quarantines started attempts older than
// quarantineDelay into terminal outcome='unknown' +
// outbox_messages(status='failed', last_error='approval_delivery_unknown').
func (s *Store) ExpireStaleStartedAttemptsBatch(ctx context.Context, orgID, inboxID, systemActorID string, quarantineDelay time.Duration, limit int) (int, error) {
	if _, err := parseCanonicalUUID(systemActorID); err != nil {
		return 0, fmt.Errorf("expire stale attempts actor_id: %w", err)
	}
	if quarantineDelay <= 0 {
		quarantineDelay = ApprovalDefaultQuarantineDelay
	}
	if limit <= 0 {
		limit = ApprovalDefaultExpireBatchLimit
	}
	if limit > ApprovalMaxExpireBatchLimit {
		limit = ApprovalMaxExpireBatchLimit
	}

	quarantined := 0
	delaySeconds := quarantineDelay.Seconds()
	err := s.RunInApprovalScope(ctx, orgID, inboxID, func(scoped *Store) error {
		type candidate struct {
			approvalID string
			dispatchID string
		}
		rows, err := scoped.q.QueryContext(ctx, `
			SELECT approval_id::text, dispatch_id::text
			FROM approval_attempts
			WHERE org_id = $1
			  AND inbox_id = $2
			  AND outcome = 'started'
			  AND started_at <= clock_timestamp() - make_interval(secs => $3::double precision)
			ORDER BY started_at ASC, dispatch_id ASC
			LIMIT $4
		`, orgID, inboxID, delaySeconds, limit)
		if err != nil {
			return err
		}
		var candidates []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.approvalID, &c.dispatchID); err != nil {
				rows.Close()
				return err
			}
			candidates = append(candidates, c)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, c := range candidates {
			// Canonical lock order: step 5 outbox_messages FOR UPDATE, then step 6 approval_attempts FOR UPDATE.
			if _, err := scoped.q.ExecContext(ctx, `
				SELECT 1
				FROM outbox_messages
				WHERE org_id = $1 AND inbox_id = $2 AND id = $3
				FOR UPDATE
			`, orgID, inboxID, c.dispatchID); err != nil {
				return err
			}
			res, err := scoped.q.ExecContext(ctx, `
				UPDATE approval_attempts
				SET outcome = 'unknown'
				WHERE org_id = $1
				  AND inbox_id = $2
				  AND approval_id = $3
				  AND dispatch_id = $4
				  AND outcome = 'started'
				  AND started_at <= clock_timestamp() - make_interval(secs => $5::double precision)
			`, orgID, inboxID, c.approvalID, c.dispatchID, delaySeconds)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				continue
			}
			if _, err := scoped.q.ExecContext(ctx, `
				UPDATE outbox_messages
				SET status = 'failed',
				    last_error = $4,
				    locked_at = NULL,
				    locked_by = NULL,
				    terminal_at = clock_timestamp()
				WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			`, orgID, inboxID, c.dispatchID, ApprovalDeliveryUnknownError); err != nil {
				return err
			}
			if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
				OrgID:      orgID,
				InboxID:    inboxID,
				ApprovalID: c.approvalID,
				ActorID:    systemActorID,
				Kind:       ApprovalAttemptUnknown,
				ReasonCode: "attempt_quarantine_timeout",
			}); err != nil {
				return err
			}
			quarantined++
		}
		return nil
	})
	return quarantined, err
}

// QuarantinePendingDispatchesTx atomically quarantines all unstarted
// queued/sending approved outbox rows AND any lingering started attempts within
// (orgID, inboxID) into terminal outcome='unknown' with
// reason_code='backup_restore_quarantine' and
// outbox_messages(status='failed', last_error='approval_delivery_unknown').
// Idempotent on re-run.
func (s *Store) QuarantinePendingDispatchesTx(ctx context.Context, orgID, inboxID, actorID string) (QuarantinePendingDispatchesResult, error) {
	if _, err := parseCanonicalUUID(actorID); err != nil {
		return QuarantinePendingDispatchesResult{}, fmt.Errorf("quarantine dispatches actor_id: %w", err)
	}
	var out QuarantinePendingDispatchesResult
	err := s.RunInApprovalScope(ctx, orgID, inboxID, func(scoped *Store) error {
		var currentGen int64
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT deployment_generation
			FROM approval_runtime_fence
			WHERE singleton_id = true
			FOR SHARE
		`).Scan(&currentGen); err != nil {
			return err
		}

		type pendingDispatch struct {
			dispatchID string
			approvalID string
		}
		// Step 5: Lock all queued/sending approved outbox rows in deterministic id order.
		rows, err := scoped.q.QueryContext(ctx, `
			SELECT id::text, approval_id::text
			FROM outbox_messages
			WHERE org_id = $1
			  AND inbox_id = $2
			  AND approval_id IS NOT NULL
			  AND status IN ('queued', 'sending')
			ORDER BY id ASC
			FOR UPDATE
		`, orgID, inboxID)
		if err != nil {
			return err
		}
		seen := make(map[string]struct{})
		var dispatches []pendingDispatch
		for rows.Next() {
			var d pendingDispatch
			if err := rows.Scan(&d.dispatchID, &d.approvalID); err != nil {
				rows.Close()
				return err
			}
			seen[d.dispatchID] = struct{}{}
			dispatches = append(dispatches, d)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Also pick up any lingering started attempts whose outbox row might no longer be queued/sending.
		startedRows, err := scoped.q.QueryContext(ctx, `
			SELECT dispatch_id::text, approval_id::text
			FROM approval_attempts
			WHERE org_id = $1
			  AND inbox_id = $2
			  AND outcome = 'started'
			ORDER BY dispatch_id ASC
			FOR UPDATE
		`, orgID, inboxID)
		if err != nil {
			return err
		}
		var extraStarted []pendingDispatch
		for startedRows.Next() {
			var d pendingDispatch
			if err := startedRows.Scan(&d.dispatchID, &d.approvalID); err != nil {
				startedRows.Close()
				return err
			}
			if _, ok := seen[d.dispatchID]; !ok {
				extraStarted = append(extraStarted, d)
			}
		}
		if err := startedRows.Close(); err != nil {
			return err
		}
		if err := startedRows.Err(); err != nil {
			return err
		}
		for _, d := range extraStarted {
			if _, err := scoped.q.ExecContext(ctx, `
				SELECT 1 FROM outbox_messages WHERE org_id = $1 AND inbox_id = $2 AND id = $3 FOR UPDATE
			`, orgID, inboxID, d.dispatchID); err != nil {
				return err
			}
			dispatches = append(dispatches, d)
		}

		for _, d := range dispatches {
			var existingOutcome string
			err := scoped.q.QueryRowContext(ctx, `
				SELECT outcome
				FROM approval_attempts
				WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3 AND dispatch_id = $4
				FOR UPDATE
			`, orgID, inboxID, d.approvalID, d.dispatchID).Scan(&existingOutcome)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if _, err := scoped.q.ExecContext(ctx, `
					INSERT INTO approval_attempts (
						org_id, inbox_id, approval_id, dispatch_id,
						lease_id, worker_generation, started_at, outcome
					)
					VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp(), 'unknown')
				`, orgID, inboxID, d.approvalID, d.dispatchID, ApprovalRestoreQuarantineLeaseID, currentGen); err != nil {
					return err
				}
				if _, err := scoped.q.ExecContext(ctx, `
					UPDATE outbox_messages
					SET status = 'failed',
					    last_error = $4,
					    locked_at = NULL,
					    locked_by = NULL,
					    terminal_at = clock_timestamp()
					WHERE org_id = $1 AND inbox_id = $2 AND id = $3
				`, orgID, inboxID, d.dispatchID, ApprovalDeliveryUnknownError); err != nil {
					return err
				}
				if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
					OrgID:      orgID,
					InboxID:    inboxID,
					ApprovalID: d.approvalID,
					ActorID:    actorID,
					Kind:       ApprovalAttemptUnknown,
					ReasonCode: ApprovalRestoreQuarantineReasonCode,
				}); err != nil {
					return err
				}
				out.QuarantinedUnstarted++
			case err != nil:
				return err
			case existingOutcome == ApprovalAttemptStarted:
				if _, err := scoped.q.ExecContext(ctx, `
					UPDATE approval_attempts
					SET outcome = 'unknown'
					WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3 AND dispatch_id = $4
					  AND outcome = 'started'
				`, orgID, inboxID, d.approvalID, d.dispatchID); err != nil {
					return err
				}
				if _, err := scoped.q.ExecContext(ctx, `
					UPDATE outbox_messages
					SET status = 'failed',
					    last_error = $4,
					    locked_at = NULL,
					    locked_by = NULL,
					    terminal_at = clock_timestamp()
					WHERE org_id = $1 AND inbox_id = $2 AND id = $3
				`, orgID, inboxID, d.dispatchID, ApprovalDeliveryUnknownError); err != nil {
					return err
				}
				if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
					OrgID:      orgID,
					InboxID:    inboxID,
					ApprovalID: d.approvalID,
					ActorID:    actorID,
					Kind:       ApprovalAttemptUnknown,
					ReasonCode: ApprovalRestoreQuarantineReasonCode,
				}); err != nil {
					return err
				}
				out.QuarantinedStarted++
			case existingOutcome == ApprovalAttemptUnknown:
				// Already quarantined; ensure outbox cannot remain claimable.
				if _, err := scoped.q.ExecContext(ctx, `
					UPDATE outbox_messages
					SET status = 'failed',
					    last_error = $4,
					    locked_at = NULL,
					    locked_by = NULL,
					    terminal_at = COALESCE(terminal_at, clock_timestamp())
					WHERE org_id = $1 AND inbox_id = $2 AND id = $3
					  AND status IN ('queued', 'sending')
				`, orgID, inboxID, d.dispatchID, ApprovalDeliveryUnknownError); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return out, err
}

// ReconcileApprovalAttemptTx records an explicit operator reconciliation
// (sent | failed with evidence_id) for an unknown approval attempt.
//
// Enforces:
//   - PG16 4-role-compatible lock order (LockOrgPolicy -> outbound_approvals FOR UPDATE -> approval_attempts FOR SHARE)
//   - Refuses with ErrReconcileBlockedActiveWorker if the owning worker lease
//     is still live/unrevoked at the current deployment_generation OR if
//     clock_timestamp() < started_at + attemptQuarantineDelay while the lease
//     is neither cleanly stopped nor revoked (except restore-quarantine).
//   - Idempotent on identical (resolution, evidence_id); returns
//     ErrReconcileConflict on contradiction.
func (s *Store) ReconcileApprovalAttemptTx(ctx context.Context, params ReconcileApprovalAttemptParams) (ReconcileApprovalAttemptResult, error) {
	if _, err := parseCanonicalUUID(params.OrgID); err != nil {
		return ReconcileApprovalAttemptResult{}, fmt.Errorf("reconcile org_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.InboxID); err != nil {
		return ReconcileApprovalAttemptResult{}, fmt.Errorf("reconcile inbox_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ApprovalID); err != nil {
		return ReconcileApprovalAttemptResult{}, ErrApprovalNotFound
	}
	if _, err := parseCanonicalUUID(params.DispatchID); err != nil {
		return ReconcileApprovalAttemptResult{}, fmt.Errorf("reconcile dispatch_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.ActorID); err != nil {
		return ReconcileApprovalAttemptResult{}, fmt.Errorf("reconcile actor_id: %w", err)
	}
	if _, err := parseCanonicalUUID(params.EvidenceID); err != nil {
		return ReconcileApprovalAttemptResult{}, fmt.Errorf("reconcile evidence_id: %w", err)
	}
	if params.Resolution != ApprovalAttemptSent && params.Resolution != ApprovalAttemptFailed {
		return ReconcileApprovalAttemptResult{}, fmt.Errorf("%w: unsupported resolution %q", ErrApprovalInvalidState, params.Resolution)
	}
	if err := validateReasonCode(params.ReasonCode); err != nil {
		return ReconcileApprovalAttemptResult{}, err
	}
	quarantineDelay := params.AttemptQuarantineDelay
	if quarantineDelay <= 0 {
		quarantineDelay = ApprovalDefaultQuarantineDelay
	}

	var res ReconcileApprovalAttemptResult
	err := s.RunInApprovalScope(ctx, params.OrgID, params.InboxID, func(scoped *Store) error {
		if err := scoped.LockOrgPolicy(ctx, params.OrgID); err != nil {
			return err
		}

		// Step 4: outbound_approvals FOR UPDATE.
		var (
			requestedBy string
			status      string
			dispatchID  sql.NullString
			contentRaw  []byte
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT requested_by::text, status, dispatch_id::text, content_sha256
			FROM outbound_approvals
			WHERE org_id = $1 AND inbox_id = $2 AND id = $3
			FOR UPDATE
		`, params.OrgID, params.InboxID, params.ApprovalID).Scan(&requestedBy, &status, &dispatchID, &contentRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApprovalNotFound
			}
			return err
		}
		if requestedBy == params.ActorID {
			return ErrApprovalSelfDecisionForbidden
		}
		if status != ApprovalStatusApproved || !dispatchID.Valid || dispatchID.String != params.DispatchID {
			return fmt.Errorf("%w: approval is not approved for dispatch", ErrApprovalInvalidState)
		}
		contentSHA, err := decodeDigest32(contentRaw)
		if err != nil {
			return err
		}

		// Step 6: approval_attempts FOR SHARE (PG16 SELECT-only compatible for nerve_decider).
		var (
			attemptOutcome   string
			attemptLeaseID   string
			attemptWorkerGen int64
			attemptStartedAt time.Time
		)
		if err := scoped.q.QueryRowContext(ctx, `
			SELECT outcome, lease_id, worker_generation, started_at
			FROM approval_attempts
			WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3 AND dispatch_id = $4
			FOR SHARE
		`, params.OrgID, params.InboxID, params.ApprovalID, params.DispatchID).Scan(
			&attemptOutcome, &attemptLeaseID, &attemptWorkerGen, &attemptStartedAt,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: no attempt exists to reconcile", ErrApprovalInvalidState)
			}
			return err
		}
		var pastDelay bool
		if err := scoped.q.QueryRowContext(ctx,
			`SELECT clock_timestamp() >= $1::timestamptz + make_interval(secs => $2::double precision)`,
			attemptStartedAt, quarantineDelay.Seconds(),
		).Scan(&pastDelay); err != nil {
			return err
		}

		// Check existing reconciliation idempotency / conflict first.
		var existingRes, existingEv string
		err = scoped.q.QueryRowContext(ctx, `
			SELECT resolution, evidence_id::text
			FROM approval_events
			WHERE org_id = $1 AND inbox_id = $2 AND approval_id = $3 AND kind = 'reconciled'
		`, params.OrgID, params.InboxID, params.ApprovalID).Scan(&existingRes, &existingEv)
		if err == nil {
			if existingRes == params.Resolution && existingEv == params.EvidenceID {
				rec, getErr := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
				if getErr != nil {
					return getErr
				}
				res = ReconcileApprovalAttemptResult{
					Approval:          rec,
					Resolution:        existingRes,
					EvidenceID:        existingEv,
					AlreadyReconciled: true,
				}
				return nil
			}
			return ErrReconcileConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		if attemptOutcome == ApprovalAttemptSent || attemptOutcome == ApprovalAttemptFailed {
			return fmt.Errorf("%w: attempt already resolved as %s", ErrApprovalInvalidState, attemptOutcome)
		}

		// Check worker fence status unless created by restore-quarantine.
		if attemptLeaseID != ApprovalRestoreQuarantineLeaseID {
			var currentGen int64
			if err := scoped.q.QueryRowContext(ctx, `
				SELECT deployment_generation
				FROM approval_runtime_fence
				WHERE singleton_id = true
				FOR SHARE
			`).Scan(&currentGen); err != nil {
				return err
			}

			var (
				leaseWorkerGen int64
				revokedAt      sql.NullTime
				stoppedAt      sql.NullTime
			)
			leaseErr := scoped.q.QueryRowContext(ctx, `
				SELECT worker_generation, revoked_at, stopped_at
				FROM approval_worker_leases
				WHERE lease_id = $1
				FOR SHARE
			`, attemptLeaseID).Scan(&leaseWorkerGen, &revokedAt, &stoppedAt)
			if leaseErr == nil {
				leaseLive := !revokedAt.Valid && !stoppedAt.Valid &&
					attemptWorkerGen == currentGen && leaseWorkerGen == currentGen
				if leaseLive {
					return ErrReconcileBlockedActiveWorker
				}
				leaseFenced := revokedAt.Valid || stoppedAt.Valid || attemptWorkerGen < currentGen
				if !leaseFenced && !pastDelay {
					return ErrReconcileBlockedActiveWorker
				}
			} else if errors.Is(leaseErr, sql.ErrNoRows) {
				if attemptWorkerGen >= currentGen && !pastDelay {
					return ErrReconcileBlockedActiveWorker
				}
			} else {
				return leaseErr
			}
		}

		if attemptOutcome != ApprovalAttemptUnknown {
			return fmt.Errorf("%w: attempt outcome is %s, must be unknown", ErrApprovalInvalidState, attemptOutcome)
		}

		if err := insertApprovalEvent(ctx, scoped.q, approvalEventInsert{
			OrgID:      params.OrgID,
			InboxID:    params.InboxID,
			ApprovalID: params.ApprovalID,
			ActorID:    params.ActorID,
			Kind:       "reconciled",
			ReasonCode: params.ReasonCode,
			Resolution: params.Resolution,
			EvidenceID: params.EvidenceID,
		}); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return ErrReconcileConflict
			}
			return err
		}

		if err := insertApprovalAuditLog(
			ctx,
			scoped.q,
			params.ActorID,
			hex.EncodeToString(contentSHA[:]),
			approvalDecisionAuditHash("reconciled:"+params.Resolution, params.ApprovalID, params.EvidenceID),
			"approval:"+params.ApprovalID+":reconciled",
		); err != nil {
			return err
		}

		rec, err := scoped.getApprovalByIDTx(ctx, params.OrgID, params.InboxID, params.ApprovalID)
		if err != nil {
			return err
		}
		res = ReconcileApprovalAttemptResult{
			Approval:          rec,
			Resolution:        params.Resolution,
			EvidenceID:        params.EvidenceID,
			AlreadyReconciled: false,
		}
		return nil
	})
	return res, err
}
