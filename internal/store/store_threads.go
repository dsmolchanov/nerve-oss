package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func (s *Store) ListThreads(ctx context.Context, inboxID string, status string, limit int) ([]Thread, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT id, inbox_id, coalesce(subject,''), status, participants, updated_at, sentiment_score, priority_level, coalesce(provider_thread_id,'')
		FROM threads WHERE inbox_id = $1`
	args := []any{inboxID}
	if status != "" {
		query += " AND status = $2"
		args = append(args, status)
	}
	query += fmt.Sprintf(" ORDER BY updated_at DESC LIMIT $%d", len(args)+1)
	args = append(args, limit)

	rows, err := s.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var threads []Thread
	for rows.Next() {
		var t Thread
		var participantsJSON []byte
		if err := rows.Scan(&t.ID, &t.InboxID, &t.Subject, &t.Status, &participantsJSON, &t.UpdatedAt, &t.SentimentScore, &t.PriorityLevel, &t.ProviderThreadID); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(participantsJSON, &t.Participants)
		threads = append(threads, t)
	}
	return threads, rows.Err()
}

func (s *Store) GetThread(ctx context.Context, threadID string) (Thread, []Message, error) {
	var t Thread
	var participantsJSON []byte
	row := s.q.QueryRowContext(ctx, `SELECT id, inbox_id, coalesce(subject,''), status, participants, updated_at, sentiment_score, priority_level, coalesce(provider_thread_id,'') FROM threads WHERE id = $1`, threadID)
	if err := row.Scan(&t.ID, &t.InboxID, &t.Subject, &t.Status, &participantsJSON, &t.UpdatedAt, &t.SentimentScore, &t.PriorityLevel, &t.ProviderThreadID); err != nil {
		return t, nil, err
	}
	_ = json.Unmarshal(participantsJSON, &t.Participants)

	rows, err := s.q.QueryContext(ctx, `SELECT message.id, message.inbox_id, message.thread_id, message.direction, coalesce(to_jsonb(message)->>'attachments_state', CASE WHEN message.direction = 'inbound' AND coalesce(message.received_email_id, '') <> '' THEN CASE WHEN message.created_at < now() - interval '30 days' THEN 'unknown_metadata_expired' ELSE 'pending_backfill' END ELSE 'known' END), coalesce(message.subject,''), coalesce(message.text,''), coalesce(message.html,''), message.created_at, coalesce(message.provider_message_id,''), coalesce(message.internet_message_id,''), coalesce(message.from_json,'{}'), coalesce(message.to_json,'[]'), coalesce(message.cc_json,'[]'), message.org_id::text FROM messages message WHERE message.thread_id = $1 AND message.inbox_id = $2 ORDER BY message.created_at ASC`, threadID, t.InboxID)
	if err != nil {
		return t, nil, err
	}
	var messages []Message
	var messageOrgIDs []string
	for rows.Next() {
		var m Message
		var fromJSON, toJSON, ccJSON []byte
		var orgID string
		if err := rows.Scan(&m.ID, &m.InboxID, &m.ThreadID, &m.Direction, &m.AttachmentsState, &m.Subject, &m.Text, &m.HTML, &m.CreatedAt, &m.ProviderMessageID, &m.InternetMessageID, &fromJSON, &toJSON, &ccJSON, &orgID); err != nil {
			rows.Close()
			return t, nil, err
		}
		_ = json.Unmarshal(fromJSON, &m.From)
		_ = json.Unmarshal(toJSON, &m.To)
		_ = json.Unmarshal(ccJSON, &m.CC)
		messages = append(messages, m)
		messageOrgIDs = append(messageOrgIDs, orgID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return t, nil, err
	}
	rows.Close()
	for i := range messages {
		attachments, err := s.listMessageAttachmentsCompatible(ctx, messageOrgIDs[i], messages[i].ID)
		if err != nil {
			return t, nil, err
		}
		messages[i].Attachments = attachments
	}
	return t, messages, nil
}

func (s *Store) GetThreadInboxID(ctx context.Context, threadID string) (string, error) {
	row := s.q.QueryRowContext(ctx, `SELECT inbox_id FROM threads WHERE id = $1`, threadID)
	var inboxID string
	if err := row.Scan(&inboxID); err != nil {
		return "", err
	}
	return inboxID, nil
}

// InboundForwardSender returns the sender address of the inbound message a
// forward was created from, or "" when no such message is recorded. The
// forward is sent from the inbox address, so this is the only place the
// original sender survives.
func (s *Store) InboundForwardSender(ctx context.Context, orgID, inboxID, receivedEmailID string) (string, error) {
	if orgID == "" || inboxID == "" || receivedEmailID == "" {
		return "", errors.New("missing inbound forward sender identity")
	}
	var sender string
	err := s.q.QueryRowContext(ctx, `
		SELECT coalesce(from_json->>'email', '')
		FROM messages
		WHERE org_id = $1
		  AND inbox_id = $2
		  AND received_email_id = $3
		  AND direction = 'inbound'
		ORDER BY created_at, id
		LIMIT 1
	`, orgID, inboxID, receivedEmailID).Scan(&sender)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return strings.TrimSpace(sender), err
}

func (s *Store) GetMessage(ctx context.Context, messageID string) (Message, error) {
	var m Message
	var fromJSON, toJSON, ccJSON []byte
	row := s.q.QueryRowContext(ctx, `SELECT message.id, message.inbox_id, message.thread_id, message.direction, coalesce(to_jsonb(message)->>'attachments_state', CASE WHEN message.direction = 'inbound' AND coalesce(message.received_email_id, '') <> '' THEN CASE WHEN message.created_at < now() - interval '30 days' THEN 'unknown_metadata_expired' ELSE 'pending_backfill' END ELSE 'known' END), message.subject, message.text, message.html, message.created_at, message.provider_message_id, message.internet_message_id, message.from_json, message.to_json, message.cc_json, coalesce(message.received_email_id, ''), message.org_id::text FROM messages message WHERE message.id = $1`, messageID)
	var orgID string
	if err := row.Scan(&m.ID, &m.InboxID, &m.ThreadID, &m.Direction, &m.AttachmentsState, &m.Subject, &m.Text, &m.HTML, &m.CreatedAt, &m.ProviderMessageID, &m.InternetMessageID, &fromJSON, &toJSON, &ccJSON, &m.ReceivedEmailID, &orgID); err != nil {
		return m, err
	}
	_ = json.Unmarshal(fromJSON, &m.From)
	_ = json.Unmarshal(toJSON, &m.To)
	_ = json.Unmarshal(ccJSON, &m.CC)
	attachments, err := s.listMessageAttachmentsCompatible(ctx, orgID, m.ID)
	if err != nil {
		return Message{}, err
	}
	m.Attachments = attachments
	return m, nil
}

func (s *Store) listMessageAttachmentsCompatible(ctx context.Context, orgID, messageID string) ([]MessageAttachment, error) {
	var exists bool
	if err := s.q.QueryRowContext(ctx, `
		SELECT to_regclass('public.message_attachments') IS NOT NULL
	`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	return s.ListMessageAttachments(ctx, orgID, messageID)
}

func (s *Store) SearchInboxFTS(ctx context.Context, inboxID string, query string, limit int) ([]SearchResult, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.q.QueryContext(ctx, `SELECT m.id, m.thread_id, ts_rank_cd(to_tsvector('simple', coalesce(m.text,'')), plainto_tsquery('simple', $2)) AS score,
		substring(m.text from 1 for 200) AS snippet
		FROM messages m
		JOIN threads t ON t.id = m.thread_id
		WHERE t.inbox_id = $1 AND m.inbox_id = t.inbox_id AND to_tsvector('simple', coalesce(m.text,'')) @@ plainto_tsquery('simple', $2)
		ORDER BY score DESC
		LIMIT $3`, inboxID, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		if err := rows.Scan(&r.MessageID, &r.ThreadID, &r.Score, &r.Snippet); err != nil {
			return nil, err
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

func (s *Store) UpsertThread(ctx context.Context, thread Thread) (string, error) {
	if thread.ID == "" {
		thread.ID = uuid.NewString()
	}
	participantsJSON, _ := json.Marshal(thread.Participants)
	_, err := s.q.ExecContext(ctx, `INSERT INTO threads (id, inbox_id, org_id, subject, status, participants, updated_at, sentiment_score, priority_level, provider_thread_id)
		VALUES ($1,$2,(SELECT org_id FROM inboxes WHERE id = $2),$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (id) DO UPDATE SET
			org_id = EXCLUDED.org_id,
			subject = EXCLUDED.subject,
			status = EXCLUDED.status,
			participants = EXCLUDED.participants,
			updated_at = EXCLUDED.updated_at,
			sentiment_score = EXCLUDED.sentiment_score,
			priority_level = EXCLUDED.priority_level,
			provider_thread_id = EXCLUDED.provider_thread_id`,
		thread.ID, thread.InboxID, thread.Subject, thread.Status, string(participantsJSON), thread.UpdatedAt, thread.SentimentScore, thread.PriorityLevel, thread.ProviderThreadID)
	if err != nil {
		return "", err
	}
	return thread.ID, nil
}

func (s *Store) InsertMessage(ctx context.Context, msg Message) (string, error) {
	if msg.ID == "" {
		msg.ID = uuid.NewString()
	}
	if msg.ProviderMessageID == "" {
		msg.ProviderMessageID = msg.ID
	}
	fromJSON, _ := json.Marshal(msg.From)
	toJSON, _ := json.Marshal(msg.To)
	ccJSON, _ := json.Marshal(msg.CC)

	var refs any
	if len(msg.References) > 0 {
		refs = msg.References
	}

	row := s.q.QueryRowContext(ctx, `INSERT INTO messages (id, inbox_id, org_id, thread_id, direction, subject, text, html, created_at, provider_message_id, internet_message_id, from_json, to_json, cc_json, in_reply_to, "references", received_email_id)
		VALUES ($1,$2,(SELECT org_id FROM inboxes WHERE id = $2),$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,nullif($14,''),$15,nullif($16,''))
		ON CONFLICT (inbox_id, provider_message_id) DO UPDATE SET thread_id = EXCLUDED.thread_id
		RETURNING id`,
		msg.ID, msg.InboxID, msg.ThreadID, msg.Direction, msg.Subject, msg.Text, msg.HTML, msg.CreatedAt, msg.ProviderMessageID, msg.InternetMessageID, string(fromJSON), string(toJSON), string(ccJSON), msg.InReplyTo, refs, msg.ReceivedEmailID)
	var id string
	if err := row.Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// InsertApprovedOutboundMessage strictly inserts one approved outbound message
// inside the caller's transaction with no ON CONFLICT DO UPDATE upsert. Any
// unique collision (23505) maps to ErrApprovalDispatchConflict so an existing
// message's thread_id can never be reassigned.
func (s *Store) InsertApprovedOutboundMessage(ctx context.Context, msg Message) (string, error) {
	if err := s.requireTx(); err != nil {
		return "", err
	}
	if _, err := parseCanonicalUUID(msg.ID); err != nil {
		return "", fmt.Errorf("approved outbound message id: %w", err)
	}
	if _, err := parseCanonicalUUID(msg.OrgID); err != nil {
		return "", fmt.Errorf("approved outbound message org_id: %w", err)
	}
	if _, err := parseCanonicalUUID(msg.InboxID); err != nil {
		return "", fmt.Errorf("approved outbound message inbox_id: %w", err)
	}
	if _, err := parseCanonicalUUID(msg.ThreadID); err != nil {
		return "", fmt.Errorf("approved outbound message thread_id: %w", err)
	}
	if msg.Direction != "outbound" {
		return "", fmt.Errorf("approved outbound message direction must be outbound, got %q", msg.Direction)
	}
	if msg.ProviderMessageID != msg.ID {
		return "", errors.New("approved outbound message provider_message_id must equal id")
	}
	if msg.HTML != "" {
		return "", errors.New("approved outbound message forbids html")
	}

	createdAt := msg.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	fromJSON, err := json.Marshal(msg.From)
	if err != nil {
		return "", fmt.Errorf("marshal from participant: %w", err)
	}
	toList := msg.To
	if toList == nil {
		toList = []Participant{}
	}
	toJSON, err := json.Marshal(toList)
	if err != nil {
		return "", fmt.Errorf("marshal to participants: %w", err)
	}
	ccList := msg.CC
	if ccList == nil {
		ccList = []Participant{}
	}
	ccJSON, err := json.Marshal(ccList)
	if err != nil {
		return "", fmt.Errorf("marshal cc participants: %w", err)
	}

	var refs any
	if len(msg.References) > 0 {
		refs = msg.References
	}

	var returnedID, returnedThreadID string
	err = s.q.QueryRowContext(ctx, `
		INSERT INTO messages (
			id, inbox_id, org_id, thread_id, direction,
			subject, text, html, created_at,
			provider_message_id, internet_message_id,
			from_json, to_json, cc_json,
			in_reply_to, "references", received_email_id
		)
		VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, nullif($11, ''),
			$12, $13, $14,
			nullif($15, ''), $16, nullif($17, '')
		)
		RETURNING id::text, thread_id::text
	`, msg.ID, msg.InboxID, msg.OrgID, msg.ThreadID, msg.Direction,
		msg.Subject, msg.Text, msg.HTML, createdAt,
		msg.ProviderMessageID, msg.InternetMessageID,
		string(fromJSON), string(toJSON), string(ccJSON),
		msg.InReplyTo, refs, msg.ReceivedEmailID).Scan(&returnedID, &returnedThreadID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return "", fmt.Errorf("%w: %s", ErrApprovalDispatchConflict, pgErr.ConstraintName)
		}
		return "", err
	}
	if returnedID != msg.ID || returnedThreadID != msg.ThreadID {
		return "", fmt.Errorf("%w: returned (%s,%s) != expected (%s,%s)", ErrApprovalDispatchConflict, returnedID, returnedThreadID, msg.ID, msg.ThreadID)
	}
	return returnedID, nil
}

func (s *Store) EnsureThread(ctx context.Context, inboxID string, providerThreadID string, subject string, participants []Participant) (string, error) {
	if providerThreadID != "" {
		row := s.q.QueryRowContext(ctx, `UPDATE threads SET updated_at = $3 WHERE inbox_id = $1 AND provider_thread_id = $2 RETURNING id`, inboxID, providerThreadID, time.Now().UTC())
		var id string
		if err := row.Scan(&id); err == nil {
			return id, nil
		}
	}
	thread := Thread{
		ID:               uuid.NewString(),
		InboxID:          inboxID,
		Subject:          subject,
		Status:           "open",
		UpdatedAt:        time.Now().UTC(),
		Participants:     participants,
		ProviderThreadID: providerThreadID,
	}
	participantsJSON, _ := json.Marshal(thread.Participants)
	row := s.q.QueryRowContext(ctx, `INSERT INTO threads (id, inbox_id, org_id, subject, status, participants, updated_at, provider_thread_id)
		VALUES ($1,$2,(SELECT org_id FROM inboxes WHERE id = $2),$3,$4,$5,$6,$7)
		ON CONFLICT (inbox_id, provider_thread_id) DO UPDATE SET subject = EXCLUDED.subject, updated_at = EXCLUDED.updated_at
		RETURNING id`,
		thread.ID, thread.InboxID, thread.Subject, thread.Status, string(participantsJSON), thread.UpdatedAt, thread.ProviderThreadID)
	var id string
	if err := row.Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// ThreadReplyTarget is the message a reply should thread onto, and the
// ancestors leading to it.
//
// References holds the ancestors only, not InReplyTo: the outbox worker
// appends the reply target when it builds the header, which is the contract
// the outbox columns have always had. Including it here would emit the parent
// twice.
//
// Empty when the thread holds no inbound message carrying a Message-ID, which
// is the case for a thread the runtime started itself. A reply then has no
// parent to reference and must not invent one.
type ThreadReplyTarget struct {
	InReplyTo  string
	References string
}

// GetThreadReplyTarget returns the RFC 5322 threading a reply in this thread
// should carry.
//
// Without it a reply arrives as a new conversation in the recipient's client,
// which is how it looked until now: nothing populated these fields, so no
// provider emitted them. The parent is the newest inbound message that has a
// Message-ID, and References is that message's own chain with its ID appended,
// which is what RFC 5322 asks for.
// The organization is a parameter, not an inference from the thread: these
// are caller-supplied UUIDs, and without the predicate a caller holding one
// organization's identifiers could read another's Message-ID chain and thread
// an outbound reply onto it. Cloud's row-level security happens to scope this
// today; the query must not depend on that being true of every caller.
func (s *Store) GetThreadReplyTarget(ctx context.Context, orgID, inboxID, threadID string) (ThreadReplyTarget, error) {
	var target ThreadReplyTarget
	var messageID, parentInReplyTo, chain string
	// array_to_string keeps the reference chain out of the driver's array
	// handling: it is only ever joined with spaces for the header anyway.
	err := s.q.QueryRowContext(ctx, `
		SELECT coalesce(internet_message_id, ''), coalesce(in_reply_to, ''),
		       coalesce(array_to_string("references", ' '), '')
		FROM messages
		WHERE thread_id = $1 AND inbox_id = $2 AND org_id = $3 AND direction = 'inbound'
		  AND coalesce(internet_message_id, '') <> ''
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, threadID, inboxID, orgID).Scan(&messageID, &parentInReplyTo, &chain)
	if errors.Is(err, sql.ErrNoRows) {
		return target, nil
	}
	if err != nil {
		return target, err
	}
	// Every value here came from an inbound message, so it is chosen by
	// whoever sent that mail. A Message-ID carrying a newline would either be
	// refused by the SMTP adapter — failing the whole reply — or, in a less
	// careful consumer, append headers of the sender's choosing. Anything not
	// well formed is dropped: a reply that does not thread is a far smaller
	// problem than one that cannot be sent or that carries injected headers.
	if !validMessageID(messageID) {
		return ThreadReplyTarget{}, nil
	}
	target.InReplyTo = messageID
	// The parent's chain, then the parent itself. A parent with no recorded
	// chain still had a parent of its own when in_reply_to is set, so that is
	// the oldest ancestor this can honestly name.
	if chain == "" {
		chain = parentInReplyTo
	}
	// Drop malformed entries, and any repeat of an identifier already in the
	// chain or of the reply target itself: a sender chooses these values and
	// can name the message's own ID among its ancestors. Filtering here, not
	// only in the header assembly, keeps the byte budget below honest — it
	// would otherwise be spent on entries that are about to be removed.
	ancestors := dedupeNewestFirst(strings.Fields(chain), messageID)
	// References grows by one ID per hop. Keep the newest, which are the ones
	// a client threads on, and drop the oldest rather than emit a header the
	// protocol cannot carry. The budget accounts for the reply target the
	// worker appends, so the assembled value stays inside it.
	budget := maxReferencesBytes - len(messageID) - 1
	references := strings.Join(ancestors, " ")
	for len(references) > budget && len(ancestors) > 0 {
		ancestors = ancestors[1:]
		references = strings.Join(ancestors, " ")
	}
	target.References = references
	return target, nil
}

