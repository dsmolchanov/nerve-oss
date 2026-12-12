-- +goose Up

CREATE TABLE outbound_approvals (
  id uuid PRIMARY KEY,
  org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE RESTRICT,
  inbox_id uuid NOT NULL,
  tool_name text NOT NULL CHECK (tool_name = 'send_reply'),
  thread_id uuid NOT NULL,
  requested_by uuid NOT NULL,
  key_digest bytea NOT NULL CHECK (octet_length(key_digest) = 32),
  request_sha256 bytea NOT NULL CHECK (octet_length(request_sha256) = 32),
  content_sha256 bytea NOT NULL CHECK (octet_length(content_sha256) = 32),
  policy_sha256 bytea NOT NULL CHECK (octet_length(policy_sha256) = 32),
  created_at timestamptz NOT NULL CHECK (isfinite(created_at)),
  expires_at timestamptz NOT NULL CHECK (isfinite(expires_at)),
  status text NOT NULL DEFAULT 'pending'
    CHECK (status IN ('pending', 'approved', 'rejected', 'cancelled', 'expired', 'invalidated')),
  decided_at timestamptz CHECK (isfinite(decided_at)),
  decided_by uuid,
  dispatch_id uuid UNIQUE,
  CHECK (expires_at - created_at BETWEEN interval '1 minute' AND interval '168 hours'),
  CHECK ((status = 'approved') = (dispatch_id IS NOT NULL)),
  CHECK ((status = 'pending') = (decided_at IS NULL)),
  CHECK ((status = 'pending') = (decided_by IS NULL)),
  CHECK (decided_at IS NULL OR decided_at >= created_at),
  CHECK (status = 'pending' OR (status = 'expired') = (decided_at >= expires_at)),
  CHECK (status NOT IN ('approved', 'rejected') OR decided_by <> requested_by),
  CHECK (status <> 'cancelled' OR decided_by = requested_by),
  UNIQUE (org_id, inbox_id, requested_by, tool_name, key_digest),
  UNIQUE (org_id, inbox_id, id, dispatch_id),
  UNIQUE (org_id, inbox_id, id)
);

CREATE INDEX approvals_pending
  ON outbound_approvals (org_id, inbox_id, expires_at, id)
  WHERE status = 'pending';

CREATE INDEX idx_outbound_approvals_listing
  ON outbound_approvals (org_id, inbox_id, created_at DESC, id DESC);

CREATE INDEX idx_outbound_approvals_pending_actor
  ON outbound_approvals (org_id, inbox_id, requested_by)
  WHERE status = 'pending';

CREATE TABLE approval_payloads (
  org_id uuid NOT NULL,
  inbox_id uuid NOT NULL,
  approval_id uuid PRIMARY KEY,
  canonical_bytes bytea NOT NULL CHECK (octet_length(canonical_bytes) BETWEEN 1 AND 65536),
  FOREIGN KEY (org_id, inbox_id, approval_id)
    REFERENCES outbound_approvals(org_id, inbox_id, id) ON DELETE RESTRICT
);

CREATE TABLE approval_events (
  event_id uuid PRIMARY KEY,
  org_id uuid NOT NULL,
  inbox_id uuid NOT NULL,
  approval_id uuid NOT NULL,
  actor_id uuid NOT NULL,
  kind text NOT NULL CHECK (kind IN (
    'requested', 'approved', 'rejected', 'cancelled',
    'expired', 'invalidated', 'started', 'sent', 'failed', 'unknown', 'reconciled'
  )),
  policy_id text,
  policy_version integer,
  decision_policy_ver integer,
  reason_code text CHECK (reason_code ~ '^[a-z0-9_]{1,64}$'),
  resolution text CHECK (resolution IN ('sent', 'failed')),
  evidence_id uuid,
  CHECK ((kind = 'reconciled') = (resolution IS NOT NULL)),
  CHECK ((kind = 'reconciled') = (evidence_id IS NOT NULL)),
  occurred_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (org_id, inbox_id, approval_id)
    REFERENCES outbound_approvals(org_id, inbox_id, id) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX one_reconciliation
  ON approval_events (approval_id)
  WHERE kind = 'reconciled';

CREATE UNIQUE INDEX one_decision
  ON approval_events (approval_id)
  WHERE kind IN ('approved', 'rejected', 'cancelled', 'expired', 'invalidated');

CREATE INDEX idx_approval_events_lookup
  ON approval_events (org_id, inbox_id, approval_id, occurred_at);

ALTER TABLE outbox_messages
  ADD COLUMN approval_id uuid,
  ADD CONSTRAINT approved_dispatch_fk FOREIGN KEY (org_id, inbox_id, approval_id, id)
    REFERENCES outbound_approvals(org_id, inbox_id, id, dispatch_id)
    DEFERRABLE INITIALLY DEFERRED;

CREATE UNIQUE INDEX one_dispatch
  ON outbox_messages (approval_id)
  WHERE approval_id IS NOT NULL;

CREATE INDEX idx_outbox_approved_claim
  ON outbox_messages (org_id, inbox_id, status, next_attempt_at)
  WHERE approval_id IS NOT NULL;

CREATE TABLE approval_runtime_fence (
  singleton_id boolean PRIMARY KEY DEFAULT true CHECK (singleton_id),
  deployment_generation bigint NOT NULL DEFAULT 1 CHECK (deployment_generation > 0),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(updated_at))
);

INSERT INTO approval_runtime_fence (singleton_id, deployment_generation)
VALUES (true, 1);

