-- Schema of docs/database.md §1. Every invariant listed there is a
-- constraint or trigger here, not only application code. Triggers raise
-- with a stable message prefix ("p3: <table> <rule>") so tests can name the
-- rule that fired.

-- Shared trigger functions ---------------------------------------------------

-- Rejects UPDATE and DELETE (immutable and append-only tables).
CREATE FUNCTION p3_reject_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'p3: % is immutable (% rejected)', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'integrity_constraint_violation';
END $$;

-- Rule and catalog versions ---------------------------------------------------

CREATE TABLE rule_versions (
  version_id     bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  checksum       text NOT NULL CHECK (checksum ~ '^sha256:[0-9a-f]{64}$'),
  schema_version int NOT NULL CHECK (schema_version >= 1),
  canonical      bytea NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER rule_versions_immutable BEFORE UPDATE OR DELETE ON rule_versions
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

CREATE TABLE catalog_versions (
  catalog_version bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  checksum        text NOT NULL CHECK (checksum ~ '^sha256:[0-9a-f]{64}$'),
  schema_version  int NOT NULL CHECK (schema_version >= 1),
  timezone        text NOT NULL CHECK (timezone <> ''),
  canonical       bytea NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER catalog_versions_immutable BEFORE UPDATE OR DELETE ON catalog_versions
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

CREATE TABLE catalog_items (
  catalog_version bigint NOT NULL REFERENCES catalog_versions,
  sku             text NOT NULL,
  category        text NOT NULL,
  brand           text NOT NULL,
  tags            text[] NOT NULL DEFAULT '{}',
  attrs           jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(attrs) = 'array'),
  PRIMARY KEY (catalog_version, sku)
);
CREATE TRIGGER catalog_items_immutable BEFORE UPDATE OR DELETE ON catalog_items
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

CREATE TABLE catalog_prices (
  catalog_version bigint NOT NULL,
  branch_id       text NOT NULL,
  sku             text NOT NULL,
  unit_price      bigint NOT NULL CONSTRAINT catalog_prices_unit_price_range CHECK (unit_price BETWEEN 0 AND 10000000000),
  PRIMARY KEY (catalog_version, branch_id, sku),
  FOREIGN KEY (catalog_version, sku) REFERENCES catalog_items
);
CREATE TRIGGER catalog_prices_immutable BEFORE UPDATE OR DELETE ON catalog_prices
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

-- Active pointer and publishing -----------------------------------------------

CREATE TABLE active_pointer (
  id              int PRIMARY KEY CONSTRAINT active_pointer_single_row CHECK (id = 1),
  rule_version    bigint NOT NULL REFERENCES rule_versions,
  catalog_version bigint NOT NULL REFERENCES catalog_versions,
  epoch           bigint NOT NULL CHECK (epoch >= 1),
  updated_at      timestamptz NOT NULL DEFAULT now()
);

-- The epoch starts at 1 and increases by exactly one per activation; the
-- pointer is never deleted.
CREATE FUNCTION p3_active_pointer_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'p3: active_pointer cannot be deleted' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF TG_OP = 'INSERT' AND NEW.epoch <> 1 THEN
    RAISE EXCEPTION 'p3: active_pointer epoch must start at 1' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.epoch <> OLD.epoch + 1 THEN
    RAISE EXCEPTION 'p3: active_pointer epoch must increase by one (% -> %)', OLD.epoch, NEW.epoch
      USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER active_pointer_epoch BEFORE INSERT OR UPDATE OR DELETE ON active_pointer
  FOR EACH ROW EXECUTE FUNCTION p3_active_pointer_epoch();

CREATE TABLE publish_requests (
  publish_id              text PRIMARY KEY CHECK (publish_id <> ''),
  requested_by            text NOT NULL,
  payload_fingerprint     text NOT NULL CHECK (payload_fingerprint ~ '^sha256:[0-9a-f]{64}$'),
  expected_epoch          bigint NOT NULL CHECK (expected_epoch >= 0),
  rule_version            bigint REFERENCES rule_versions,
  catalog_version         bigint REFERENCES catalog_versions,
  state                   text NOT NULL DEFAULT 'prepared' CHECK (state IN ('prepared', 'active', 'failed')),
  outcome_rule_version    bigint REFERENCES rule_versions,
  outcome_catalog_version bigint REFERENCES catalog_versions,
  outcome_epoch           bigint,
  error                   text,
  created_at              timestamptz NOT NULL DEFAULT now(),
  updated_at              timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT publish_requests_changes_something CHECK (rule_version IS NOT NULL OR catalog_version IS NOT NULL),
  CONSTRAINT publish_requests_active_outcome CHECK (
    (state = 'active') = (outcome_rule_version IS NOT NULL AND outcome_catalog_version IS NOT NULL AND outcome_epoch IS NOT NULL)),
  CONSTRAINT publish_requests_failed_error CHECK ((state = 'failed') = (error IS NOT NULL))
);

-- prepared -> active | failed only; the request itself never changes.
CREATE FUNCTION p3_publish_requests_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'p3: publish_requests cannot be deleted' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF OLD.state <> 'prepared' OR NEW.state = 'prepared' THEN
    RAISE EXCEPTION 'p3: publish_requests state % -> % not allowed', OLD.state, NEW.state
      USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF (NEW.publish_id, NEW.requested_by, NEW.payload_fingerprint, NEW.expected_epoch, NEW.rule_version, NEW.catalog_version, NEW.created_at)
     IS DISTINCT FROM
     (OLD.publish_id, OLD.requested_by, OLD.payload_fingerprint, OLD.expected_epoch, OLD.rule_version, OLD.catalog_version, OLD.created_at) THEN
    RAISE EXCEPTION 'p3: publish_requests request fields are immutable' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER publish_requests_transition BEFORE UPDATE OR DELETE ON publish_requests
  FOR EACH ROW EXECUTE FUNCTION p3_publish_requests_transition();

-- Promotion ID registry: limit_key is immutable and a retired ID stays retired.
CREATE TABLE promotion_ids (
  rule_id         text PRIMARY KEY,
  limit_key       text NOT NULL,
  first_version   bigint NOT NULL REFERENCES rule_versions,
  retired_at      timestamptz,
  retired_version bigint REFERENCES rule_versions,
  CONSTRAINT promotion_ids_retired_pair CHECK ((retired_at IS NULL) = (retired_version IS NULL))
);

CREATE FUNCTION p3_promotion_ids_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'p3: promotion_ids cannot be deleted' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF NEW.rule_id <> OLD.rule_id OR NEW.first_version <> OLD.first_version THEN
    RAISE EXCEPTION 'p3: promotion_ids identity is immutable' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF NEW.limit_key <> OLD.limit_key THEN
    RAISE EXCEPTION 'p3: promotion_ids limit_key of % cannot change', OLD.rule_id USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF OLD.retired_at IS NOT NULL AND (NEW.retired_at, NEW.retired_version) IS DISTINCT FROM (OLD.retired_at, OLD.retired_version) THEN
    RAISE EXCEPTION 'p3: promotion_ids % is retired and cannot return', OLD.rule_id USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER promotion_ids_guard BEFORE UPDATE OR DELETE ON promotion_ids
  FOR EACH ROW EXECUTE FUNCTION p3_promotion_ids_guard();

CREATE TABLE revocations (
  rule_id    text PRIMARY KEY,
  revoked_at timestamptz NOT NULL,
  revoked_by text NOT NULL CHECK (revoked_by <> ''),
  reason     text NOT NULL CHECK (reason <> '')
);

-- Quotes ----------------------------------------------------------------------

CREATE TABLE quotes (
  quote_id            text PRIMARY KEY CONSTRAINT quotes_id_format CHECK (quote_id ~ '^q_[0-9A-HJKMNP-TV-Z]{26}$'),
  caller_scope        text NOT NULL CHECK (caller_scope <> ''),
  request_id          text NOT NULL CHECK (request_id <> ''),
  request_fingerprint text NOT NULL CHECK (request_fingerprint ~ '^sha256:[0-9a-f]{64}$'),
  rule_version        bigint NOT NULL REFERENCES rule_versions,
  catalog_version     bigint NOT NULL REFERENCES catalog_versions,
  semantics_version   int NOT NULL CHECK (semantics_version >= 1),
  search_version      int NOT NULL CHECK (search_version >= 1),
  work_budget         int NOT NULL CHECK (work_budget > 0),
  status              text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'redeemed')),
  branch              text NOT NULL,
  channel             text NOT NULL,
  customer_id         text,
  evaluated_at        timestamptz NOT NULL,
  timezone            text NOT NULL CHECK (timezone <> ''),
  business_weekday    smallint NOT NULL CHECK (business_weekday BETWEEN 0 AND 6),
  business_minute     smallint NOT NULL CHECK (business_minute BETWEEN 0 AND 1439),
  business_date       date NOT NULL,
  business_month      date NOT NULL CHECK (extract(day FROM business_month) = 1),
  lines               jsonb NOT NULL CHECK (jsonb_typeof(lines) = 'array' AND jsonb_array_length(lines) > 0),
  facts_available     boolean NOT NULL,
  facts               jsonb,
  facts_revision      bigint,
  revoked             text[] NOT NULL DEFAULT '{}',
  redeem_by           timestamptz NOT NULL,
  gross               bigint NOT NULL CHECK (gross >= 0),
  item_discount       bigint NOT NULL CHECK (item_discount >= 0),
  order_discount      bigint NOT NULL CHECK (order_discount >= 0),
  total               bigint NOT NULL CONSTRAINT quotes_total_nonnegative CHECK (total >= 0),
  allocations         jsonb NOT NULL CHECK (jsonb_typeof(allocations) = 'array'),
  trace               bytea NOT NULL,
  trace_hash          text NOT NULL CHECK (trace_hash ~ '^sha256:[0-9a-f]{64}$'),
  created_at          timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT quotes_request_unique UNIQUE (caller_scope, request_id),
  CONSTRAINT quotes_totals_reconcile CHECK (gross - item_discount - order_discount = total),
  CONSTRAINT quotes_facts_snapshot CHECK (facts_available = (facts IS NOT NULL) AND (facts IS NULL OR facts_revision IS NOT NULL)),
  CONSTRAINT quotes_redeem_after_eval CHECK (redeem_by > evaluated_at)
);

