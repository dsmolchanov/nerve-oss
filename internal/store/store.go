package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type Store struct {
	db   *sql.DB
	q    queryer
	inTx bool
	// fence records whether the live Core schema carries the 0029 outbound
	// fence. It is shared by pointer so a scoped transaction store observes
	// the same capability, and defaults to true so an undetermined schema
	// fails loudly on Core 28 instead of under-enforcing policy on Core 29.
	fence *atomic.Bool
	// drift is sticky and shared with scoped stores. Once the live schema is
	// observed to disagree with the startup decision, this process refuses
	// outbox work rather than re-deciding mid-flight.
	drift *atomic.Bool
	// approvalSchema records whether the live Core schema carries Core 0033
	// outbound approval tables and outbox_messages.approval_id. Shared by
	// pointer across scoped transaction stores; nil until explicitly refreshed.
	approvalSchema *atomic.Bool
}

type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Types: credentials

type CloudAPIKey struct {
	ID          string
	OrgID       string
	ExternalRef sql.NullString
	KeyPrefix   string
	Label       string
	Scopes      []string
	CreatedAt   time.Time
	RevokedAt   sql.NullTime
}

type ServiceToken struct {
	ID        string
	OrgID     string
	Actor     string
	Scopes    []string
	ExpiresAt time.Time
	RevokedAt sql.NullTime
}

// Types: billing & entitlements

type OrgEntitlement struct {
	OrgID              string
	PlanCode           string
	SubscriptionStatus string
	MCPRPM             int
	MonthlyUnits       int64
	MaxInboxes         int
	MaxDomains         int
	Features           json.RawMessage
	UsagePeriodStart   time.Time
	UsagePeriodEnd     time.Time
	GraceUntil         sql.NullTime
	UpdatedAt          time.Time
}

type PlanEntitlement struct {
	PlanCode     string
	MCPRPM       int
	MonthlyUnits int64
	MaxInboxes   int
	MaxDomains   int
	Features     json.RawMessage
}

type SubscriptionRecord struct {
	OrgID                  string
	Provider               string
	ExternalCustomerID     string
	ExternalSubscriptionID string
	Status                 string
	CurrentPeriodStart     sql.NullTime
	CurrentPeriodEnd       sql.NullTime
	CancelAtPeriodEnd      bool
}

type SubscriptionSummary struct {
	OrgID                  string     `json:"org_id"`
	PlanCode               string     `json:"plan_code"`
	SubscriptionStatus     string     `json:"subscription_status"`
	ExternalCustomerID     string     `json:"external_customer_id"`
	ExternalSubscriptionID string     `json:"external_subscription_id"`
	CurrentPeriodStart     *time.Time `json:"current_period_start"`
	CurrentPeriodEnd       *time.Time `json:"current_period_end"`
	CancelAtPeriodEnd      bool       `json:"cancel_at_period_end"`
	GraceUntil             *time.Time `json:"grace_until"`
	MCPRPM                 int        `json:"mcp_rpm"`
	MonthlyUnits           int64      `json:"monthly_units"`
	MaxInboxes             int        `json:"max_inboxes"`
	MaxDomains             int        `json:"max_domains"`
}

type UsageCounter struct {
	OrgID       string
	MeterName   string
	PeriodStart time.Time
	PeriodEnd   time.Time
	Used        int64
}

type UsageBreakdown struct {
	ToolName  string `json:"tool_name"`
	Category  string `json:"category"`
	CallCount int64  `json:"call_count"`
	UnitsUsed int64  `json:"units_used"`
}

// Types: threads & messages

type Thread struct {
	ID               string
	InboxID          string
	Subject          string
	Status           string
	Participants     []Participant
	UpdatedAt        time.Time
	SentimentScore   *float64
	PriorityLevel    *string
	ProviderThreadID string
}

type Message struct {
	ID                string
	OrgID             string
	InboxID           string
	ThreadID          string
	Direction         string
	AttachmentsState  string
	Subject           string
	Text              string
	HTML              string
	CreatedAt         time.Time
	ProviderMessageID string
	ProviderThreadID  string
	InternetMessageID string
	From              Participant
	To                []Participant
	CC                []Participant

	InReplyTo       string
	References      []string
	ReceivedEmailID string
	Attachments     []MessageAttachment
}

type Participant struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type SearchResult struct {
	MessageID string  `json:"message_id"`
	ThreadID  string  `json:"thread_id"`
	Score     float64 `json:"score"`
	Snippet   string  `json:"snippet"`
}

var ErrOwnershipMismatch = errors.New("resource does not belong to org")

