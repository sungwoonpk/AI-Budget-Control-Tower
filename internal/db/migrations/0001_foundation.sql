-- Foundation: organizations, org units, members, roles, seats, sign-in state, and the audit log.
--
-- Every table that holds an organization's data carries org_id and is protected by row level security: a query only
-- sees rows of the organization named in the session setting app.org_id, set by db.InOrg. The application runs as the
-- role tower_app, which is not a superuser, so the policies bind it even if a query forgets a WHERE clause.

DO $$
BEGIN
    CREATE ROLE tower_app NOLOGIN;
EXCEPTION
    WHEN duplicate_object THEN NULL;
    WHEN unique_violation THEN NULL;
END
$$;

DO $$
BEGIN
    EXECUTE format('GRANT tower_app TO %I', current_user);
END
$$;

CREATE FUNCTION current_org() RETURNS uuid
    LANGUAGE sql STABLE
AS $$ SELECT NULLIF(current_setting('app.org_id', true), '')::uuid $$;

-- Organizations ----------------------------------------------------------------------------------------------------

CREATE TABLE organizations (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug       text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
    name       text NOT NULL CHECK (length(btrim(name)) > 0),
    currency   text NOT NULL DEFAULT 'USD' CHECK (currency ~ '^[A-Z]{3}$'),
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Org units: the company tree ---------------------------------------------------------------------------------------

CREATE TABLE org_units (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id      uuid NOT NULL REFERENCES organizations (id),
    parent_id   uuid,
    name        text NOT NULL CHECK (length(btrim(name)) > 0),
    kind        text NOT NULL DEFAULT 'team' CHECK (kind IN ('company', 'division', 'department', 'team')),
    cost_center text CHECK (cost_center IS NULL OR length(btrim(cost_center)) > 0),
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, id),
    -- A parent must belong to the same organization.
    FOREIGN KEY (org_id, parent_id) REFERENCES org_units (org_id, id),
    CHECK (parent_id IS DISTINCT FROM id)
);

-- One root per organization, and sibling names are unique.
CREATE UNIQUE INDEX org_units_one_root ON org_units (org_id) WHERE parent_id IS NULL;
CREATE UNIQUE INDEX org_units_sibling_name ON org_units (org_id, parent_id, lower(name)) WHERE parent_id IS NOT NULL;

CREATE FUNCTION org_units_no_cycle() RETURNS trigger
    LANGUAGE plpgsql
AS $$
DECLARE
    cursor_id uuid := NEW.parent_id;
BEGIN
    WHILE cursor_id IS NOT NULL LOOP
        IF cursor_id = NEW.id THEN
            RAISE EXCEPTION 'org unit % cannot be moved under its own descendant', NEW.id
                USING ERRCODE = 'check_violation';
        END IF;
        SELECT parent_id INTO cursor_id FROM org_units WHERE org_id = NEW.org_id AND id = cursor_id;
    END LOOP;
    RETURN NEW;
END
$$;

CREATE TRIGGER org_units_no_cycle BEFORE UPDATE OF parent_id ON org_units
    FOR EACH ROW EXECUTE FUNCTION org_units_no_cycle();

-- Members ----------------------------------------------------------------------------------------------------------

CREATE TABLE members (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id      uuid NOT NULL REFERENCES organizations (id),
    email       text NOT NULL CHECK (email = lower(email) AND email ~ '^[^@\s]+@[^@\s]+$'),
    name        text NOT NULL CHECK (length(btrim(name)) > 0),
    unit_id     uuid NOT NULL,
    manager_id  uuid,
    status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
    external_id text,
    started_on  date,
    ended_on    date,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, id),
    UNIQUE (org_id, email),
    UNIQUE (org_id, external_id),
    FOREIGN KEY (org_id, unit_id) REFERENCES org_units (org_id, id),
    FOREIGN KEY (org_id, manager_id) REFERENCES members (org_id, id),
    CHECK (manager_id IS DISTINCT FROM id),
    CHECK (ended_on IS NULL OR started_on IS NULL OR ended_on >= started_on)
);

CREATE INDEX members_unit ON members (org_id, unit_id);

-- Role assignments --------------------------------------------------------------------------------------------------
-- Every member is a member. These are the extra roles. A scope limits a role to the subtree under one unit.
-- The owner is always organization-wide; a manager always has a scope.

