BEGIN;

-- 000050：E2EE 遗留物理清理（2.3.0，T-AUD-04）。
--
-- 背景：E2EE（端到端加密）已于 2.2.0 整体下线——HTTP API（/voice/e2ee/*）与全部读写
-- 代码路径已删，模型 E2EEKey 与 VoiceRoom 三个 Deprecated 字段按设计文档 §7.1-E
-- 「保留至 2.3.0 物理清理」的挂账约定，随本迁移一并移除：
--   * 表  e2_ee_keys（历史名 e2ee_keys，000046 已原地改名）
--   * 列  voice_rooms.e2ee_enabled / e2ee_passphrase_enabled / e2ee_magic
--
-- 【SQLite 已知限制，务必知悉】GORM AutoMigrate 只加列/建表，从不 DROP 列/表；
-- 且 SQLite 部署不执行版本化迁移（见 internal/database/database.go）。因此本迁移
-- 对 SQLite 部署不生效——删掉 Go 模型字段后，SQLite 库里的 e2ee_* 列与密钥表会
-- **物理残留**（无代码读写，仅为无害的孤儿数据）。PG 部署由本迁移彻底清理；
-- SQLite 部署如需清理请重库或人工执行等价 DROP（列名见上）。
--
-- PG 守卫口径（同 000046）：
--   1. 表名双兜底——已跑 000046 的库表已改名 e2_ee_keys；未跑到 000046 的旧库
--      仍叫 e2ee_keys。两名分别 to_regclass 判存后再删，互不依赖执行顺序。
--   2. voice_rooms 三列存在「同名异拼」史（本表历史缺陷与 000046 改表名同类）：
--      * e2ee_enabled          —— 000001 baseline 手写 DDL（未对齐 GORM）
--      * e2_ee_enabled         —— GORM NamingStrategy 对 E2EEEnabled 的推导名
--                                 （SQLite/AutoMigrate 部署按此名建列；PG 库无此列）
--      * e2_ee_passphrase_enabled / e2_ee_magic —— 000043 版本化迁移（已对齐 GORM）
--      * e2ee_passphrase_enabled / e2ee_magic   —— 防御性兜底拼法（部分库若曾被
--                                 人工按 baseline 风格补列则为此名）
--      故每列按两种拼法各发一条 DROP COLUMN IF EXISTS：存在才删、不存在空转，任何
--      存量形态（PG 手写 / AutoMigrate / 人工补列）都被覆盖，不因拼法差异漏删。
--   3. 本迁移只删「已下线功能」的对象；若线上还有自建副本依赖这些列名，请先自行迁移。

-- ── 1) 密钥表：e2_ee_keys（000046 改名后）与 e2ee_keys（000001 旧名）双兜底 ──
DO $$
BEGIN
    IF to_regclass('public.e2_ee_keys') IS NOT NULL THEN
        DROP TABLE IF EXISTS e2_ee_keys;
    END IF;
    IF to_regclass('public.e2ee_keys') IS NOT NULL THEN
        DROP TABLE IF EXISTS e2ee_keys;
    END IF;
END;
$$;

-- ── 2) voice_rooms 三个遗留列（每列双拼法兜底，见头注释口径 2）──
ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS e2ee_enabled;
ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS e2_ee_enabled;
ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS e2_ee_passphrase_enabled;
ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS e2ee_passphrase_enabled;
ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS e2_ee_magic;
ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS e2ee_magic;

COMMIT;
