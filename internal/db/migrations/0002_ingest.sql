-- Milestone 2: ingest. Sources, the inbox, usage records, rollups, identity links, the unmatched queue and prices.

-- Which signal counts for tokens and cost -----------------------------------------------------------------------------
-- Coding agents report the same usage twice: once as an event per request, once as a metric. Counting both would
-- double every number, so each organization picks one per tool. Events carry more (a request id, the model and every
-- token kind on one record) and are the default.

ALTER TABLE org_tools
    ADD COLUMN usage_source text NOT NULL DEFAULT 'events' CHECK (usage_source IN ('events', 'metrics'));

-- Sources ------------------------------------------------------------------------------------------------------------
-- A source is one credential for one tool: the token a company puts in the agents' OTLP settings. Only a hash is kept.
-- The token a sender holds is "<org id>.<secret>", as for sign-in links, so the receiver knows which organization to open.

CREATE TABLE sources (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id           uuid NOT NULL REFERENCES organizations (id),
    tool_id          text NOT NULL,
    name             text NOT NULL CHECK (length(btrim(name)) > 0 AND length(name) <= 100),
    token_hash       bytea NOT NULL,
    token_hint       text NOT NULL,                  -- the last four characters of the secret, to tell tokens apart
    created_by       uuid,
    created_at       timestamptz NOT NULL DEFAULT now(),
    revoked_at       timestamptz,
    last_received_at timestamptz,                    -- the last export that was accepted
    last_problem_at  timestamptz,                    -- the last export that was refused or partly refused
    last_problem     text,
    UNIQUE (org_id, id),
    UNIQUE (org_id, token_hash),
    FOREIGN KEY (org_id, tool_id) REFERENCES org_tools (org_id, tool_id),
    FOREIGN KEY (org_id, created_by) REFERENCES members (org_id, id)
);

-- Inbox --------------------------------------------------------------------------------------------------------------
-- Every accepted fact lands here first, already stripped to the allow-list. The receiver only inserts; the processor
-- turns rows into usage records. The unique key is what makes a retried export harmless.

CREATE TABLE inbox (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    org_id       uuid NOT NULL REFERENCES organizations (id),
    source_id    uuid NOT NULL,
    record_id    text NOT NULL,
    received_at  timestamptz NOT NULL DEFAULT now(),
    fact         jsonb NOT NULL,
    processed_at timestamptz,
    outcome      text CHECK (outcome IN ('recorded', 'skipped', 'refused')),
    FOREIGN KEY (org_id, source_id) REFERENCES sources (org_id, id),
    UNIQUE (org_id, source_id, record_id),
    CHECK ((processed_at IS NULL) = (outcome IS NULL))
);

CREATE INDEX inbox_pending ON inbox (org_id, id) WHERE processed_at IS NULL;
CREATE INDEX inbox_processed ON inbox (org_id, processed_at) WHERE processed_at IS NOT NULL;

-- Prices -------------------------------------------------------------------------------------------------------------
-- Reference data, shared by all organizations and read-only for the application. Prices are per million tokens in
-- millionths of the currency unit. The seeded version is simulated: it is a demonstration of the mechanism, never a
-- claim about what a vendor charges.

CREATE TABLE price_versions (
    version        integer PRIMARY KEY,
    label          text NOT NULL,
    simulated      boolean NOT NULL,
    effective_from date NOT NULL
);

CREATE TABLE prices (
    version                integer NOT NULL REFERENCES price_versions (version),
    model                  text NOT NULL CHECK (model = lower(model)),
    input_micros_per_mtok  bigint NOT NULL CHECK (input_micros_per_mtok >= 0),
    output_micros_per_mtok bigint NOT NULL CHECK (output_micros_per_mtok >= 0),
    cache_read_micros_per_mtok  bigint NOT NULL CHECK (cache_read_micros_per_mtok >= 0),
    cache_write_micros_per_mtok bigint NOT NULL CHECK (cache_write_micros_per_mtok >= 0),
    PRIMARY KEY (version, model)
);

