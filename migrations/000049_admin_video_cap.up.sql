BEGIN;

-- ── T-P3C-02：房间级视频码率上限与来源策略（P3-c 服务端媒体治理） ──────────
-- admin_configs 增三列：
--   video_max_bitrate_kbps  房间级视频码率上限（kbps，0=不限，默认 6000，
--                           对齐 P3 设计「常态 3–6M」口径）
--   video_cap_enforced      超限是否执行降层动作（默认 true；false=只记录不执行）
--   video_source_policy     来源策略 screen_first/game_first/coexist（默认 coexist）
-- SQLite 开发环境由 AutoMigrate 覆盖；本迁移供生产 PostgreSQL 使用。

ALTER TABLE admin_configs ADD COLUMN IF NOT EXISTS video_max_bitrate_kbps INTEGER NOT NULL DEFAULT 6000;
ALTER TABLE admin_configs ADD COLUMN IF NOT EXISTS video_cap_enforced BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE admin_configs ADD COLUMN IF NOT EXISTS video_source_policy VARCHAR(16) NOT NULL DEFAULT 'coexist';

COMMIT;
