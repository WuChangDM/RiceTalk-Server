package database

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"ridgericetalk/internal/model"
	"ridgericetalk/tests/testutil"
)

// newLeaderboardSQLiteDB 建一个真 SQLite 库并只迁移排行榜表。
// 手工管目录（不用 t.TempDir）：Windows 上句柄未关时 t.TempDir 清理会判失败。
func newLeaderboardSQLiteDB(t *testing.T) *gorm.DB {
	t.Helper()

	dir := filepath.Join(os.TempDir(), "lb1-"+time.Now().Format("20060102150405.000000000"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) }) // 句柄占用时忽略（尽力清理）

	appDB, err := New(filepath.Join(dir, "leaderboard.db"), testutil.TestLogger())
	if err != nil {
		t.Fatalf("open sqlite database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := appDB.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := appDB.AutoMigrate(&model.MinigameLeaderboard{}); err != nil {
		t.Fatalf("automigrate minigame_leaderboards: %v", err)
	}
	return appDB.DB
}

func insertLeaderboardRow(t *testing.T, db *gorm.DB, id, gameType, userID string, bestScore int64, updatedAt time.Time) {
	t.Helper()
	err := db.Exec(
		"INSERT INTO minigame_leaderboards (id, game_type, user_id, username, best_score, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, gameType, userID, userID, bestScore, updatedAt, updatedAt,
	).Error
	if err != nil {
		t.Fatalf("insert leaderboard row %s: %v", id, err)
	}
}

func countLeaderboardRows(t *testing.T, db *gorm.DB, gameType, userID string) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&model.MinigameLeaderboard{}).
		Where("game_type = ? AND user_id = ?", gameType, userID).
		Count(&n).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

func leaderboardIndexInfo(t *testing.T, db *gorm.DB) (found bool, unique int) {
	t.Helper()
	rows := []struct {
		Name   string `gorm:"column:name"`
		Unique int    `gorm:"column:unique"`
	}{}
	if err := db.Raw("PRAGMA index_list('minigame_leaderboards')").Scan(&rows).Error; err != nil {
		t.Fatalf("pragma index_list: %v", err)
	}
	for _, row := range rows {
		if row.Name == minigameLeaderboardUniqueIndexName {
			return true, row.Unique
		}
	}
	return false, 0
}

// LB-1: 既有开发库里的重复行必须先被清理，再建唯一索引；desc 游戏保留最高分。
func TestMigrateMinigameLeaderboardUniqueIndexDedupesDescGame(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	base := time.Now().UTC().Add(-time.Hour)
	insertLeaderboardRow(t, db, "lb-low", "gobang", "u1", 10, base)
	insertLeaderboardRow(t, db, "lb-high", "gobang", "u1", 30, base.Add(time.Minute))
	insertLeaderboardRow(t, db, "lb-mid", "gobang", "u1", 20, base.Add(2*time.Minute))
	insertLeaderboardRow(t, db, "lb-other", "gobang", "u2", 5, base)

	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("migrate unique index: %v", err)
	}

	if got := countLeaderboardRows(t, db, "gobang", "u1"); got != 1 {
		t.Fatalf("重复行去重后 u1 应只剩 1 行，实际 %d", got)
	}
	if got := countLeaderboardRows(t, db, "gobang", "u2"); got != 1 {
		t.Fatalf("无重复的 u2 应保留 1 行，实际 %d", got)
	}
	var best int64
	if err := db.Model(&model.MinigameLeaderboard{}).
		Where("game_type = ? AND user_id = ?", "gobang", "u1").
		Pluck("best_score", &best).Error; err != nil {
		t.Fatalf("read kept best score: %v", err)
	}
	if best != 30 {
		t.Fatalf("desc 游戏去重应保留最高分 30，实际 %d", best)
	}

	found, unique := leaderboardIndexInfo(t, db)
	if !found {
		t.Fatalf("迁移后应存在索引 %s", minigameLeaderboardUniqueIndexName)
	}
	if unique != 1 {
		t.Fatalf("索引 %s 应为 UNIQUE，实际 unique=%d", minigameLeaderboardUniqueIndexName, unique)
	}
}

