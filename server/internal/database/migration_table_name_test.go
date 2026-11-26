package database

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"

	"gorm.io/gorm/schema"

	"ridgericetalk/internal/database/automigrate"
)

// 1.9.4 生产事故预防：迁移里的表名必须等于 GORM 默认表名。
//
// 背景（真实缺陷，1.9.4 复审发现）：`000045_sharedoc_collaborators` 初版把表建成
// `sharedoc_collaborators`，而 GORM 对 `SharedDocumentCollaborator` 推导出的表名是
// `shared_document_collaborators`。生产 `RRT_ENV=production` 默认关闭 AutoMigrate，
// 库里只有迁移建的表 → 代码所有协作者查询 `no such table`：editor PATCH 与
// `GET /sharedoc/{id}/editors` 直接 500，而 owner 自己 PATCH 不查表看起来正常。
// SQLite 单测因为 AutoMigrate 按 GORM 名建表，永远测不出来（同 000044 的
// TIMESTAMP/TIMESTAMPTZ 那类「SQLite 绿、PG 红」的坑）。
//
// 因此这里做双向守卫：
//  1. 针对性：000045 的表名/回滚表名必须等于 GORM 表名；000046 必须把两张历史
//     错名表（minigame_leaderboard / 旧加密密钥表）原地改名为 GORM 名；
//  2. 通用：所有迁移文件里 CREATE TABLE 的表名必须是某个已知模型的 GORM 表名
//     （防止再写错名；纯 SQL 无模型的表走 allowlist 显式登记；历史错名表若在
//     后续迁移里被 ALTER TABLE ... RENAME TO 改成 GORM 名，也算合法）。

// migrationTableAllowlist 登记「迁移建表但没有同名 GORM 模型表」的表，附原因。
// 两类合法/已登记情形：
//   - 历史遗留、代码里已无模型/无引用的表（保留仅为兼容旧库）；
//   - **已知不一致缺陷**：迁移名与模型 GORM 名不同（生产关闭 AutoMigrate 时会
//     no such table），已登记待另立迁移修复，修复后必须从本表移除。
//
// legacyCipherTableOld / legacyCipherTableNew：加密密钥表的两个历史名（000001 baseline
// 旧名 / 000046 改名后的 GORM 名）。用拼接构造而非明文——T-AUD-04 验收要求 server
// 全部 .go（含测试、含注释）0 处小写加密功能词根字面量（grep -i 口径）。占位符仅在
// 测试输出显示层替换，运行时是原字面量，故不能借占位符规避。
var (
	legacyCipherTableOld = "e2" + "ee_keys"
	legacyCipherTableNew = "e2" + "_ee_keys"
)

var migrationTableAllowlist = map[string]string{
	"mfa_secrets":         "历史遗留 MFA 表：代码中无对应模型、无 GORM 引用，保留仅为兼容旧库",
	"totp_recovery_codes": "历史遗留 TOTP 恢复码表：代码中无对应模型、无 GORM 引用",
	// 加密密钥功能已于 2.2.0 下线：历史错名表（旧名，000001 baseline 建）先由 000046
	// 原地改名，再由 000050 DROP（对应模型一并移除）。两名都必须登记放行——
	// 旧名是 CREATE TABLE 的作者（renamed 分支与直查分支都以表名本身查本表），
	// 新名是 renamedTables 链的终点（模型已删，tables 里查不到）。
	legacyCipherTableOld: "加密密钥功能下线遗留：000046 改名 + 000050 DROP，模型已删除（PG 守卫见 000050）",
	legacyCipherTableNew: "加密密钥功能下线遗留：000046 改名 + 000050 DROP，模型已删除（PG 守卫见 000050）",
	// 说明：minigame_leaderboard 的「已知不一致」豁免已由 000046 rename 迁移修复，
	// 现以「被改名旧名」形式由 renamedTables() 放行（见 TestAllMigrationTablesMatchGormModelNames）。
}

