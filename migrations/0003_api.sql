-- Phase 6: control-plane drafts and simulations, credential identity and
-- change notifications (docs/phases/phase-6.md §1, §6).

-- Drafts are stored as given; every editor is recorded for four-eyes.
CREATE TABLE drafts (
  draft_id   text PRIMARY KEY CHECK (draft_id ~ '^d_[0-9A-Z]{26}$'),
  kind       text NOT NULL CHECK (kind IN ('rules', 'catalog')),
  document   bytea NOT NULL CHECK (octet_length(document) <= 1048576),
  checksum   text NOT NULL CHECK (checksum ~ '^sha256:[0-9a-f]{64}$'),
  created_by text NOT NULL CHECK (created_by <> ''),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE draft_editors (
  draft_id text NOT NULL REFERENCES drafts,
  editor   text NOT NULL CHECK (editor <> ''),
  PRIMARY KEY (draft_id, editor)
);

-- A simulation belongs to one exact document (checksum); publish requires
-- one for the draft's current checksum with an error rate within the gate.
CREATE TABLE simulations (
  simulation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  draft_id      text NOT NULL REFERENCES drafts,
  checksum      text NOT NULL CHECK (checksum ~ '^sha256:[0-9a-f]{64}$'),
  carts         int NOT NULL CHECK (carts > 0),
  budget_errors int NOT NULL CHECK (budget_errors >= 0 AND budget_errors <= carts),
  result        jsonb NOT NULL,
  created_by    text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX simulations_by_draft ON simulations (draft_id, checksum);
CREATE TRIGGER simulations_append_only BEFORE UPDATE OR DELETE ON simulations
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

-- A credential's identity is its service name, stable across rotation;
-- the credential ID only authenticates.
ALTER TABLE credentials ADD COLUMN service text NOT NULL CHECK (service ~ '^[a-z0-9][a-z0-9._-]{0,62}$');
CREATE INDEX credentials_by_service ON credentials (service);

-- Gateways cache credentials; any change is pushed to them.
CREATE FUNCTION p3_credentials_notify() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_notify('credentials_changed', NEW.kid);
  RETURN NULL;
END $$;
CREATE TRIGGER credentials_changed AFTER INSERT OR UPDATE ON credentials
  FOR EACH ROW EXECUTE FUNCTION p3_credentials_notify();