CREATE TABLE role_assignments (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id        uuid NOT NULL REFERENCES organizations (id),
    member_id     uuid NOT NULL,
    role          text NOT NULL CHECK (role IN ('owner', 'finance', 'manager', 'admin')),
    scope_unit_id uuid,
    granted_by    uuid,
    created_at    timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id),
    FOREIGN KEY (org_id, scope_unit_id) REFERENCES org_units (org_id, id),
    FOREIGN KEY (org_id, granted_by) REFERENCES members (org_id, id),
    CHECK (role <> 'owner' OR scope_unit_id IS NULL),
    CHECK (role <> 'manager' OR scope_unit_id IS NOT NULL)
);

CREATE UNIQUE INDEX role_assignments_unique
    ON role_assignments (org_id, member_id, role, COALESCE(scope_unit_id, '00000000-0000-0000-0000-000000000000'::uuid));

-- Tools and seats ---------------------------------------------------------------------------------------------------

CREATE TABLE tools (
    id   text PRIMARY KEY CHECK (id ~ '^[a-z][a-z0-9_]*$'),
    name text NOT NULL
);

INSERT INTO tools (id, name) VALUES
    ('claude_code', 'Claude Code'),
    ('cursor', 'Cursor'),
    ('codex', 'Codex'),
    ('github_copilot', 'GitHub Copilot'),
    ('gemini_cli', 'Gemini CLI'),
    ('api_keys', 'API keys');

CREATE TABLE org_tools (
    org_id  uuid NOT NULL REFERENCES organizations (id),
    tool_id text NOT NULL REFERENCES tools (id),
    PRIMARY KEY (org_id, tool_id)
);

CREATE TABLE seats (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id             uuid NOT NULL REFERENCES organizations (id),
    member_id          uuid NOT NULL,
    tool_id            text NOT NULL,
    monthly_cost_cents integer NOT NULL CHECK (monthly_cost_cents >= 0),
    started_on         date NOT NULL,
    ended_on           date,
    CHECK (ended_on IS NULL OR ended_on >= started_on),
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id),
    FOREIGN KEY (org_id, tool_id) REFERENCES org_tools (org_id, tool_id)
);

-- A member holds at most one open seat per tool.
CREATE UNIQUE INDEX seats_one_open ON seats (org_id, member_id, tool_id) WHERE ended_on IS NULL;

-- Sign-in state -----------------------------------------------------------------------------------------------------
-- Only hashes of tokens are stored. A token a person holds is "<org id>.<secret>", so the server knows which
-- organization's rows to open before it can look the token up.

CREATE TABLE login_tokens (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id     uuid NOT NULL REFERENCES organizations (id),
    member_id  uuid NOT NULL,
    token_hash bytea NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id)
);

CREATE INDEX login_tokens_member ON login_tokens (org_id, member_id, created_at);

CREATE TABLE sessions (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id       uuid NOT NULL REFERENCES organizations (id),
    member_id    uuid NOT NULL,
    token_hash   bytea NOT NULL UNIQUE,
    csrf_token   text NOT NULL,
    auth_method  text NOT NULL CHECK (auth_method IN ('email', 'oidc')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz,
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id)
);

CREATE INDEX sessions_member ON sessions (org_id, member_id);

-- Audit log ---------------------------------------------------------------------------------------------------------
-- Append-only and hash-chained per organization. Each entry's hash covers the previous entry's hash and every field of
-- the entry, so changing or removing an old entry breaks every hash after it. audit_verify() finds the first break.
-- The trigger stops updates and deletes by the application. A superuser can disable a trigger, and the chain is what
-- then shows the change.

CREATE TABLE audit_log (
    org_id          uuid NOT NULL REFERENCES organizations (id),
    seq             bigint NOT NULL,
    at              timestamptz NOT NULL,
    actor_member_id uuid,
    actor_label     text,
    action          text NOT NULL CHECK (length(action) > 0),
    target_type     text NOT NULL,
    target_id       text NOT NULL,
    before_state    jsonb,
    after_state     jsonb,
    prev_hash       bytea NOT NULL,
    hash            bytea NOT NULL,
    PRIMARY KEY (org_id, seq),
    CHECK (actor_member_id IS NOT NULL OR actor_label IS NOT NULL)
);