// Core store lifecycle

func Open(dsn string) (*Store, error) {
	db, err := OpenDB(dsn)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, q: db, fence: newEnabledFence(), drift: new(atomic.Bool)}, nil
}

// OpenDB creates the shared database/sql pool used by runtime and maintenance
// commands. Exec mode deliberately avoids connection-scoped prepared
// statements and sends Parse/Bind/Execute in one protocol exchange: transaction
// poolers can move successive exchanges between server sessions, where a named
// statement can collide with another client and a two-exchange unnamed
// statement can disappear between Describe and Execute. The extended protocol
// remains safe for direct PostgreSQL connections as well.
func OpenDB(dsn string) (*sql.DB, error) {
	config, err := poolerSafePGXConfig(dsn)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	return db, nil
}

func poolerSafePGXConfig(dsn string) (*pgx.ConnConfig, error) {
	if dsn == "" {
		return nil, errors.New("missing database dsn")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	config.StatementCacheCapacity = 0
	config.DescriptionCacheCapacity = 0
	return config, nil
}

// jsonTextArg keeps JSON parameters untyped until PostgreSQL applies the
// destination column (or an explicit ::jsonb cast). QueryExecModeExec cannot
// describe parameter types before sending them, so []byte/json.RawMessage
// would otherwise be encoded as bytea. Preserve nil as SQL NULL.
func jsonTextArg(raw []byte) any {
	if raw == nil {
		return nil
	}
	return string(raw)
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

var ErrTenantScopeRestoreFailed = errors.New("tenant scope restoration failed")

func (s *Store) RunAsOrg(ctx context.Context, orgID string, fn func(scoped *Store) error) error {
	if orgID == "" {
		return errors.New("missing org id")
	}
	// A webhook has already locked its event in a transaction. Keep tenant
	// policy and the processed marker in that same transaction.
	if s.inTx {
		// A failed scope change cannot be returned as an ordinary error: the
		// caller may handle it and commit the surrounding transaction. Keep a
		// rollback handle before changing either transaction-local setting.
		rollback, ok := s.q.(interface{ Rollback() error })
		if !ok {
			return ErrTenantScopeRestoreFailed
		}
		abortScope := func(stage string, cause error) error {
			rollbackErr := rollback.Rollback()
			return fmt.Errorf("%w: %s: %v (rollback: %v)",
				ErrTenantScopeRestoreFailed, stage, cause, rollbackErr)
		}
		var previousMode, previousOrg string
		if err := s.q.QueryRowContext(ctx, `SELECT coalesce(current_setting('app.cloud_mode', true), ''),
  coalesce(current_setting('app.current_org_id', true), '')`).Scan(&previousMode, &previousOrg); err != nil {
			return err
		}
		if _, err := s.q.ExecContext(ctx, `SELECT set_config('app.cloud_mode', 'true', true)`); err != nil {
			return abortScope("set cloud mode", err)
		}
		if _, err := s.q.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, orgID); err != nil {
			return abortScope("set organization", err)
		}
		callbackErr := fn(s)
		_, orgRestoreErr := s.q.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, previousOrg)
		_, modeRestoreErr := s.q.ExecContext(ctx, `SELECT set_config('app.cloud_mode', $1, true)`, previousMode)
		if orgRestoreErr != nil || modeRestoreErr != nil {
			// Never expose callbackErr here: callers may intentionally handle that
			// business error and commit the surrounding transaction. Restoration
			// failure means the tenant context is unknown and must abort it.
			return abortScope("restore tenant scope", fmt.Errorf("org=%v mode=%v",
				orgRestoreErr, modeRestoreErr))
		}
		return callbackErr
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.cloud_mode', 'true', true)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, orgID); err != nil {
		return err
	}

	scoped := &Store{db: s.db, q: tx, inTx: true, fence: s.fence, drift: s.drift, approvalSchema: s.approvalSchema}
	if err := fn(scoped); err != nil {
		return err
	}
	return tx.Commit()
}

func parseCanonicalUUID(raw string) (string, error) {
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed == uuid.Nil {
		return "", errors.New("invalid canonical uuid")
	}
	canonical := parsed.String()
	if canonical != raw {
		return "", errors.New("uuid must be lowercase canonical form")
	}
	return canonical, nil
}

