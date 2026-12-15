CREATE TABLE channel_monitor_v3_probe_identity (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    user_id BIGINT UNIQUE REFERENCES users(id) ON DELETE SET NULL
);

INSERT INTO channel_monitor_v3_probe_identity (id) VALUES (1);

CREATE TABLE channel_monitor_v3_probe_keys (
    group_id BIGINT PRIMARY KEY REFERENCES groups(id) ON DELETE CASCADE,
    api_key_id BIGINT NOT NULL UNIQUE REFERENCES api_keys(id) ON DELETE CASCADE
);
