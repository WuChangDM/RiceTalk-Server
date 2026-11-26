-- 000051_restore_e2ee_passphrase.down.sql
-- 回滚 000051：删除恢复的两列（列内数据为 magic blob，回滚即弃置——口令房需重新设置口令）。

ALTER TABLE voice_rooms DROP COLUMN IF EXISTS e2_ee_passphrase_enabled;
ALTER TABLE voice_rooms DROP COLUMN IF EXISTS e2_ee_magic;