INSERT INTO price_versions (version, label, simulated, effective_from)
VALUES (1, 'Demo prices (simulated, not vendor prices)', true, DATE '2026-01-01');

-- Simulation rules: cache reads cost a tenth of input and cache writes 1.25 times input. Reasoning tokens are priced as
-- output. The numbers are made up so that models differ in a believable order.
INSERT INTO prices (version, model, input_micros_per_mtok, output_micros_per_mtok, cache_read_micros_per_mtok, cache_write_micros_per_mtok)
VALUES (1, 'claude-haiku-5-5', 1000000, 5000000, 100000, 1250000),
       (1, 'claude-sonnet-5-5', 3000000, 15000000, 300000, 3750000),
       (1, 'claude-opus-5-5', 5000000, 25000000, 500000, 6250000),
       (1, 'claude-fable-5-2', 10000000, 50000000, 1000000, 12500000),
       (1, 'gemini-2.5-pro', 1250000, 10000000, 125000, 1562500),
       (1, 'gemini-2.5-flash', 300000, 2500000, 30000, 375000);

-- Identities ---------------------------------------------------------------------------------------------------------
-- A source says who it is about with an email, an account id or a device id. The email of a member needs no link.
-- A link says "this account id is that member": it is how an identity without a member email gets matched, by an
-- administrator ("admin") or learned from a record that carried both an email and an account id ("auto").

CREATE TABLE identity_links (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id     uuid NOT NULL REFERENCES organizations (id),
    kind       text NOT NULL CHECK (kind IN ('email', 'account_uuid', 'device')),
    value      text NOT NULL CHECK (length(btrim(value)) > 0 AND length(value) <= 320),
    member_id  uuid NOT NULL,
    origin     text NOT NULL CHECK (origin IN ('auto', 'admin')),
    created_by uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, kind, value),
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id),
    FOREIGN KEY (org_id, created_by) REFERENCES members (org_id, id)
);

CREATE INDEX identity_links_member ON identity_links (org_id, member_id);

-- Identities that no member matched yet. Their usage stays in usage_records with member_id NULL, so it counts against
-- the organization, and moves to the member when the identity is mapped. Every record keeps its identity_key, so a
-- wrong mapping can be undone: the records go back to the queue.

CREATE TABLE unmatched_identities (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id       uuid NOT NULL REFERENCES organizations (id),
    identity_key text NOT NULL CHECK (identity_key ~ '^(email|account_uuid|device):.+'),
    status       text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'ignored')),
    first_seen   timestamptz NOT NULL,
    last_seen    timestamptz NOT NULL,
    UNIQUE (org_id, identity_key)
);

-- Usage records ------------------------------------------------------------------------------------------------------
-- One row per normalized fact. Partitioned by month so old months can be archived or dropped whole. A record holds
-- the measures its source reported and zero for the rest, so any sum over any set of records is meaningful.