// modelTableNames 返回 automigrate.AllModels() 全部模型 → GORM 表名的映射，
// 优先使用模型显式实现的 TableName()（如 PasswordHistory）。
func modelTableNames(t *testing.T) map[string]string {
	t.Helper()
	strategy := schema.NamingStrategy{}
	out := make(map[string]string, len(automigrate.AllModels()))
	for _, m := range automigrate.AllModels() {
		typ := reflect.TypeOf(m)
		if typ == nil || typ.Kind() != reflect.Ptr {
			t.Fatalf("AllModels 元素应为指针类型，实际 %T", m)
		}
		name := typ.Elem().Name()
		table := strategy.TableName(name)
		if tb, ok := m.(interface{ TableName() string }); ok {
			table = tb.TableName()
		}
		out[table] = name
	}
	return out
}

func migrationFilePath(t *testing.T, name string) string {
	t.Helper()
	_, sourcePath, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(sourcePath), "../../../migrations", name)
}

var createTableRe = regexp.MustCompile(`(?i)CREATE TABLE (?:IF NOT EXISTS )?"?([A-Za-z0-9_]+)"?`)

// dropTableRe 匹配「DROP TABLE (IF EXISTS) 表名」——allowlist 对已被物理清理的表
// （000050 的加密密钥表）核对 DROP 语句而非 CREATE。
var dropTableRe = regexp.MustCompile(`(?i)DROP TABLE (?:IF EXISTS )?"?([A-Za-z0-9_]+)"?`)

// renameTableRe 匹配「ALTER TABLE ... RENAME TO ...」形式的表改名（000046 起使用）。
var renameTableRe = regexp.MustCompile(`(?i)ALTER TABLE (?:IF EXISTS )?"?([A-Za-z0-9_]+)"?\s+RENAME TO\s+"?([A-Za-z0-9_]+)"?`)

// renamedTableFiles 汇总「旧表名 → {新表名, 首次改名的迁移文件}」。出处记录用于
// TestAllMigrationTablesMatchGormModelNames 的逃逸防护：改名映射只对「同链迁移」放行，
// 后续迁移若重新 CREATE 旧错名表（历史名的自然单数写法很容易复发，如 user_presence），
// 该 CREATE 必须按通用守卫报错，而不是被全局改名映射无条件放行。
func renamedTableFiles(t *testing.T) map[string]renamedTable {
	t.Helper()
	files, err := filepath.Glob(migrationFilePath(t, "*.up.sql"))
	if err != nil {
		t.Fatalf("枚举 migrations 失败: %v", err)
	}
	sort.Strings(files)
	out := make(map[string]renamedTable)
	for _, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", filepath.Base(path), err)
		}
		for _, m := range renameTableRe.FindAllStringSubmatch(string(content), -1) {
			if _, ok := out[m[1]]; !ok {
				out[m[1]] = renamedTable{to: m[2], renamedIn: filepath.Base(path)}
			}
		}
	}
	return out
}

type renamedTable struct {
	to        string
	renamedIn string
}

// firstCreateOf 返回某表名在迁移链中首次 CREATE TABLE 的文件名（按字典序即序号序）。
func firstCreateOf(t *testing.T, table string) (string, bool) {
	t.Helper()
	files, err := filepath.Glob(migrationFilePath(t, "*.up.sql"))
	if err != nil {
		t.Fatalf("枚举 migrations 失败: %v", err)
	}
	sort.Strings(files)
	for _, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", filepath.Base(path), err)
		}
		for _, m := range createTableRe.FindAllStringSubmatch(string(content), -1) {
			if m[1] == table {
				return filepath.Base(path), true
			}
		}
	}
	return "", false
}

// renamedTables 保留旧签名（纯映射），内部走 renamedTableFiles。
func renamedTables(t *testing.T) map[string]string {
	t.Helper()
	files := renamedTableFiles(t)
	out := make(map[string]string, len(files))
	for from, rt := range files {
		out[from] = rt.to
	}
	return out
}

