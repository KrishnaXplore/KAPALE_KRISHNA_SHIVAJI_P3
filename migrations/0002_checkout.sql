-- Phase 5: checkout, claims and refunds (docs/database.md §1, §3, §4).

-- Customer limits are trailing windows over claim times, so they come from
-- the append-only events; the single-row summary could not answer them.
-- It never held data (nothing wrote it before Phase 5).
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM redemptions) THEN
    RAISE EXCEPTION 'p3: redemptions holds rows; migrate them to redemption_events first';
  END IF;
END $$;
DROP TABLE redemptions;

ALTER TABLE redemption_events
  ADD CONSTRAINT redemption_events_one_claim_per_key UNIQUE (order_id, limit_key);
CREATE INDEX redemption_events_history ON redemption_events (customer_id, limit_key, redeemed_at);

-- Segments are customer facts rules can test (customer.segment).
ALTER TABLE customers ADD COLUMN segments text[] NOT NULL DEFAULT '{}';

-- Who redeemed and who refunded (authorisation and retries return the
-- existing order only to its redeeming principal).
ALTER TABLE orders ADD COLUMN principal_id text NOT NULL CHECK (principal_id <> '');
ALTER TABLE orders ADD COLUMN redeemed_at timestamptz NOT NULL;
ALTER TABLE refunds ADD COLUMN principal_id text NOT NULL CHECK (principal_id <> '');

-- Applied rules with their application counts, for the checkout comparison
-- (total, applied rules and counts, per-unit allocations).
ALTER TABLE quotes ADD COLUMN applied jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(applied) = 'array');

-- Orders, units and refunds are write-once.
CREATE TRIGGER orders_immutable BEFORE UPDATE OR DELETE ON orders
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();
CREATE TRIGGER order_units_immutable BEFORE UPDATE OR DELETE ON order_units
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();
CREATE TRIGGER refunds_immutable BEFORE UPDATE OR DELETE ON refunds
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();
CREATE TRIGGER refund_units_immutable BEFORE UPDATE OR DELETE ON refund_units
  FOR EACH ROW EXECUTE FUNCTION p3_reject_change();

-- Stored responses are returned byte for byte to retries; jsonb would
-- reorder keys and change spacing.
ALTER TABLE operations ALTER COLUMN response TYPE text USING response::text;