// RunInApprovalScope runs fn inside a transaction with transaction-local
// PostgreSQL RLS settings bound to non-Cloud OSS mode and validated canonical
// (orgID, inboxID) UUIDs. When invoked inside an existing transaction, previous
// settings are saved and restored; any setup or restore failure aborts the
// enclosing transaction so an unknown scope can never commit.
func (s *Store) RunInApprovalScope(ctx context.Context, orgID, inboxID string, fn func(scoped *Store) error) error {
	if fn == nil {
		return errors.New("approval scope callback is required")
	}
	canonicalOrg, err := parseCanonicalUUID(orgID)
	if err != nil {
		return fmt.Errorf("approval scope org_id: %w", err)
	}
	canonicalInbox, err := parseCanonicalUUID(inboxID)
	if err != nil {
		return fmt.Errorf("approval scope inbox_id: %w", err)
	}
	if s.inTx {
		rollback, ok := s.q.(interface{ Rollback() error })
		if !ok {
			return ErrTenantScopeRestoreFailed
		}
		abortScope := func(stage string, cause error) error {
			rollbackErr := rollback.Rollback()
			return fmt.Errorf("%w: %s: %v (rollback: %v)",
				ErrTenantScopeRestoreFailed, stage, cause, rollbackErr)
		}
		var previousMode, previousOrg, previousInbox string
		if err := s.q.QueryRowContext(ctx, `SELECT coalesce(current_setting('app.cloud_mode', true), ''),
  coalesce(current_setting('app.current_org_id', true), ''),
  coalesce(current_setting('app.approval_inbox_id', true), '')`).Scan(&previousMode, &previousOrg, &previousInbox); err != nil {
			return err
		}
		if _, err := s.q.ExecContext(ctx, `SELECT set_config('app.cloud_mode', 'false', true)`); err != nil {
			return abortScope("set approval cloud mode", err)
		}
		if _, err := s.q.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, canonicalOrg); err != nil {
			return abortScope("set approval organization", err)
		}
		if _, err := s.q.ExecContext(ctx, `SELECT set_config('app.approval_inbox_id', $1, true)`, canonicalInbox); err != nil {
			return abortScope("set approval inbox", err)
		}
		callbackErr := fn(s)
		_, inboxRestoreErr := s.q.ExecContext(ctx, `SELECT set_config('app.approval_inbox_id', $1, true)`, previousInbox)
		_, orgRestoreErr := s.q.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, previousOrg)
		_, modeRestoreErr := s.q.ExecContext(ctx, `SELECT set_config('app.cloud_mode', $1, true)`, previousMode)
		if inboxRestoreErr != nil || orgRestoreErr != nil || modeRestoreErr != nil {
			return abortScope("restore approval scope", fmt.Errorf("inbox=%v org=%v mode=%v",
				inboxRestoreErr, orgRestoreErr, modeRestoreErr))
		}
		return callbackErr
	}
	if s.db == nil {
		return errors.New("store database is not configured")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.cloud_mode', 'false', true)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_org_id', $1, true)`, canonicalOrg); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.approval_inbox_id', $1, true)`, canonicalInbox); err != nil {
		return err
	}

	scoped := &Store{db: s.db, q: tx, inTx: true, fence: s.fence, drift: s.drift, approvalSchema: s.approvalSchema}
	if err := fn(scoped); err != nil {
		return err
	}
	return tx.Commit()
}