// RFC 5322 limits a header line to 998 characters, and SMTP a DATA line to
// 1000 octets. The SMTP adapter writes each header on one unfolded line, so
// both bounds below are derived from that limit and the header's own name
// rather than picked: a value is discarded only when it genuinely cannot be
// serialized, never to satisfy a round number.
const headerLineLimit = 998

// maxReferencesBytes bounds the assembled References value, after the outbox
// worker has appended the reply target. A longer chain keeps its newest
// identifiers, which are the ones a client threads on.
const maxReferencesBytes = headerLineLimit - len("References: ")

// maxMessageIDBytes bounds one identifier so that In-Reply-To, which has the
// longer name of the two, also fits on its line.
const maxMessageIDBytes = headerLineLimit - len("In-Reply-To: ")

// dedupeNewestFirst removes malformed and repeated identifiers, keeping each
// one at its latest position and returning them in chronological order.
//
// Latest, not first: the caller trims the oldest entries to fit a header line,
// so a repeat kept at its earliest position would be discarded by that trim
// and the identifier lost from the chain altogether — the opposite of keeping
// the newest ancestry. exclude is the reply target, which the header assembly
// appends and must not appear among the ancestors.
func dedupeNewestFirst(candidates []string, exclude string) []string {
	seen := map[string]bool{exclude: true}
	newestFirst := make([]string, 0, len(candidates))
	for index := len(candidates) - 1; index >= 0; index-- {
		candidate := candidates[index]
		if !validMessageID(candidate) || seen[candidate] {
			continue
		}
		seen[candidate] = true
		newestFirst = append(newestFirst, candidate)
	}
	ancestors := make([]string, 0, len(newestFirst))
	for index := len(newestFirst) - 1; index >= 0; index-- {
		ancestors = append(ancestors, newestFirst[index])
	}
	return ancestors
}

