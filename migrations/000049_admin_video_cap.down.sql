BEGIN;

-- T-P3C-02 回滚：移除 admin_configs 媒体治理三列
ALTER TABLE admin_configs DROP COLUMN IF EXISTS video_max_bitrate_kbps;
ALTER TABLE admin_configs DROP COLUMN IF EXISTS video_cap_enforced;
ALTER TABLE admin_configs DROP COLUMN IF EXISTS video_source_policy;

COMMIT;