CREATE TABLE usage_records (
    org_id             uuid NOT NULL REFERENCES organizations (id),
    occurred_at        timestamptz NOT NULL,
    source_id          uuid NOT NULL,
    record_id          text NOT NULL,
    tool_id            text NOT NULL,
    member_id          uuid,
    identity_key       text NOT NULL,                 -- the strongest handle the source gave; kept after matching
    model              text NOT NULL DEFAULT '',      -- normalized
    raw_model          text NOT NULL DEFAULT '',      -- as the vendor wrote it
    input_tokens       bigint NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens      bigint NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cache_read_tokens  bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    reasoning_tokens   bigint NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    requests           integer NOT NULL DEFAULT 0 CHECK (requests >= 0),
    errors             integer NOT NULL DEFAULT 0 CHECK (errors >= 0),
    retries_exhausted  integer NOT NULL DEFAULT 0 CHECK (retries_exhausted >= 0),
    sessions           integer NOT NULL DEFAULT 0 CHECK (sessions >= 0),
    lines_added        bigint NOT NULL DEFAULT 0 CHECK (lines_added >= 0),
    lines_removed      bigint NOT NULL DEFAULT 0 CHECK (lines_removed >= 0),
    commits            integer NOT NULL DEFAULT 0 CHECK (commits >= 0),
    pull_requests      integer NOT NULL DEFAULT 0 CHECK (pull_requests >= 0),
    edits_accepted     integer NOT NULL DEFAULT 0 CHECK (edits_accepted >= 0),
    edits_rejected     integer NOT NULL DEFAULT 0 CHECK (edits_rejected >= 0),
    active_ms          bigint NOT NULL DEFAULT 0 CHECK (active_ms >= 0),
    cost_micros        bigint CHECK (cost_micros >= 0),
    cost_basis         text CHECK (cost_basis IN ('estimated', 'billed')),
    price_version      integer REFERENCES price_versions (version),
    unpriced           boolean NOT NULL DEFAULT false, -- tokens were reported for a model without a price
    session_hash       text,
    PRIMARY KEY (org_id, source_id, record_id, occurred_at),
    FOREIGN KEY (org_id, source_id) REFERENCES sources (org_id, id),
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id),
    FOREIGN KEY (org_id, tool_id) REFERENCES org_tools (org_id, tool_id),
    CHECK (identity_key ~ '^(email|account_uuid|device):.+'),
    CHECK ((cost_micros IS NULL) = (cost_basis IS NULL))
) PARTITION BY RANGE (occurred_at);

CREATE INDEX usage_records_time ON usage_records (org_id, occurred_at);
CREATE INDEX usage_records_member ON usage_records (org_id, member_id, occurred_at) WHERE member_id IS NOT NULL;
CREATE INDEX usage_records_unmatched ON usage_records (org_id, identity_key) WHERE member_id IS NULL;

-- Creates the monthly partition that holds a timestamp. Partitions belong to the migration role; the application role
-- may only call this function, and may not touch a partition directly, so row level security on the parent is the
-- only way in. The range check stops a bad timestamp from creating a partition for the year 9999.
CREATE FUNCTION ensure_usage_partition(p_at timestamptz) RETURNS void
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = public, pg_temp
AS $$
DECLARE
    first_day date := date_trunc('month', p_at AT TIME ZONE 'UTC')::date;
    part      text := 'usage_records_' || to_char(first_day, 'YYYY_MM');
BEGIN
    IF p_at < TIMESTAMPTZ '2020-01-01 00:00:00+00' OR p_at > now() + interval '40 days' THEN
        RAISE EXCEPTION 'usage timestamp % is outside the range partitions are made for', p_at;
    END IF;
    IF to_regclass(part) IS NOT NULL THEN
        RETURN;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('ensure_usage_partition', 0));
    IF to_regclass(part) IS NOT NULL THEN
        RETURN;
    END IF;
    EXECUTE format('CREATE TABLE %I PARTITION OF usage_records FOR VALUES FROM (%L) TO (%L)', part,
                   to_char(first_day, 'YYYY-MM-DD') || ' 00:00:00+00',
                   to_char((first_day + interval '1 month')::date, 'YYYY-MM-DD') || ' 00:00:00+00');
END
$$;

REVOKE ALL ON FUNCTION ensure_usage_partition(timestamptz) FROM PUBLIC;

-- Rollups ------------------------------------------------------------------------------------------------------------
-- Derived and rebuildable from usage_records. The processor recomputes each hour it touched, then each day those
-- hours belong to, so a record that arrives late or moves to another member never leaves a stale number. Days are UTC;
-- an organization time zone is a later change. Unmatched usage has member_id NULL.