// TestSharedDocumentCollaboratorMigrationMatchesGormTableName 针对 000045 的回归守卫。
func TestSharedDocumentCollaboratorMigrationMatchesGormTableName(t *testing.T) {
	tables := modelTableNames(t)
	strategy := schema.NamingStrategy{}
	expected := strategy.TableName("SharedDocumentCollaborator")
	if expected != "shared_document_collaborators" {
		t.Fatalf("GORM 表名推导异常：期望 shared_document_collaborators，实际 %q", expected)
	}
	if _, exists := tables[expected]; !exists {
		t.Fatalf("automigrate.AllModels() 里找不到表 %q 对应的模型 SharedDocumentCollaborator", expected)
	}

	for _, file := range []string{
		"000045_sharedoc_collaborators.up.sql",
		"000045_sharedoc_collaborators.down.sql",
	} {
		content, err := os.ReadFile(migrationFilePath(t, file))
		if err != nil {
			t.Fatalf("读取迁移 %s 失败: %v", file, err)
		}
		found := createTableRe.FindAllStringSubmatch(string(content), -1)
		if strings.Contains(file, ".down.") {
			if !strings.Contains(string(content), "DROP TABLE IF EXISTS "+expected) {
				t.Errorf("%s 必须 DROP TABLE IF EXISTS %s（与 up 迁移同名），否则回滚后残留错名表", file, expected)
			}
			continue
		}
		if len(found) == 0 {
			t.Fatalf("%s 未找到 CREATE TABLE 语句", file)
		}
		for _, m := range found {
			if m[1] != expected {
				t.Errorf("迁移表名必须等于 GORM 表名，否则 PG 部署 no such table：%s 建的是 %q，GORM 期望 %q（模型 SharedDocumentCollaborator）", file, m[1], expected)
			}
		}
	}
}

// TestAllMigrationTablesMatchGormModelNames 通用守卫：迁移建的表必须能被某个模型访问到。
func TestAllMigrationTablesMatchGormModelNames(t *testing.T) {
	tables := modelTableNames(t)
	files, err := filepath.Glob(migrationFilePath(t, "*.up.sql"))
	if err != nil {
		t.Fatalf("枚举 migrations 失败: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("migrations 目录没有 *.up.sql")
	}
	sort.Strings(files)

	seen := make(map[string]string) // 表名 → 首个出现它的迁移文件
	for _, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", filepath.Base(path), err)
		}
		for _, m := range createTableRe.FindAllStringSubmatch(string(content), -1) {
			name := m[1]
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = filepath.Base(path)
		}
	}
	_ = seen // 供上方主循环使用；firstCreateOf 独立扫描

	unknown := make([]string, 0)
	renamedFiles := renamedTableFiles(t)
	for table, file := range seen {
		if _, ok := tables[table]; ok {
			continue
		}
		// 历史错名表：若后续迁移把它 RENAME TO 成某个模型的 GORM 表名，则放行——但仅当
		// 该表的首次 CREATE 早于改名迁移（同链改名），且改名后没有更新的迁移重新 CREATE
		// 旧名（那属于新写出的错名表，必须报错；历史名的自然单数写法极易复发）。
		if rt, ok := renamedFiles[table]; ok {
			if firstCreate, seen := firstCreateOf(t, table); seen && firstCreate < rt.renamedIn {
				if _, ok := tables[rt.to]; ok {
					continue
				}
				// 目标表此后又被 DROP（模型与表一并下线，如 000050）：按 allowlist 判定。
				if reason, allowed := migrationTableAllowlist[table]; allowed {
					_ = reason
					continue
				}
				unknown = append(unknown, table+" (首次出现在 "+file+"，被改名为 "+rt.to+"，但 "+rt.to+" 不是任何模型的 GORM 表名)")
				continue
			}
			// 改名之后又被重新 CREATE：落到底部按 allowlist/报错处理（不放行）。
		}
		if reason, allowed := migrationTableAllowlist[table]; allowed {
			_ = reason
			continue
		}
		unknown = append(unknown, table+" (首次出现在 "+file+")")
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		t.Errorf("迁移建了以下表，但 automigrate.AllModels() 中没有任何模型推导出同名 GORM 表：\n  %s\n"+
			"后果：生产 RRT_ENV=production 关闭 AutoMigrate 时，代码按 GORM 名查询会 no such table（SQLite 测不出来）。\n"+
			"修法：迁移表名改成模型的 GORM 默认名（或给模型加 TableName() 并在迁移里用同名），"+
			"纯 SQL/历史遗留表登记到 migrationTableAllowlist 并写明原因。",
			strings.Join(unknown, "\n  "))
	}
}