CREATE FUNCTION audit_hash(
    p_prev bytea, p_org uuid, p_seq bigint, p_at timestamptz, p_actor uuid, p_label text,
    p_action text, p_target_type text, p_target_id text, p_before jsonb, p_after jsonb
) RETURNS bytea
    LANGUAGE sql IMMUTABLE
AS $$
    SELECT sha256(convert_to(concat_ws(E'\x1f',
        encode(p_prev, 'hex'), p_org::text, p_seq::text,
        floor(extract(epoch FROM p_at) * 1000000)::text,
        COALESCE(p_actor::text, ''), COALESCE(p_label, ''),
        p_action, p_target_type, p_target_id,
        COALESCE(p_before::text, ''), COALESCE(p_after::text, '')), 'UTF8'))
$$;

CREATE FUNCTION audit_append(
    p_org uuid, p_actor uuid, p_label text, p_action text, p_target_type text, p_target_id text,
    p_before jsonb, p_after jsonb
) RETURNS bigint
    LANGUAGE plpgsql
AS $$
DECLARE
    v_seq  bigint;
    v_prev bytea;
    v_at   timestamptz := clock_timestamp();
BEGIN
    IF p_org IS DISTINCT FROM current_org() THEN
        RAISE EXCEPTION 'audit entry for organization % outside its session', p_org USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- One writer per organization at a time keeps the chain linear.
    PERFORM pg_advisory_xact_lock(hashtextextended('audit:' || p_org::text, 0));
    SELECT seq, hash INTO v_seq, v_prev FROM audit_log WHERE org_id = p_org ORDER BY seq DESC LIMIT 1;
    IF v_seq IS NULL THEN
        v_seq := 0;
        v_prev := decode(repeat('00', 32), 'hex');
    END IF;
    v_seq := v_seq + 1;
    INSERT INTO audit_log (org_id, seq, at, actor_member_id, actor_label, action, target_type, target_id,
                           before_state, after_state, prev_hash, hash)
    VALUES (p_org, v_seq, v_at, p_actor, p_label, p_action, p_target_type, p_target_id, p_before, p_after, v_prev,
            audit_hash(v_prev, p_org, v_seq, v_at, p_actor, p_label, p_action, p_target_type, p_target_id,
                       p_before, p_after));
    RETURN v_seq;
END
$$;

-- Returns the sequence number of the first entry whose link or hash does not match, or NULL when the chain is intact.
CREATE FUNCTION audit_verify(p_org uuid) RETURNS bigint
    LANGUAGE plpgsql STABLE
AS $$
DECLARE
    r        audit_log;
    expected bytea := decode(repeat('00', 32), 'hex');
    n        bigint := 0;
BEGIN
    FOR r IN SELECT * FROM audit_log WHERE org_id = p_org ORDER BY seq LOOP
        n := n + 1;
        IF r.seq <> n OR r.prev_hash <> expected
           OR r.hash <> audit_hash(r.prev_hash, r.org_id, r.seq, r.at, r.actor_member_id, r.actor_label, r.action,
                                   r.target_type, r.target_id, r.before_state, r.after_state) THEN
            RETURN n;
        END IF;
        expected := r.hash;
    END LOOP;
    RETURN NULL;
END
$$;

CREATE FUNCTION audit_log_immutable() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'the audit log is append-only' USING ERRCODE = 'insufficient_privilege';
END
$$;

CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_immutable();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_immutable();

-- Row level security ------------------------------------------------------------------------------------------------

DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['org_units', 'members', 'role_assignments', 'org_tools', 'seats', 'login_tokens',
                             'sessions', 'audit_log']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('CREATE POLICY org_isolation ON %I USING (org_id = current_org()) WITH CHECK (org_id = current_org())', t);
    END LOOP;
END
$$;

-- Privileges of the application role ---------------------------------------------------------------------------------

GRANT USAGE ON SCHEMA public TO tower_app;
GRANT SELECT ON organizations, tools TO tower_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON org_units, members, role_assignments, org_tools, seats, login_tokens, sessions
    TO tower_app;
GRANT SELECT, INSERT ON audit_log TO tower_app;
GRANT EXECUTE ON FUNCTION current_org(), audit_hash(bytea, uuid, bigint, timestamptz, uuid, text, text, text, text, jsonb, jsonb),
    audit_append(uuid, uuid, text, text, text, text, jsonb, jsonb), audit_verify(uuid) TO tower_app;
