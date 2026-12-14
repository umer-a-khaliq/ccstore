-- A lease belongs to the token that took it, not to the machine name the
-- client reports: two users (or two accounts on one PC) can share a machine
-- name and, after resuming the same conversation, a session id. Leases are
-- short-lived, so existing ones are simply dropped.
DELETE FROM leases;
ALTER TABLE leases ADD COLUMN holder_token bigint NOT NULL REFERENCES tokens(id) ON DELETE CASCADE;