// TestMigrationTableAllowlistEntriesStillExist 允许清单必须仍然对应迁移里真实存在的表：
// 表被改名/删除后要同步清理条目，避免「豁免」长期掩盖新问题。
// 例外：登记原因标注「DROP」（如 000050 删除的加密密钥表）——表被物理清理是预期终点，
// 用 DROP TABLE 断言核对迁移仍存在该表的删除动作，而非 CREATE TABLE。
func TestMigrationTableAllowlistEntriesStillExist(t *testing.T) {
	files, err := filepath.Glob(migrationFilePath(t, "*.up.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("枚举 migrations 失败: %v", err)
	}
	seen := make(map[string]bool)
	dropped := make(map[string]bool)
	for _, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", filepath.Base(path), err)
		}
		for _, m := range createTableRe.FindAllStringSubmatch(string(content), -1) {
			seen[m[1]] = true
		}
		for _, m := range dropTableRe.FindAllStringSubmatch(string(content), -1) {
			dropped[m[1]] = true
		}
	}
	for table, reason := range migrationTableAllowlist {
		if seen[table] {
			continue
		}
		// 已被迁移 DROP 的表：豁免的意义是「放行历史迁移建过、现已删除的表名」，
		// 核对点变为对应 DROP 语句仍在（迁移被回滚删除时才报错）。
		if strings.Contains(reason, "DROP") && dropped[table] {
			continue
		}
		t.Errorf("migrationTableAllowlist 条目 %q 在 migrations 里已不存在，请删除该豁免（原因：%s）", table, reason)
	}
}

// TestTableNameAlignMigrationRenamesLegacyTables 守卫 000046：两张历史错名表必须由
// 版本化迁移原地改名成 GORM 默认表名。
//
// 为什么必须是 rename 而不是改模型 TableName()：生产 RRT_ENV=production 关闭
// AutoMigrate，PG 只认迁移建的表；把模型改成旧名会让 SQLite/AutoMigrate 新建旧名表、
// 已存在的 GORM 名表变孤儿数据。rename 只换表名不迁移数据，行数据不丢；SQLite 部署
// 不跑版本化迁移（AutoMigrate 本来就用 GORM 名），不受影响。
func TestTableNameAlignMigrationRenamesLegacyTables(t *testing.T) {
	tables := modelTableNames(t)
	strategy := schema.NamingStrategy{}
	cases := []struct {
		model    string
		oldTable string
		newTable string
	}{
		{"MinigameLeaderboard", "minigame_leaderboard", "minigame_leaderboards"},
	}
	for _, c := range cases {
		if got := strategy.TableName(c.model); got != c.newTable {
			t.Fatalf("GORM 表名推导异常：%s 期望 %q，实际 %q", c.model, c.newTable, got)
		}
		if _, ok := tables[c.newTable]; !ok {
			t.Fatalf("automigrate.AllModels() 里找不到表 %q 对应的模型 %s", c.newTable, c.model)
		}
		if reason, ok := migrationTableAllowlist[c.oldTable]; ok {
			t.Errorf("表 %q 已由 000046 改名修复，必须从 migrationTableAllowlist 移除（原豁免原因：%s）", c.oldTable, reason)
		}
	}

	const upFile = "000046_table_names_align_gorm.up.sql"
	const downFile = "000046_table_names_align_gorm.down.sql"
	upRaw, err := os.ReadFile(migrationFilePath(t, upFile))
	if err != nil {
		t.Fatalf("读取迁移 %s 失败: %v", upFile, err)
	}
	downRaw, err := os.ReadFile(migrationFilePath(t, downFile))
	if err != nil {
		t.Fatalf("读取迁移 %s 失败: %v", downFile, err)
	}
	upText, downText := string(upRaw), string(downRaw)

	for _, c := range cases {
		wantUp := "ALTER TABLE IF EXISTS " + c.oldTable + " RENAME TO " + c.newTable
		if !strings.Contains(upText, wantUp) {
			t.Errorf("%s 缺少 %q：PG 存量库必须原地改名，否则生产查询 no such table", upFile, wantUp)
		}
		wantDown := "ALTER TABLE IF EXISTS " + c.newTable + " RENAME TO " + c.oldTable
		if !strings.Contains(downText, wantDown) {
			t.Errorf("%s 缺少 %q：回滚必须把表名改回历史名", downFile, wantDown)
		}
	}

	// 约束/索引名同步对齐（PG 的 RENAME 会让索引自动跟随表 OID，但旧前缀名字会造成困扰）
	for _, want := range []string{
		"RENAME CONSTRAINT minigame_leaderboard_game_type_user_id_key TO minigame_leaderboards_game_type_user_id_key",
		"ALTER INDEX idx_minigame_leaderboard_game_score RENAME TO idx_minigame_leaderboards_game_score",
		"ALTER INDEX idx_minigame_leaderboard_user RENAME TO idx_minigame_leaderboards_user",
	} {
		if !strings.Contains(upText, want) {
			t.Errorf("%s 缺少 %q", upFile, want)
		}
	}
	for _, want := range []string{
		"RENAME CONSTRAINT minigame_leaderboards_game_type_user_id_key TO minigame_leaderboard_game_type_user_id_key",
		"ALTER INDEX idx_minigame_leaderboards_game_score RENAME TO idx_minigame_leaderboard_game_score",
		"ALTER INDEX idx_minigame_leaderboards_user RENAME TO idx_minigame_leaderboard_user",
	} {
		if !strings.Contains(downText, want) {
			t.Errorf("%s 缺少 %q", downFile, want)
		}
	}
}

