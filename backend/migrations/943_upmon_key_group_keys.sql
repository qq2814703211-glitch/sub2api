-- NULL means the provider has not supplied a complete key listing yet.
-- An empty array is a verified list with no assigned groups.
ALTER TABLE upmon_channels ADD COLUMN IF NOT EXISTS key_group_keys TEXT[];
