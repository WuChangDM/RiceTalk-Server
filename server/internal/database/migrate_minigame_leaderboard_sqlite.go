package database

import (
	"fmt"

	"gorm.io/gorm"
)

// minigameLeaderboardUniqueIndexName 是 minigame_leaderboards 上 (game_type, user_id)
// 唯一索引的名字（1.9.6-E1 / LB-1）。
const minigameLeaderboardUniqueIndexName = "idx_minigame_leaderboard_game_user"

// minigameLeaderboardUniqueIndexDropStatement 是上面索引的**回滚（down）说法**：
// 唯一索引只由本文件的 CREATE INDEX 建立，因此 DROP INDEX IF EXISTS 即可完整回滚。
// 生产（PostgreSQL）侧的等价约束来自版本化迁移 migrations/000024，不经此处。
const minigameLeaderboardUniqueIndexDropStatement = "DROP INDEX IF EXISTS " + minigameLeaderboardUniqueIndexName

// minigameAscScoreGameTypes 是「越小越好」（ScoreOrder=asc）的游戏类型白名单。
//
// 榜单方向由 features/minigames 的 defaultGames 定义（handler.go 中 chess-local /
// xiangqi-local 为「最短用时(秒)」），database 包不能反向依赖 features 包，故这里
// 只保留去重时需要的最小副本。新增 asc 游戏时必须同步本清单，否则该游戏的重复行
// 会按「越大越好」保留较大值（下一次战绩更新仍会通过条件更新自动纠正，不会永久错）。
var minigameAscScoreGameTypes = []string{"chess-local", "xiangqi-local"}

// migrateMinigameLeaderboardUniqueIndexSQLite 在 SQLite 上为 minigame_leaderboards
// 补 (game_type, user_id) 唯一索引（LB-1）。
//
// Why this exists: 版本化 SQL 迁移只在 PostgreSQL 上执行（见 migrate_versioned.go），
// SQLite（开发/测试）依赖 GORM AutoMigrate，而模型上**不能**直接加 uniqueIndex 标签
// ——既有开发库里已经存在重复行，AutoMigrate 建唯一索引会直接失败，导致服务启动
// 即退出。因此顺序必须是：AutoMigrate 建表 → 本函数先去重 → 再建唯一索引。
//
// 去重口径（1.9.6-E1）：每组 (game_type, user_id) 保留「最好」的一行——
//   - desc 游戏（越大越好，绝大多数）：best_score DESC, updated_at DESC, id ASC
//   - asc  游戏（最短用时）：         best_score ASC, updated_at DESC, id ASC
//
// 失败（去重语句或建索引）必须上抛：吞掉会留下「无唯一索引 + 重复行」，下次启动
// 依旧会丢成绩，属于静默降级，违反 AGENTS.md 规则 1。
func migrateMinigameLeaderboardUniqueIndexSQLite(db *gorm.DB) error {
	if db.Dialector.Name() != "sqlite" {
		// PostgreSQL 的唯一约束由 migrations/000024 负责，不重复建。
		return nil
	}

	var tableExists int64
	if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='minigame_leaderboards'").
		Scan(&tableExists).Error; err != nil {
		return fmt.Errorf("check minigame_leaderboards existence: %w", err)
	}
	if tableExists == 0 {
		// 表还没建（首次启动且 AutoMigrate 被跳过）：交给下一次启动处理。
		return nil
	}

	if err := dedupeMinigameLeaderboardSQLite(db); err != nil {
		return err
	}

	stmt := "CREATE UNIQUE INDEX IF NOT EXISTS " + minigameLeaderboardUniqueIndexName +
		" ON minigame_leaderboards (game_type, user_id)"
	if err := db.Exec(stmt).Error; err != nil {
		return fmt.Errorf("create %s: %w", minigameLeaderboardUniqueIndexName, err)
	}
	return nil
}

// dedupeMinigameLeaderboardSQLite 按榜单方向删掉每组 (game_type, user_id) 的
// 非最优重复行。用窗口函数一次扫完，避免逐组查询（也避免把整表读进内存）。
func dedupeMinigameLeaderboardSQLite(db *gorm.DB) error {
	ascArgs := make([]any, 0, len(minigameAscScoreGameTypes))
	for _, gameType := range minigameAscScoreGameTypes {
		ascArgs = append(ascArgs, gameType)
	}
	placeholders := ""
	for i := range ascArgs {
		if i > 0 {
			placeholders += ", "
		}
		placeholders += "?"
	}

	descStmt := "DELETE FROM minigame_leaderboards WHERE id IN (" +
		"SELECT id FROM (" +
		"SELECT id, ROW_NUMBER() OVER (" +
		"PARTITION BY game_type, user_id ORDER BY best_score DESC, updated_at DESC, id ASC" +
		") AS rn FROM minigame_leaderboards WHERE game_type NOT IN (" + placeholders + ")" +
		") ranked WHERE ranked.rn > 1)"
	if err := db.Exec(descStmt, ascArgs...).Error; err != nil {
		return fmt.Errorf("dedupe minigame_leaderboards (desc games): %w", err)
	}

	ascStmt := "DELETE FROM minigame_leaderboards WHERE id IN (" +
		"SELECT id FROM (" +
		"SELECT id, ROW_NUMBER() OVER (" +
		"PARTITION BY game_type, user_id ORDER BY best_score ASC, updated_at DESC, id ASC" +
		") AS rn FROM minigame_leaderboards WHERE game_type IN (" + placeholders + ")" +
		") ranked WHERE ranked.rn > 1)"
	if err := db.Exec(ascStmt, ascArgs...).Error; err != nil {
		return fmt.Errorf("dedupe minigame_leaderboards (asc games): %w", err)
	}
	return nil
}