// asc 游戏（最短用时）去重必须保留最小分，不能按「越大越好」留错行。
func TestMigrateMinigameLeaderboardUniqueIndexKeepsSmallestForAscGame(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	base := time.Now().UTC().Add(-time.Hour)
	insertLeaderboardRow(t, db, "lb-slow", "chess-local", "u1", 50, base)
	insertLeaderboardRow(t, db, "lb-fast", "chess-local", "u1", 20, base.Add(time.Minute))
	insertLeaderboardRow(t, db, "lb-mid", "chess-local", "u1", 35, base.Add(2*time.Minute))

	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("migrate unique index: %v", err)
	}

	if got := countLeaderboardRows(t, db, "chess-local", "u1"); got != 1 {
		t.Fatalf("asc 游戏重复行去重后应只剩 1 行，实际 %d", got)
	}
	var best int64
	if err := db.Model(&model.MinigameLeaderboard{}).
		Where("game_type = ? AND user_id = ?", "chess-local", "u1").
		Pluck("best_score", &best).Error; err != nil {
		t.Fatalf("read kept best score: %v", err)
	}
	if best != 20 {
		t.Fatalf("asc 游戏去重应保留最短用时 20，实际 %d", best)
	}
}

// 迁移必须幂等：重复执行不报错、不丢行。
func TestMigrateMinigameLeaderboardUniqueIndexIsIdempotent(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	insertLeaderboardRow(t, db, "lb-1", "gobang", "u1", 10, time.Now().UTC())
	insertLeaderboardRow(t, db, "lb-2", "gobang", "u1", 20, time.Now().UTC())

	for i := 0; i < 3; i++ {
		if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
			t.Fatalf("第 %d 次迁移失败: %v", i+1, err)
		}
		if got := countLeaderboardRows(t, db, "gobang", "u1"); got != 1 {
			t.Fatalf("第 %d 次迁移后应只剩 1 行，实际 %d", i+1, got)
		}
	}
}

// 建好唯一索引后，重复插入必须被数据库拒绝（这是并发首插不再插两行的根因保障）。
func TestMinigameLeaderboardUniqueIndexRejectsDuplicateInsert(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	insertLeaderboardRow(t, db, "lb-1", "gobang", "u1", 10, time.Now().UTC())
	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("migrate unique index: %v", err)
	}

	err := db.Create(&model.MinigameLeaderboard{
		ID:        "lb-dup",
		GameType:  "gobang",
		UserID:    "u1",
		Username:  "u1",
		BestScore: 99,
	}).Error
	if err == nil {
		t.Fatalf("唯一索引存在时重复插入应失败，实际成功")
	}
}

// 回滚（down）侧：DROP INDEX IF EXISTS 后索引消失，再迁移会重建。
func TestMigrateMinigameLeaderboardUniqueIndexDropStatement(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	insertLeaderboardRow(t, db, "lb-1", "gobang", "u1", 10, time.Now().UTC())
	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("migrate unique index: %v", err)
	}
	if found, _ := leaderboardIndexInfo(t, db); !found {
		t.Fatalf("迁移后索引应存在")
	}

	if err := db.Exec(minigameLeaderboardUniqueIndexDropStatement).Error; err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if found, _ := leaderboardIndexInfo(t, db); found {
		t.Fatalf("down 后索引应被删除")
	}

	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("re-migrate unique index: %v", err)
	}
	if found, _ := leaderboardIndexInfo(t, db); !found {
		t.Fatalf("重新迁移后索引应重建")
	}
}

// 失败必须上抛（AGENTS.md 规则 1）：库不可用时迁移返回错误，而不是静默跳过。
func TestMigrateMinigameLeaderboardUniqueIndexPropagatesFailure(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	insertLeaderboardRow(t, db, "lb-1", "gobang", "u1", 10, time.Now().UTC())
	insertLeaderboardRow(t, db, "lb-2", "gobang", "u1", 20, time.Now().UTC())

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close sql.DB: %v", err)
	}

	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err == nil {
		t.Fatalf("数据库不可用时迁移应返回错误，实际 nil")
	}
}

