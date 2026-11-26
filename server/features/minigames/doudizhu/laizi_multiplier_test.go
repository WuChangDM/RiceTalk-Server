package doudizhu

import (
	"testing"
)

// 1.9.6-A1 遗留补齐（task-140）：癞子模式下的倍数参与用例。
//
// 口径：倍数只由服务端 recordPlay/classifyBombRocket 计数，客户端 payload 的任何倍数
// 声明都不读。癞子模式下「炸弹」与「王炸」同样各 ×2，且王炸不计入炸弹次数（不重复计数）。
//
// 注意：本文件的癞子炸弹用例使用的是「四张癞子点自身」。经实测（见
// TestLaiziWildcardCannotBeDeclaredAsOtherRank 的说明），当前引擎的 resolvePlay 只会把
// 玩家所选实体牌按自身 rank 送进 ratelResolveLaizi，癞子牌的目标点数没有下发字段，
// 因此「3 张 9 + 1 张癞子 7 凑炸弹」这类任意牌替换在 API 层不可达；此处不改变规则口径，
// 只锁定「癞子点四张按炸弹计」与「王炸不重复计」两条现实可达路径。

// laiziPlayState 在 newPlayState 基础上切到癞子模式并指定癞子点（ratel Key 1..13）。
func laiziPlayState(landlord, current string, pending int, hands map[string][]card, counts map[string]int, bombs, rockets int, universals []int) map[string]interface{} {
	state := newPlayState(landlord, current, pending, hands, counts, bombs, rockets)
	state["ruleMode"] = "laizi"
	state["universals"] = universals
	return state
}

// TestLaiziModeBombMultiplier 癞子模式下四张癞子点自身仍按炸弹判定：bombs+1、倍数 ×2。
func TestLaiziModeBombMultiplier(t *testing.T) {
	e := New()
	// 癞子点 = 7（ratel Key 7）；a 手牌 7,7,7,7,3，打出四张 7 后仍剩 1 张，对局不结束。
	state := laiziPlayState("a", "a", 3, map[string][]card{
		"a": {c(7, "7"), c(7, "7"), c(7, "7"), c(7, "7"), c(3, "3")},
		"b": {c(5, "5")},
		"c": {c(6, "6")},
	}, map[string]int{}, 0, 0, []int{7})

	next := play(t, e, state, "a", []card{c(7, "7"), c(7, "7"), c(7, "7"), c(7, "7")})
	if got := next["bombs"]; got != 1 {
		t.Fatalf("癞子点四张应按炸弹计数 bombs=1，实际 %v", got)
	}
	if got := next["rockets"]; got != 0 {
		t.Fatalf("癞子点四张不应计入王炸，实际 rockets=%v", got)
	}
	if got := next["multiplier"]; got != 2 {
		t.Fatalf("炸弹后实时倍数应为 2，实际 %v", got)
	}
}

// TestLaiziModeRocketNotCountedAsBomb 癞子模式双王按王炸计：rockets+1、bombs 不变、倍数 ×2，
// 且已有一个炸弹时不重复计入炸弹（验证炸弹/王炸两条计数互不串味）。
func TestLaiziModeRocketNotCountedAsBomb(t *testing.T) {
	e := New()
	// 预置已有 1 个炸弹（bombs=1、multiplier=2），当前玩家打出双王。
	state := laiziPlayState("a", "a", 3, map[string][]card{
		"a": {c(16, "小王"), c(17, "大王"), c(3, "3")},
		"b": {c(5, "5")},
		"c": {c(6, "6")},
	}, map[string]int{}, 1, 0, []int{7})

	next := play(t, e, state, "a", []card{c(16, "小王"), c(17, "大王")})
	if got := next["rockets"]; got != 1 {
		t.Fatalf("双王应按王炸计数 rockets=1，实际 %v", got)
	}
	if got := next["bombs"]; got != 1 {
		t.Fatalf("王炸不得重复计入炸弹，bombs 应保持 1，实际 %v", got)
	}
	if got := next["multiplier"]; got != 4 {
		t.Fatalf("炸弹×王炸后倍数应为 4，实际 %v", got)
	}
}

// TestLaiziWildcardCannotBeDeclaredAsOtherRank 记录当前可达性事实（非规则目标）：
// 癞子模式下「3 张 9 + 1 张癞子(7)」被引擎按实体 rank 判定为「三带一」，不计炸弹。
//
// 原因：resolvePlay 只把玩家所选实体牌的 rank 转成 selKeys 交给 ratelResolveLaizi，
// 而癞子点的牌在 toRatelPokers 中全部标记为 Oaa（不进普通桶），选中癞子牌时其 selKey
// 恰好等于癞子点本身，替换结果是恒等替换；API 没有「声明目标点数」字段，故癞子无法
// 当作其它点数使用。若后续补该契约（客户端配合），本用例应改为期望 bombs=1。
func TestLaiziWildcardCannotBeDeclaredAsOtherRank(t *testing.T) {
	e := New()
	state := laiziPlayState("a", "a", 3, map[string][]card{
		"a": {c(9, "9"), c(9, "9"), c(9, "9"), c(7, "7"), c(3, "3")},
		"b": {c(5, "5")},
		"c": {c(6, "6")},
	}, map[string]int{}, 0, 0, []int{7})

	next := play(t, e, state, "a", []card{c(9, "9"), c(9, "9"), c(9, "9"), c(7, "7")})
	if got := next["bombs"]; got != 0 {
		t.Fatalf("癞子按实体点数参与，三带一不应计炸弹，实际 bombs=%v", got)
	}
	if got := next["multiplier"]; got != 1 {
		t.Fatalf("无炸弹/王炸时实时倍数应为 1，实际 %v", got)
	}
}