CREATE TABLE approval_worker_leases (
  lease_id text PRIMARY KEY CHECK (length(lease_id) BETWEEN 1 AND 256),
  worker_generation bigint NOT NULL CHECK (worker_generation > 0),
  started_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(started_at)),
  heartbeat_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(heartbeat_at)),
  revoked_at timestamptz CHECK (revoked_at IS NULL OR isfinite(revoked_at)),
  stopped_at timestamptz CHECK (stopped_at IS NULL OR isfinite(stopped_at))
);

CREATE TABLE approval_attempts (
  org_id uuid NOT NULL,
  inbox_id uuid NOT NULL,
  approval_id uuid NOT NULL,
  dispatch_id uuid PRIMARY KEY,
  lease_id text NOT NULL CHECK (length(lease_id) BETWEEN 1 AND 256),
  worker_generation bigint NOT NULL CHECK (worker_generation > 0),
  started_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(started_at)),
  outcome text NOT NULL DEFAULT 'started'
    CHECK (outcome IN ('started', 'sent', 'failed', 'unknown')),
  FOREIGN KEY (org_id, inbox_id, approval_id, dispatch_id)
    REFERENCES outbound_approvals(org_id, inbox_id, id, dispatch_id) ON DELETE RESTRICT
);

-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  FOREACH t IN ARRAY ARRAY[
    'outbound_approvals',
    'approval_payloads',
    'approval_events',
    'approval_attempts'
  ] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    EXECUTE format($policy$
      CREATE POLICY approval_scope ON %I
      USING (
        current_setting('app.cloud_mode', true) = 'false'
        AND org_id = nullif(current_setting('app.current_org_id', true), '')::uuid
        AND inbox_id = nullif(current_setting('app.approval_inbox_id', true), '')::uuid
      )
      WITH CHECK (
        current_setting('app.cloud_mode', true) = 'false'
        AND org_id = nullif(current_setting('app.current_org_id', true), '')::uuid
        AND inbox_id = nullif(current_setting('app.approval_inbox_id', true), '')::uuid
      )$policy$, t);
  END LOOP;

  FOREACH t IN ARRAY ARRAY[
    'approval_runtime_fence',
    'approval_worker_leases'
  ] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    EXECUTE format($policy$
      CREATE POLICY approval_fence_oss_only ON %I
      USING (current_setting('app.cloud_mode', true) = 'false')
      WITH CHECK (current_setting('app.cloud_mode', true) = 'false')$policy$, t);
  END LOOP;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION guard_approval_transition() RETURNS trigger
LANGUAGE plpgsql SECURITY INVOKER SET search_path = pg_catalog AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.status <> 'pending' THEN
      RAISE EXCEPTION 'approval_initial_state';
    END IF;
  ELSIF OLD.status <> 'pending' OR NEW.status = 'pending' OR
    (to_jsonb(OLD) - ARRAY['status', 'decided_at', 'decided_by', 'dispatch_id']) IS DISTINCT FROM
    (to_jsonb(NEW) - ARRAY['status', 'decided_at', 'decided_by', 'dispatch_id']) THEN
    RAISE EXCEPTION 'approval_transition';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER approval_transition
  BEFORE INSERT OR UPDATE ON outbound_approvals
  FOR EACH ROW EXECUTE FUNCTION guard_approval_transition();

REVOKE ALL ON TABLE
  outbound_approvals,
  approval_payloads,
  approval_events,
  approval_attempts,
  approval_runtime_fence,
  approval_worker_leases
FROM PUBLIC;

REVOKE ALL ON FUNCTION guard_approval_transition() FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
    EXECUTE 'REVOKE ALL ON TABLE outbound_approvals, approval_payloads, approval_events, approval_attempts, approval_runtime_fence, approval_worker_leases FROM anon';
    EXECUTE 'REVOKE ALL ON FUNCTION guard_approval_transition() FROM anon';
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
  has_bypass boolean;
BEGIN
  SELECT (rolsuper OR rolbypassrls) INTO has_bypass
  FROM pg_roles
  WHERE rolname = current_user;

  IF NOT COALESCE(has_bypass, false) THEN
    RAISE EXCEPTION 'cannot prove full visibility for Core 0033 rollback: role % lacks BYPASSRLS', current_user;
  END IF;

  SET LOCAL row_security = off;

  LOCK TABLE
    approval_attempts,
    approval_events,
    approval_payloads,
    outbound_approvals,
    outbox_messages,
    approval_worker_leases,
    approval_runtime_fence
  IN ACCESS EXCLUSIVE MODE;

  IF EXISTS (SELECT 1 FROM outbound_approvals)
     OR EXISTS (SELECT 1 FROM approval_payloads)
     OR EXISTS (SELECT 1 FROM approval_events)
     OR EXISTS (SELECT 1 FROM approval_attempts)
     OR EXISTS (SELECT 1 FROM outbox_messages WHERE approval_id IS NOT NULL)
     OR EXISTS (SELECT 1 FROM approval_worker_leases WHERE stopped_at IS NULL AND revoked_at IS NULL) THEN
    RAISE EXCEPTION 'cannot roll back core migration 0033: approval data or active worker leases exist';
  END IF;
END $$;
-- +goose StatementEnd

DROP TABLE approval_attempts;
DROP TABLE approval_worker_leases;
DROP TABLE approval_runtime_fence;
DROP INDEX idx_outbox_approved_claim;
DROP INDEX one_dispatch;
ALTER TABLE outbox_messages
  DROP CONSTRAINT approved_dispatch_fk,
  DROP COLUMN approval_id;
DROP TABLE approval_events;
DROP TABLE approval_payloads;
DROP TRIGGER approval_transition ON outbound_approvals;
DROP FUNCTION guard_approval_transition();
DROP TABLE outbound_approvals;