// 接线守卫：Migrate() 必须在 AutoMigrate 之后调用本迁移（否则生产/开发启动时
// 索引永远不存在）。做法：先把索引 DROP 掉并制造重复行，再跑一次 Migrate()，
// 期望索引重建且重复行被清理。
func TestMigrateWiresLeaderboardUniqueIndexSQLite(t *testing.T) {
	t.Setenv("RRT_ENV", "")
	t.Setenv("RRT_SKIP_AUTOMIGRATE", "")
	t.Setenv("RRT_DB_DRIVER", "sqlite")

	db := newLeaderboardSQLiteDB(t)
	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	if err := db.Exec(minigameLeaderboardUniqueIndexDropStatement).Error; err != nil {
		t.Fatalf("drop index: %v", err)
	}
	insertLeaderboardRow(t, db, "lb-1", "gobang", "u1", 10, time.Now().UTC())
	insertLeaderboardRow(t, db, "lb-2", "gobang", "u1", 20, time.Now().UTC())
	if found, _ := leaderboardIndexInfo(t, db); found {
		t.Fatalf("前置条件失败：索引应已被 DROP")
	}

	if err := Migrate(&DB{db}, testutil.TestLogger()); err != nil {
		t.Fatalf("Migrate(): %v", err)
	}

	if found, unique := leaderboardIndexInfo(t, db); !found || unique != 1 {
		t.Fatalf("Migrate() 后应重建唯一索引，实际 found=%v unique=%d", found, unique)
	}
	if got := countLeaderboardRows(t, db, "gobang", "u1"); got != 1 {
		t.Fatalf("Migrate() 后重复行应被清理为 1 行，实际 %d", got)
	}
}

// 并发首插：唯一索引存在时，两个 goroutine 同时插入同一 (game_type, user_id)
// 只能有一条成功，库里不会出现两行（LB-1 的根因保障）。
// 用 MaxOpenConns(1) 让写串行化，避免 SQLite BUSY 噪音导致断言不稳定。
func TestMinigameLeaderboardUniqueIndexConcurrentFirstInsert(t *testing.T) {
	db := newLeaderboardSQLiteDB(t)
	if err := migrateMinigameLeaderboardUniqueIndexSQLite(db); err != nil {
		t.Fatalf("migrate unique index: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)

	results := make(chan error, 2)
	start := make(chan struct{})
	for _, id := range []string{"lb-c1", "lb-c2"} {
		go func(id string) {
			<-start
			results <- db.Create(&model.MinigameLeaderboard{
				ID:        id,
				GameType:  "gobang",
				UserID:    "u1",
				Username:  "u1",
				BestScore: 10,
			}).Error
		}(id)
	}
	close(start)

	success, failure := 0, 0
	for i := 0; i < 2; i++ {
		if err := <-results; err == nil {
			success++
		} else {
			failure++
		}
	}
	if success != 1 || failure != 1 {
		t.Fatalf("并发首插应恰好 1 成功 1 失败，实际 success=%d failure=%d", success, failure)
	}
	if got := countLeaderboardRows(t, db, "gobang", "u1"); got != 1 {
		t.Fatalf("并发首插后库中应只有 1 行，实际 %d", got)
	}
}

// nameOverrideDialector 只替换 Dialector.Name()，其余转发给底层 SQLite dialector，
// 用于验证「非 SQLite 直接跳过」而无需真实 PostgreSQL 连接。
type nameOverrideDialector struct {
	gorm.Dialector
	name string
}

func (d nameOverrideDialector) Name() string { return d.name }

func TestMigrateMinigameLeaderboardUniqueIndexSkipsPostgres(t *testing.T) {
	sqliteDB := newLeaderboardSQLiteDB(t)
	insertLeaderboardRow(t, sqliteDB, "lb-1", "gobang", "u1", 10, time.Now().UTC())
	insertLeaderboardRow(t, sqliteDB, "lb-2", "gobang", "u1", 20, time.Now().UTC())

	pgDB, err := gorm.Open(nameOverrideDialector{Dialector: sqliteDB.Dialector, name: "postgres"}, &gorm.Config{})
	if err != nil {
		t.Fatalf("open wrapped dialector: %v", err)
	}
	if err := migrateMinigameLeaderboardUniqueIndexSQLite(pgDB); err != nil {
		t.Fatalf("非 SQLite 应直接跳过，实际返回错误: %v", err)
	}
	if got := countLeaderboardRows(t, sqliteDB, "gobang", "u1"); got != 2 {
		t.Fatalf("非 SQLite 不应改动数据（重复行应仍为 2），实际 %d", got)
	}
	if found, _ := leaderboardIndexInfo(t, sqliteDB); found {
		t.Fatalf("非 SQLite 不应建索引")
	}
}
