-- A remote key can move between groups. Keep the latest upstream identifier
-- on the key and resolve it within the channel, even for unpinned groups.
ALTER TABLE upmon_remote_keys
    ADD COLUMN group_stable_key TEXT NOT NULL DEFAULT '';