// validMessageID accepts the angle-addr form RFC 5322 requires, with no
// whitespace or control characters, so a value can be placed in a header
// without further escaping.
func validMessageID(value string) bool {
	// Bounded well inside a header line: "In-Reply-To: " plus this must also
	// fit RFC 5322's 998-character limit, and no real Message-ID approaches it.
	if len(value) < 3 || len(value) > maxMessageIDBytes {
		return false
	}
	if value[0] != '<' || value[len(value)-1] != '>' {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character < 0x21 || character > 0x7e {
			return false
		}
		// No nested or premature delimiters: one identifier per token.
		if (character == '<' && index != 0) || (character == '>' && index != len(value)-1) {
			return false
		}
	}
	return true
}

func (s *Store) UpdateThreadSignals(ctx context.Context, threadID string, sentiment *float64, priority string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE threads SET sentiment_score = $2, priority_level = $3 WHERE id = $1`, threadID, sentiment, priority)
	return err
}

func (s *Store) InsertMessageWithThread(ctx context.Context, inboxID string, providerThreadID string, msg Message) (string, string, error) {
	var threadID, messageID string
	err := s.withTx(ctx, func(txStore *Store) error {
		// Serialize concurrent deliveries of the same provider message. This is
		// transaction-scoped, so a crash cannot strand a lock.
		if msg.ProviderMessageID != "" {
			if _, err := txStore.q.ExecContext(ctx, `
				SELECT pg_advisory_xact_lock(hashtextextended($1, 0))
			`, inboxID+":"+msg.ProviderMessageID); err != nil {
				return err
			}
			// Inbound providers may retry after the first transaction committed
			// but before the webhook was acknowledged. Resolve the replay before
			// creating a thread, especially when providerThreadID is empty.
			err := txStore.q.QueryRowContext(ctx, `
				SELECT thread_id::text, id::text
				FROM messages
				WHERE inbox_id = $1 AND provider_message_id = $2
			`, inboxID, msg.ProviderMessageID).Scan(&threadID, &messageID)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		var err error
		threadID, err = txStore.EnsureThread(ctx, inboxID, providerThreadID, msg.Subject, append([]Participant{msg.From}, msg.To...))
		if err != nil {
			return err
		}
		msg.ThreadID = threadID
		msg.InboxID = inboxID
		messageID, err = txStore.InsertMessage(ctx, msg)
		return err
	})
	return threadID, messageID, err
}

func (s *Store) MessageCount(ctx context.Context) (int, error) {
	row := s.q.QueryRowContext(ctx, `SELECT count(*) FROM messages`)
	var count int
	if err := row.Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) RecordToolCall(ctx context.Context, toolName string, idempotencyKey string, modelName string, promptVersion string, latencyMS int) (string, error) {
	id := uuid.NewString()
	_, err := s.q.ExecContext(ctx, `INSERT INTO tool_calls (id, tool_name, idempotency_key, model_name, prompt_version, latency_ms) VALUES ($1,$2,$3,$4,$5,$6)`,
		id, toolName, idempotencyKey, modelName, promptVersion, latencyMS)
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) RecordAudit(ctx context.Context, toolCallID string, actor string, inputsHash string, outputsHash string, replayID string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO audit_log (tool_call_id, actor, inputs_hash, outputs_hash, replay_id) VALUES ($1,$2,$3,$4,$5)`,
		toolCallID, actor, inputsHash, outputsHash, replayID)
	return err
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.q.QueryContext(ctx, `SELECT a.id, a.replay_id, a.created_at, t.tool_name, t.latency_ms
		FROM audit_log a
		LEFT JOIN tool_calls t ON t.id = a.tool_call_id
		ORDER BY a.created_at DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []map[string]any
	for rows.Next() {
		var id, replayID, toolName sql.NullString
		var createdAt time.Time
		var latency sql.NullInt64
		if err := rows.Scan(&id, &replayID, &createdAt, &toolName, &latency); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id":         id.String,
			"replay_id":  replayID.String,
			"created_at": createdAt,
			"tool_name":  toolName.String,
			"latency_ms": latency.Int64,
		})
	}
	return out, rows.Err()
}

// OutboxMessageCreatedAt returns when an outbox row was enqueued. A legacy row
// has no provider fence, so its enqueue time bounds the provider key window.
func (s *Store) OutboxMessageCreatedAt(ctx context.Context, orgID, id string) (time.Time, error) {
	var createdAt time.Time
	err := s.q.QueryRowContext(ctx, `
		SELECT created_at FROM outbox_messages WHERE org_id = $1 AND id = $2
	`, orgID, id).Scan(&createdAt)
	return createdAt, err
}
