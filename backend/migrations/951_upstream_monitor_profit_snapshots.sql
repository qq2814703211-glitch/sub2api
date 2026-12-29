-- Both views are published atomically. The history endpoint reads only point,
-- without detoasting hundreds of channel/group/key breakdowns per chart.
CREATE TABLE upmon_profit_snapshots (
    business_day DATE NOT NULL,
    day_start TIMESTAMPTZ NOT NULL,
    day_end TIMESTAMPTZ NOT NULL,
    closed BOOLEAN NOT NULL,
    usage_revision BIGINT NOT NULL,
    assignment_version TEXT NOT NULL,
    dimensions_version TEXT NOT NULL,
    costs_version TEXT NOT NULL,
    history_unavailable BOOLEAN NOT NULL,
    usage_at TIMESTAMPTZ NOT NULL,
    snapshot_at TIMESTAMPTZ NOT NULL,
    spends JSONB NOT NULL,
    report JSONB NOT NULL,
    point JSONB NOT NULL,
    PRIMARY KEY (business_day, day_start, day_end),
    CHECK (day_end > day_start)
);

-- Revisions are independent of the key rollup's retention window, timezone
-- and publication epoch. Only delayed writes create rows. A 15-minute UTC
-- bucket fits quarter-hour offsets and bounds the work for multi-day imports.
CREATE TABLE upmon_profit_usage_revisions (
    bucket TIMESTAMPTZ PRIMARY KEY,
    revision BIGINT NOT NULL
);

-- Reuse the existing statement transition tables and KEY SHARE acquired by
-- invalidate_key_usage_rollups_at. The hot gateway path needs no extra query
-- or counter update for on-time usage. The first closed-day reader waits for
-- pre-midnight writers before taking its repeatable-read snapshot.
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_insert()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    affected_at TIMESTAMPTZ;
    cutoff TIMESTAMPTZ;
BEGIN
    SELECT MIN(created_at) INTO affected_at FROM inserted_usage_logs;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at);
        cutoff := date_bin('15 minutes', clock_timestamp(), TIMESTAMPTZ '2000-01-01 00:00:00+00');
        IF affected_at < cutoff THEN
            INSERT INTO upmon_profit_usage_revisions (bucket, revision)
            SELECT DISTINCT date_bin('15 minutes', created_at, TIMESTAMPTZ '2000-01-01 00:00:00+00'), 1
            FROM (
                SELECT created_at FROM inserted_usage_logs
            ) AS changed
            WHERE created_at < cutoff
            ORDER BY 1
            ON CONFLICT (bucket) DO UPDATE SET revision = upmon_profit_usage_revisions.revision + 1;
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_delete()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    affected_at TIMESTAMPTZ;
    cutoff TIMESTAMPTZ;
BEGIN
    SELECT MIN(created_at) INTO affected_at FROM deleted_usage_logs;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at);
        cutoff := date_bin('15 minutes', clock_timestamp(), TIMESTAMPTZ '2000-01-01 00:00:00+00');
        IF affected_at < cutoff THEN
            INSERT INTO upmon_profit_usage_revisions (bucket, revision)
            SELECT DISTINCT date_bin('15 minutes', created_at, TIMESTAMPTZ '2000-01-01 00:00:00+00'), 1
            FROM (
                SELECT created_at FROM deleted_usage_logs
            ) AS changed
            WHERE created_at < cutoff
            ORDER BY 1
            ON CONFLICT (bucket) DO UPDATE SET revision = upmon_profit_usage_revisions.revision + 1;
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_update()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    affected_at TIMESTAMPTZ;
    cutoff TIMESTAMPTZ;
BEGIN
    SELECT LEAST((SELECT MIN(created_at) FROM old_usage_logs),
                 (SELECT MIN(created_at) FROM new_usage_logs)) INTO affected_at;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at);
        cutoff := date_bin('15 minutes', clock_timestamp(), TIMESTAMPTZ '2000-01-01 00:00:00+00');
        IF affected_at < cutoff THEN
            INSERT INTO upmon_profit_usage_revisions (bucket, revision)
            SELECT DISTINCT date_bin('15 minutes', created_at, TIMESTAMPTZ '2000-01-01 00:00:00+00'), 1
            FROM (
                SELECT created_at FROM old_usage_logs
                UNION ALL
                SELECT created_at FROM new_usage_logs
            ) AS changed
            WHERE created_at < cutoff
            ORDER BY 1
            ON CONFLICT (bucket) DO UPDATE SET revision = upmon_profit_usage_revisions.revision + 1;
        END IF;
    END IF;
    RETURN NULL;
END;
$$;