CREATE TABLE usage_hourly (
    org_id             uuid NOT NULL REFERENCES organizations (id),
    bucket             timestamptz NOT NULL,
    tool_id            text NOT NULL,
    model              text NOT NULL,
    member_id          uuid,
    records            integer NOT NULL,
    input_tokens       bigint NOT NULL,
    output_tokens      bigint NOT NULL,
    cache_read_tokens  bigint NOT NULL,
    cache_write_tokens bigint NOT NULL,
    reasoning_tokens   bigint NOT NULL,
    requests           integer NOT NULL,
    errors             integer NOT NULL,
    retries_exhausted  integer NOT NULL,
    sessions           integer NOT NULL,
    lines_added        bigint NOT NULL,
    lines_removed      bigint NOT NULL,
    commits            integer NOT NULL,
    pull_requests      integer NOT NULL,
    edits_accepted     integer NOT NULL,
    edits_rejected     integer NOT NULL,
    active_ms          bigint NOT NULL,
    cost_micros        bigint NOT NULL,
    unpriced_records   integer NOT NULL,
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id),
    CHECK (bucket AT TIME ZONE 'UTC' = date_trunc('hour', bucket AT TIME ZONE 'UTC'))
);

CREATE UNIQUE INDEX usage_hourly_key
    ON usage_hourly (org_id, bucket, tool_id, model, COALESCE(member_id, '00000000-0000-0000-0000-000000000000'::uuid));
CREATE INDEX usage_hourly_member ON usage_hourly (org_id, member_id, bucket);

CREATE TABLE usage_daily (
    org_id             uuid NOT NULL REFERENCES organizations (id),
    day                date NOT NULL,
    tool_id            text NOT NULL,
    model              text NOT NULL,
    member_id          uuid,
    records            integer NOT NULL,
    input_tokens       bigint NOT NULL,
    output_tokens      bigint NOT NULL,
    cache_read_tokens  bigint NOT NULL,
    cache_write_tokens bigint NOT NULL,
    reasoning_tokens   bigint NOT NULL,
    requests           integer NOT NULL,
    errors             integer NOT NULL,
    retries_exhausted  integer NOT NULL,
    sessions           integer NOT NULL,
    lines_added        bigint NOT NULL,
    lines_removed      bigint NOT NULL,
    commits            integer NOT NULL,
    pull_requests      integer NOT NULL,
    edits_accepted     integer NOT NULL,
    edits_rejected     integer NOT NULL,
    active_ms          bigint NOT NULL,
    cost_micros        bigint NOT NULL,
    unpriced_records   integer NOT NULL,
    FOREIGN KEY (org_id, member_id) REFERENCES members (org_id, id)
);

CREATE UNIQUE INDEX usage_daily_key
    ON usage_daily (org_id, day, tool_id, model, COALESCE(member_id, '00000000-0000-0000-0000-000000000000'::uuid));
CREATE INDEX usage_daily_member ON usage_daily (org_id, member_id, day);

-- Row level security -------------------------------------------------------------------------------------------------

DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['sources', 'inbox', 'identity_links', 'unmatched_identities', 'usage_records',
                             'usage_hourly', 'usage_daily']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('CREATE POLICY org_isolation ON %I USING (org_id = current_org()) WITH CHECK (org_id = current_org())', t);
    END LOOP;
END
$$;

-- Privileges of the application role ---------------------------------------------------------------------------------

GRANT SELECT ON price_versions, prices TO tower_app;
GRANT SELECT, INSERT, UPDATE ON sources TO tower_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON inbox, identity_links, unmatched_identities, usage_hourly, usage_daily TO tower_app;
-- Usage records are never edited, except to attach an identity to a member or take it back.
GRANT SELECT, INSERT ON usage_records TO tower_app;
GRANT UPDATE (member_id) ON usage_records TO tower_app;
GRANT EXECUTE ON FUNCTION ensure_usage_partition(timestamptz) TO tower_app;
