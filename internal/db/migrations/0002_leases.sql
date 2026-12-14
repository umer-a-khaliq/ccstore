-- Leases: short-lived, self-expiring locks. kind 'session' gives one machine
-- the right to continue a conversation; kind 'file' guards a single edit.
-- holder_session is the Claude Code session id that holds the lease.
CREATE TABLE leases (
    store_id       bigint NOT NULL REFERENCES stores(id) ON DELETE CASCADE,
    kind           text NOT NULL CHECK (kind IN ('session', 'file')),
    key            text NOT NULL,
    holder_session text NOT NULL,
    holder_user    bigint REFERENCES users(id) ON DELETE CASCADE,
    machine        text NOT NULL,
    acquired_at    timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    PRIMARY KEY (store_id, kind, key)
);
CREATE INDEX leases_holder ON leases (store_id, holder_session);

GRANT SELECT, INSERT, UPDATE, DELETE ON leases TO ccstore_app;
ALTER TABLE leases ENABLE ROW LEVEL SECURITY;
ALTER TABLE leases FORCE ROW LEVEL SECURITY;
CREATE POLICY le_read  ON leases FOR SELECT USING (ccstore_can_read(store_id));
CREATE POLICY le_write ON leases FOR ALL USING (ccstore_can_write(store_id)) WITH CHECK (ccstore_can_write(store_id));