// RunInApprovalFenceScope runs fn inside a transaction with app.cloud_mode set
// to 'false' transaction-locally for non-inbox-scoped operations on
// approval_runtime_fence and approval_worker_leases.
func (s *Store) RunInApprovalFenceScope(ctx context.Context, fn func(scoped *Store) error) error {
	if fn == nil {
		return errors.New("approval fence scope callback is required")
	}
	if s.inTx {
		rollback, ok := s.q.(interface{ Rollback() error })
		if !ok {
			return ErrTenantScopeRestoreFailed
		}
		abortScope := func(stage string, cause error) error {
			rollbackErr := rollback.Rollback()
			return fmt.Errorf("%w: %s: %v (rollback: %v)",
				ErrTenantScopeRestoreFailed, stage, cause, rollbackErr)
		}
		var previousMode string
		if err := s.q.QueryRowContext(ctx, `SELECT coalesce(current_setting('app.cloud_mode', true), '')`).Scan(&previousMode); err != nil {
			return err
		}
		if _, err := s.q.ExecContext(ctx, `SELECT set_config('app.cloud_mode', 'false', true)`); err != nil {
			return abortScope("set approval fence cloud mode", err)
		}
		callbackErr := fn(s)
		if _, modeRestoreErr := s.q.ExecContext(ctx, `SELECT set_config('app.cloud_mode', $1, true)`, previousMode); modeRestoreErr != nil {
			return abortScope("restore approval fence scope", modeRestoreErr)
		}
		return callbackErr
	}
	if s.db == nil {
		return errors.New("store database is not configured")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.cloud_mode', 'false', true)`); err != nil {
		return err
	}

	scoped := &Store{db: s.db, q: tx, inTx: true, fence: s.fence, drift: s.drift, approvalSchema: s.approvalSchema}
	if err := fn(scoped); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) withTx(ctx context.Context, fn func(*Store) error) error {
	if fn == nil {
		return errors.New("transaction callback is required")
	}
	if s.inTx {
		return fn(s)
	}
	if s.db == nil {
		return errors.New("store database is not configured")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	scoped := &Store{db: s.db, q: tx, inTx: true, fence: s.fence, drift: s.drift, approvalSchema: s.approvalSchema}
	if err := fn(scoped); err != nil {
		return err
	}
	return tx.Commit()
}

// RunInTx exposes the store's nested-transaction-safe transaction boundary to
// orchestration packages. Store methods that coordinate OAuth/onboarding state
// require the scoped Store passed to fn so callers cannot accidentally split a
// lifecycle transition across autocommit statements.
func (s *Store) RunInTx(ctx context.Context, fn func(*Store) error) error {
	return s.withTx(ctx, fn)
}

func (s *Store) requireTx() error {
	if !s.inTx {
		return errors.New("store operation requires an explicit transaction")
	}
	return nil
}

func (s *Store) HealthSummary(ctx context.Context) (map[string]string, error) {
	if err := s.db.PingContext(ctx); err != nil {
		return nil, err
	}
	return map[string]string{"database": "ok"}, nil
}

// Shared inbox helpers used by multiple files

func (s *Store) EnsureInbox(ctx context.Context, address string) (string, error) {
	return s.ensureInbox(ctx, address)
}

func (s *Store) ListInboxes(ctx context.Context) ([]string, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT id FROM inboxes ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) ListInboxesByOrg(ctx context.Context, orgID string) ([]string, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT id FROM inboxes WHERE org_id = $1 ORDER BY created_at ASC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) LastInboxState(ctx context.Context, inboxID string) (string, error) {
	row := s.q.QueryRowContext(ctx, `SELECT last_state FROM inbox_checkpoints WHERE inbox_id = $1`, inboxID)
	var state sql.NullString
	if err := row.Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return state.String, nil
}

func (s *Store) UpdateCheckpoint(ctx context.Context, inboxID string, provider string, lastState string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO inbox_checkpoints (inbox_id, provider, last_state, updated_at)
		VALUES ($1,$2,$3,now())
		ON CONFLICT (inbox_id, provider) DO UPDATE SET last_state = EXCLUDED.last_state, updated_at = now()`, inboxID, provider, lastState)
	return err
}

func (s *Store) GetCheckpoint(ctx context.Context, inboxID string, provider string) (string, error) {
	row := s.q.QueryRowContext(ctx, `SELECT last_state FROM inbox_checkpoints WHERE inbox_id = $1 AND provider = $2`, inboxID, provider)
	var state sql.NullString
	if err := row.Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return state.String, nil
}

func (s *Store) CountInboxesByOrg(ctx context.Context, orgID string) (int, error) {
	row := s.q.QueryRowContext(ctx, `SELECT count(*) FROM inboxes WHERE org_id = $1`, orgID)
	var count int
	if err := row.Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// Ownership enforcement

func (s *Store) EnsureInboxBelongsToOrg(ctx context.Context, inboxID string, orgID string) error {
	return s.ensureBelongsToOrg(ctx, `SELECT EXISTS(SELECT 1 FROM inboxes WHERE id = $1 AND org_id = $2)`, inboxID, orgID)
}

func (s *Store) EnsureThreadBelongsToOrg(ctx context.Context, threadID string, orgID string) error {
	return s.ensureBelongsToOrg(ctx, `SELECT EXISTS(SELECT 1 FROM threads WHERE id = $1 AND org_id = $2)`, threadID, orgID)
}

func (s *Store) EnsureMessageBelongsToOrg(ctx context.Context, messageID string, orgID string) error {
	return s.ensureBelongsToOrg(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id = $1 AND org_id = $2)`, messageID, orgID)
}

func (s *Store) ensureBelongsToOrg(ctx context.Context, query string, resourceID string, orgID string) error {
	if resourceID == "" || orgID == "" {
		return ErrOwnershipMismatch
	}
	var ok bool
	if err := s.q.QueryRowContext(ctx, query, resourceID, orgID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrOwnershipMismatch
	}
	return nil
}

// Shared helpers

func nullTimePtr(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	ts := value.Time.UTC()
	return &ts
}
