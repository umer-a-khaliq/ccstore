-- ccstore schema v1. Stores are the isolation unit: a personal store per user
-- now, team stores later. Every data table carries store_id and is guarded by
-- row-level security keyed on the members table.

CREATE TABLE users (
    id         bigserial PRIMARY KEY,
    name       text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE tokens (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    machine    text NOT NULL,
    hash       bytea NOT NULL UNIQUE,
    revoked    boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used  timestamptz
);

CREATE TABLE stores (
    id         bigserial PRIMARY KEY,
    name       text NOT NULL UNIQUE,
    kind       text NOT NULL CHECK (kind IN ('personal', 'team')),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE members (
    store_id bigint NOT NULL REFERENCES stores(id) ON DELETE CASCADE,
    user_id  bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role     text NOT NULL CHECK (role IN ('reader', 'writer', 'admin')),
    PRIMARY KEY (store_id, user_id)
);

CREATE TABLE files (
    store_id   bigint NOT NULL REFERENCES stores(id) ON DELETE CASCADE,
    path       text NOT NULL,
    scope      text NOT NULL DEFAULT 'global',
    version    bigint NOT NULL,
    sha256     text NOT NULL,
    content    bytea NOT NULL,
    deleted    boolean NOT NULL DEFAULT false,
    updated_by bigint REFERENCES users(id) ON DELETE SET NULL,
    machine    text,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (store_id, path, scope)
);

-- Older versions, kept so clients can 3-way merge against their base.
CREATE TABLE file_versions (
    store_id   bigint NOT NULL REFERENCES stores(id) ON DELETE CASCADE,
    path       text NOT NULL,
    scope      text NOT NULL,
    version    bigint NOT NULL,
    sha256     text NOT NULL,
    content    bytea NOT NULL,
    deleted    boolean NOT NULL DEFAULT false,
    updated_by bigint REFERENCES users(id) ON DELETE SET NULL,
    machine    text,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (store_id, path, scope, version)
);

CREATE TABLE transcripts (
    store_id   bigint NOT NULL REFERENCES stores(id) ON DELETE CASCADE,
    session_id text NOT NULL,
    project_id text NOT NULL,
    line_count integer NOT NULL DEFAULT 0,
    last_sha   text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (store_id, session_id)
);

-- Transcripts are append-only JSONL. Lines are stored verbatim (text, not
-- jsonb) so their hashes survive the round trip.
CREATE TABLE transcript_lines (
    store_id   bigint NOT NULL,
    session_id text NOT NULL,
    seq        integer NOT NULL,
    sha256     text NOT NULL,
    line       text NOT NULL,
    PRIMARY KEY (store_id, session_id, seq),
    FOREIGN KEY (store_id, session_id) REFERENCES transcripts(store_id, session_id) ON DELETE CASCADE
);

CREATE TABLE projects (
    store_id   bigint NOT NULL REFERENCES stores(id) ON DELETE CASCADE,
    project_id text NOT NULL,
    machine    text NOT NULL,
    local_dir  text NOT NULL,
    PRIMARY KEY (store_id, project_id, machine)
);

-- The server runs every request as ccstore_app with app.user_id set, so the
-- policies below apply even when it connects as a superuser.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'ccstore_app') THEN
        CREATE ROLE ccstore_app NOLOGIN;
    END IF;
END
$$;
GRANT ccstore_app TO CURRENT_USER;

CREATE FUNCTION ccstore_uid() RETURNS bigint
    LANGUAGE sql STABLE
    AS $$ SELECT NULLIF(current_setting('app.user_id', true), '')::bigint $$;

CREATE FUNCTION ccstore_can_read(sid bigint) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$ SELECT EXISTS (SELECT 1 FROM members m WHERE m.store_id = sid AND m.user_id = ccstore_uid()) $$;

CREATE FUNCTION ccstore_can_write(sid bigint) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$ SELECT EXISTS (SELECT 1 FROM members m WHERE m.store_id = sid AND m.user_id = ccstore_uid()
                         AND m.role IN ('writer', 'admin')) $$;

GRANT SELECT ON users, stores, members TO ccstore_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON files, file_versions, transcripts, transcript_lines, projects TO ccstore_app;
GRANT EXECUTE ON FUNCTION ccstore_uid(), ccstore_can_read(bigint), ccstore_can_write(bigint) TO ccstore_app;

ALTER TABLE files            ENABLE ROW LEVEL SECURITY;
ALTER TABLE file_versions    ENABLE ROW LEVEL SECURITY;
ALTER TABLE transcripts      ENABLE ROW LEVEL SECURITY;
ALTER TABLE transcript_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE projects         ENABLE ROW LEVEL SECURITY;
ALTER TABLE files            FORCE ROW LEVEL SECURITY;
ALTER TABLE file_versions    FORCE ROW LEVEL SECURITY;
ALTER TABLE transcripts      FORCE ROW LEVEL SECURITY;
ALTER TABLE transcript_lines FORCE ROW LEVEL SECURITY;
ALTER TABLE projects         FORCE ROW LEVEL SECURITY;

CREATE POLICY files_read  ON files FOR SELECT USING (ccstore_can_read(store_id));
CREATE POLICY files_write ON files FOR ALL USING (ccstore_can_write(store_id)) WITH CHECK (ccstore_can_write(store_id));
CREATE POLICY fv_read     ON file_versions FOR SELECT USING (ccstore_can_read(store_id));
CREATE POLICY fv_write    ON file_versions FOR ALL USING (ccstore_can_write(store_id)) WITH CHECK (ccstore_can_write(store_id));
CREATE POLICY tr_read     ON transcripts FOR SELECT USING (ccstore_can_read(store_id));
CREATE POLICY tr_write    ON transcripts FOR ALL USING (ccstore_can_write(store_id)) WITH CHECK (ccstore_can_write(store_id));
CREATE POLICY tl_read     ON transcript_lines FOR SELECT USING (ccstore_can_read(store_id));
CREATE POLICY tl_write    ON transcript_lines FOR ALL USING (ccstore_can_write(store_id)) WITH CHECK (ccstore_can_write(store_id));
CREATE POLICY pr_read     ON projects FOR SELECT USING (ccstore_can_read(store_id));
CREATE POLICY pr_write    ON projects FOR ALL USING (ccstore_can_write(store_id)) WITH CHECK (ccstore_can_write(store_id));
