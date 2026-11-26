-- 000051_restore_e2ee_passphrase.up.sql
-- T-P42-05（DES-20261124-01）：E2EE passphrase-only 恢复接入。
-- 000050 物理删除了 voice_rooms 的 e2ee 列；本迁移按 GORM 默认命名拼写真源
-- （e2_ee_passphrase_enabled / e2_ee_magic，与 model.go VoiceRoom 字段一致）加回两列。
-- 不恢复 e2_ee_enabled（旧全局/建房开关，新设计无此概念）与 e2_ee_keys 密钥表
-- （passphrase-only：服务端不存/不下发任何密钥本体）。
-- SQLite 开发库不跑版本化迁移，靠 GORM AutoMigrate 按模型自动补列。

ALTER TABLE voice_rooms ADD COLUMN IF NOT EXISTS e2_ee_passphrase_enabled BOOLEAN DEFAULT false;
ALTER TABLE voice_rooms ADD COLUMN IF NOT EXISTS e2_ee_magic TEXT DEFAULT '';
