-- Remove obsolete data.
DROP TABLE IF EXISTS poison_blocked_egress;
DELETE FROM settings WHERE key LIKE 'poison_guard_%';
UPDATE accounts
SET extra = extra - 'poison_guard_restore_epoch' - 'poison_guard_shared_generation'
WHERE extra ?| array['poison_guard_restore_epoch','poison_guard_shared_generation'];