-- A quote is write-once: only status open -> redeemed, nothing else.
CREATE FUNCTION p3_quotes_write_once() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  kept quotes;
BEGIN
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'p3: quotes cannot be deleted' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  IF NOT (OLD.status = 'open' AND NEW.status = 'redeemed') THEN
    RAISE EXCEPTION 'p3: quotes status % -> % not allowed', OLD.status, NEW.status USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  kept := NEW;
  kept.status := OLD.status;
  IF kept IS DISTINCT FROM OLD THEN
    RAISE EXCEPTION 'p3: quotes snapshot is immutable' USING ERRCODE = 'integrity_constraint_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER quotes_write_once BEFORE UPDATE OR DELETE ON quotes
  FOR EACH ROW EXECUTE FUNCTION p3_quotes_write_once();

-- Customers, claims and visits (behaviour: Phase 5) ---------------------------

CREATE TABLE customers (
  customer_id text PRIMARY KEY CHECK (customer_id <> ''),
  revision    bigint NOT NULL DEFAULT 0 CHECK (revision >= 0)
);

CREATE TABLE customer_visits (
  customer_id    text NOT NULL REFERENCES customers,
  business_month date NOT NULL CHECK (extract(day FROM business_month) = 1),
  count          int NOT NULL CONSTRAINT customer_visits_count_nonnegative CHECK (count >= 0),
  PRIMARY KEY (customer_id, business_month)
);

