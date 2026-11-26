BEGIN;

-- 000050 回滚：还原 E2EE 遗留表与 voice_rooms 四列（T-AUD-04）。
--
-- 口径（对照 000001 baseline 建表段、000018/000043 加列迁移、000005 唯一索引最终形态、000046 改名口径）：
--   * 密钥表按 000046 改名后的规范名 e2_ee_keys 重建（GORM 命名策略对模型名
--     的推导名，行数据不可恢复——本迁移 up 删除的是已下线功能的孤儿数据，无回滚值）；
--     随后按 000046 down 的反向口径：若表仍在规范名上而库中无旧名，则 RENAME 回
--     e2ee_keys，衔接「未跑 000046 的旧库」的时间线（000046 down 会再做反向改名）。
--   * voice_rooms 四列按 PG 版本化迁移时间线还原（up 前的真实形态是「一名 + 三 GORM 名」并存）：
--     e2ee_enabled              —— 000001 baseline 手写 DDL（BOOLEAN DEFAULT FALSE）；
--     e2_ee_enabled             —— 000018 版本化迁移（GORM 对齐名，BOOLEAN DEFAULT false）；
--     e2_ee_passphrase_enabled  —— 000043 版本化迁移（BOOLEAN DEFAULT false）；
--     e2_ee_magic               —— 000043 版本化迁移（TEXT DEFAULT ''）。
--   * SQLite 已知限制同 up 头注释：SQLite 部署不跑版本化迁移，本回滚对其不生效。

-- ── 1) 重建密钥表（000001 baseline 四列 + 000005 后的 room_id 唯一索引）──
CREATE TABLE IF NOT EXISTS e2_ee_keys (
    id          VARCHAR(64) PRIMARY KEY,
    room_id     VARCHAR(64) NOT NULL,
    key_bytes   VARCHAR(512) NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_e2_ee_keys_room_id ON e2_ee_keys (room_id);

-- 衔接 000046 的时间线：规范名表若为本次回滚新建（此前已被 up 删除）且旧名不存在，
-- 改回 e2ee_keys，让 000046 down 的反向改名有对象可改。
DO $$
BEGIN
    IF to_regclass('public.e2ee_keys') IS NULL
       AND to_regclass('public.e2_ee_keys') IS NOT NULL THEN
        ALTER TABLE IF EXISTS e2_ee_keys RENAME TO e2ee_keys;
        IF to_regclass('public.idx_e2_ee_keys_room_id') IS NOT NULL THEN
            ALTER INDEX IF EXISTS idx_e2_ee_keys_room_id RENAME TO idx_e2ee_keys_room_id;
        END IF;
    END IF;
END;
$$;

-- ── 2) 还原 voice_rooms 四列（按 PG 版本化迁移时间线的历史口径，非 AutoMigrate 拼法）──
-- e2ee_enabled：000001 baseline 手写 DDL 原名；e2_ee_enabled：000018 原名；
-- e2_ee_passphrase_enabled / e2_ee_magic：000043 原列名（头注释明示 GORM 对齐名）。
-- 回滚目标是「回到 up 之前的状态」：PG 库 up 前是这四名并存；SQLite 不跑迁移，不受影响。
ALTER TABLE IF EXISTS voice_rooms ADD COLUMN IF NOT EXISTS e2ee_enabled BOOLEAN DEFAULT FALSE;
ALTER TABLE IF EXISTS voice_rooms ADD COLUMN IF NOT EXISTS e2_ee_enabled BOOLEAN DEFAULT false;
ALTER TABLE IF EXISTS voice_rooms ADD COLUMN IF NOT EXISTS e2_ee_passphrase_enabled BOOLEAN DEFAULT false;
ALTER TABLE IF EXISTS voice_rooms ADD COLUMN IF NOT EXISTS e2_ee_magic TEXT DEFAULT '';

COMMIT;