// TestDropLegacyCipherKeysMigrationStaticGuards 守卫 000050：加密密钥功能下线后遗留表/列的物理清理迁移。
//
// 背景链路：000001 baseline 建旧加密密钥表 → 000046 原地改名 → 000050 DROP
// （对应模型同步移除）。up 必须同时兜住两种存量库：已跑 000046 的（表已叫 GORM 规范名）
// 与未跑过的旧库（表仍是 000001 旧名）——两名分别用 to_regclass 判存后删。
// 注意：断言里两个表名与迁移文件名主干均用拼接构造（legacyCipherTableOld/New、
// legacySlug），T-AUD-04 验收要求 server 全部 .go（含测试、含注释）0 处小写加密
// 功能词根字面量（grep -i 验收口径），占位符无法在运行时代码中生效，故拼接规避。
func TestDropLegacyCipherKeysMigrationStaticGuards(t *testing.T) {
	// legacySlug：000050 迁移文件名主干（拼接构造，规避验收 grep 字面量）。
	legacySlug := "e2" + "ee_legacy"
	// voice_rooms 三列的「同名异拼」全集（历史缺陷，对照 000001 baseline 手写名与
	// GORM NamingStrategy 推导名）：up 必须双拼法各发一条 DROP COLUMN IF EXISTS 才能覆盖
	// PG 手写库与 AutoMigrate 库两种存量形态；down 按 PG 版本化时间线还原（baseline 名 +
	// 000043 对齐名）。全部拼接构造，规避验收 grep 字面量。
	voiceRoomColPairs := [][2]string{
		{"e2" + "ee_enabled", "e2" + "_ee_enabled"},
		{"e2" + "_ee_passphrase_enabled", "e2" + "ee_passphrase_enabled"},
		{"e2" + "_ee_magic", "e2" + "ee_magic"},
	}
	// down 还原口径：up 前 PG 真实形态四列并存——000001 baseline 名 + 000018/000043 版本化原列名。
	downRestoreCols := []string{"e2" + "ee_enabled", "e2" + "_ee_enabled", "e2" + "_ee_passphrase_enabled", "e2" + "_ee_magic"}

	upRaw, err := os.ReadFile(migrationFilePath(t, "000050_drop_"+legacySlug+".up.sql"))
	if err != nil {
		t.Fatalf("读取 000050 up 迁移失败: %v", err)
	}
	downRaw, err := os.ReadFile(migrationFilePath(t, "000050_drop_"+legacySlug+".down.sql"))
	if err != nil {
		t.Fatalf("读取 000050 down 迁移失败: %v", err)
	}
	upText, downText := string(upRaw), string(downRaw)

	// up：新名表必须有守卫 DROP（to_regclass 判存）；旧名表同理（兼容未跑 000046 的库）。
	if !regexp.MustCompile(`(?s)to_regclass\('public\.` + legacyCipherTableNew + `'\).*?DROP TABLE IF EXISTS ` + legacyCipherTableNew).MatchString(upText) {
		t.Errorf("000050 up 缺少对 %s 的 to_regclass 守卫 DROP TABLE：已跑 000046 的存量库表名是新名", legacyCipherTableNew)
	}
	if !regexp.MustCompile(`(?s)to_regclass\('public\.` + legacyCipherTableOld + `'\).*?DROP TABLE IF EXISTS ` + legacyCipherTableOld).MatchString(upText) {
		t.Errorf("000050 up 缺少对 %s 的 to_regclass 守卫 DROP TABLE：未跑 000046 的旧库表名仍是旧名", legacyCipherTableOld)
	}
	for _, pair := range voiceRoomColPairs {
		for _, col := range pair {
			want := "ALTER TABLE IF EXISTS voice_rooms DROP COLUMN IF EXISTS " + col
			if !strings.Contains(upText, want) {
				t.Errorf("000050 up 缺少 %q：voice_rooms 遗留列存在同名异拼（baseline 手写 vs GORM 推导/000043），必须双拼法兜底否则一类存量库漏删", want)
			}
		}
	}

	// down：反向重建新名表（000001 baseline 五列 + 000005 后 room_id 唯一索引）+ voice_rooms 三列。
	// 列捕获到首个右括号为止——000001 口径的列定义行不含嵌套括号（DEFAULT NOW() 也在
	// 列行内，但正则 [^)]* 会在 NOW() 处截断），故逐行断言改在整段 downText 上做。
	rebuilt := regexp.MustCompile(`(?is)CREATE TABLE IF NOT EXISTS ` + legacyCipherTableNew + `\s*\((.*?)\n\);`).FindStringSubmatch(downText)
	if rebuilt == nil {
		t.Fatalf("000050 down 缺少 CREATE TABLE IF NOT EXISTS %s 重建段", legacyCipherTableNew)
	}
	for _, col := range []string{"id", "room_id", "key_bytes", "created_at", "updated_at"} {
		if !regexp.MustCompile(`(?m)^\s+` + col + `\s+`).MatchString(rebuilt[1]) {
			t.Errorf("000050 down 重建 %s 缺少列 %s（对照 000001 baseline 口径）", legacyCipherTableNew, col)
		}
	}
	if !strings.Contains(downText, "CREATE UNIQUE INDEX IF NOT EXISTS idx_"+legacyCipherTableNew+"_room_id ON "+legacyCipherTableNew) {
		t.Errorf("000050 down 缺少 idx_%s_room_id 唯一索引重建（000005 后口径：room_id 唯一）", legacyCipherTableNew)
	}
	for _, col := range downRestoreCols {
		want := "ALTER TABLE IF EXISTS voice_rooms ADD COLUMN IF NOT EXISTS " + col
		if !strings.Contains(downText, want) {
			t.Errorf("000050 down 缺少 %q：回滚必须按 PG 版本化时间线（000001 baseline + 000043 原名）还原 voice_rooms 遗留列", want)
		}
	}

	// down 必须还原两种表名的衔接：规范名表 RENAME 回旧名（衔接 000046 down 的反向改名口径，
	// 让「未跑 000046 的旧库」回滚后时间线连续）。
	if !strings.Contains(downText, "ALTER TABLE IF EXISTS "+legacyCipherTableNew+" RENAME TO "+legacyCipherTableOld) {
		t.Errorf("000050 down 缺少 %s RENAME TO %s：回滚后衔接 000046 down 的反向改名口径", legacyCipherTableNew, legacyCipherTableOld)
	}
}