CREATE TABLE redemptions (
  customer_id      text NOT NULL REFERENCES customers,
  limit_key        text NOT NULL,
  count_in_window  int NOT NULL CHECK (count_in_window >= 0),
  window_start     timestamptz NOT NULL,
  last_redeemed_at timestamptz NOT NULL CHECK (last_redeemed_at >= window_start),
  PRIMARY KEY (customer_id, limit_key)
);

-- Orders, claims history and refunds (behaviour: Phase 5) ---------------------

CREATE TABLE orders (
  order_id    text PRIMARY KEY CHECK (order_id <> ''),
  quote_id    text NOT NULL CONSTRAINT orders_one_per_quote UNIQUE REFERENCES quotes,
  customer_id text REFERENCES customers,
  total       bigint NOT NULL CHECK (total >= 0),
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE order_units (
  order_id text NOT NULL REFERENCES orders,
  line     int NOT NULL CHECK (line >= 0),
  unit     int NOT NULL CHECK (unit >= 0),
  paid     bigint NOT NULL CONSTRAINT order_units_paid_nonnegative CHECK (paid >= 0),
  PRIMARY KEY (order_id, line, unit)
);

CREATE TABLE redemption_events (
  event_id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  order_id    text NOT NULL REFERENCES orders,
  customer_id text NOT NULL REFERENCES customers,
  limit_key   text NOT NULL,
  rule_id     text NOT NULL,
  redeemed_at timestamptz NOT NULL
);
CREATE TRIGGER redemption_events_append_only BEFORE UPDATE OR DELETE ON redemption_events
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

CREATE TABLE refunds (
  refund_id  text PRIMARY KEY CHECK (refund_id <> ''),
  order_id   text NOT NULL REFERENCES orders,
  amount     bigint NOT NULL CHECK (amount >= 0),
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE refund_units (
  order_id  text NOT NULL,
  line      int NOT NULL,
  unit      int NOT NULL,
  refund_id text NOT NULL REFERENCES refunds,
  paid      bigint NOT NULL CHECK (paid >= 0),
  CONSTRAINT refund_units_once PRIMARY KEY (order_id, line, unit),
  FOREIGN KEY (order_id, line, unit) REFERENCES order_units
);

-- Idempotency, credentials, audit ---------------------------------------------

CREATE TABLE operations (
  principal_id        text NOT NULL,
  scope               text NOT NULL,
  idempotency_key     text NOT NULL CHECK (idempotency_key <> ''),
  request_fingerprint text NOT NULL,
  state               text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'committed')),
  response            jsonb,
  created_at          timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (principal_id, scope, idempotency_key),
  CONSTRAINT operations_committed_response CHECK ((state = 'committed') = (response IS NOT NULL))
);

CREATE TABLE credentials (
  credential_id text PRIMARY KEY,
  kid           text NOT NULL UNIQUE,
  secret_hash   bytea NOT NULL CHECK (octet_length(secret_hash) = 32),
  scopes        text[] NOT NULL CHECK (cardinality(scopes) > 0),
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  revoked_at    timestamptz,
  CONSTRAINT credentials_max_lifetime CHECK (expires_at <= created_at + interval '90 days'),
  CONSTRAINT credentials_expires_after_created CHECK (expires_at > created_at)
);

CREATE TABLE audit_log (
  audit_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at       timestamptz NOT NULL DEFAULT now(),
  actor    text NOT NULL CHECK (actor <> ''),
  action   text NOT NULL CHECK (action <> ''),
  subject  text NOT NULL,
  checksum text
);
CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE ON audit_log
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();
