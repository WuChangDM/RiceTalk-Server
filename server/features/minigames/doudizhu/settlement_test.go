package doudizhu

import (
	"encoding/json"
	"testing"
	"time"
)

// 1.9.6-A1（task-140）斗地主服务端权威结算与倍数规则用例。
// 全部使用真引擎（无 mock）：要么走真实 Init 发牌，要么直接构造确定性 state。

// ===== 测试辅助 =====

func c(rank int, value string) card { return card{Rank: rank, Suit: "♠", Value: value} }

// newPlayState 构造一个确定性的 play 阶段 state：
// 玩家 a/b/c、指定地主与各家手牌、上一位出牌者（=currentPlayer 时视为首家，可自由出牌）。
func newPlayState(landlord, current string, pending int, hands map[string][]card, counts map[string]int, bombs, rockets int) map[string]interface{} {
	if hands == nil {
		hands = map[string][]card{}
	}
	if counts == nil {
		counts = map[string]int{}
	}
	return map[string]interface{}{
		"status":              "playing",
		"players":             []string{"a", "b", "c"},
		"currentPlayer":       current,
		"winner":              nil,
		"phase":               "play",
		"landlord":            landlord,
		"bids":                map[string]int{landlord: pending},
		"pendingScore":        pending,
		"ruleMode":            "classic",
		"hands":               hands,
		"bottomCards":         []card{},
		"revealedBottomCards": []card{},
		"lastPlay":            nil,
		"lastPlayOwner":       current, // 首家：上一手是本人 → 可自由出牌
		"playCounts":          counts,
		"bombs":               bombs,
		"rockets":             rockets,
		"multiplier":          1,
		"handResult":          nil,
		"universals":          []int{},
		"turnStartedAt":       time.Now().UTC().Unix(),
	}
}

func play(t *testing.T, e *Engine, state map[string]interface{}, userID string, cards []card) map[string]interface{} {
	t.Helper()
	payload, _ := json.Marshal(map[string]interface{}{"cards": cards})
	next, err := e.ValidateMove(state, userID, "play", payload)
	if err != nil {
		t.Fatalf("%s 出牌失败: %v", userID, err)
	}
	return next
}

func handResultJSON(t *testing.T, state map[string]interface{}) string {
	t.Helper()
	raw, ok := state["handResult"]
	if !ok || raw == nil {
		t.Fatalf("对局结束应写入 handResult，实际缺失 state=%v", state["handResult"])
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal handResult: %v", err)
	}
	return string(b)
}

// ===== 规则表 =====

// TestSettlementRuleTable 锁定倍数/份额规则常量的公开口径（改动必须同步契约页）。
func TestSettlementRuleTable(t *testing.T) {
	if ruleBidPass != 0 || ruleBidMin != 1 || ruleBidMax != 3 {
		t.Fatalf("叫分口径应为 0/1..3，实际 %d/%d..%d", ruleBidPass, ruleBidMin, ruleBidMax)
	}
	if multiplierBomb != 2 || multiplierRocket != 2 || multiplierSpring != 2 || multiplierShowCards != 2 {
		t.Fatalf("倍数因子应均为 ×2，实际 bomb=%d rocket=%d spring=%d showCards=%d",
			multiplierBomb, multiplierRocket, multiplierSpring, multiplierShowCards)
	}
	if landlordShare != 2 {
		t.Fatalf("地主份额应为 2，实际 %d", landlordShare)
	}
	// intPow 口径
	if got := intPow(2, 0); got != 1 {
		t.Fatalf("intPow(2,0)=%d want 1", got)
	}
	if got := intPow(2, 3); got != 8 {
		t.Fatalf("intPow(2,3)=%d want 8", got)
	}
}

// ===== 普通胜负 / 春天 / 反春 =====

// TestSettleLandlordWinSpring 地主一手走完且两农民一张未出 → 春天 ×2，地主 +2 份。
func TestSettleLandlordWinSpring(t *testing.T) {
	e := New()
	state := newPlayState("a", "a", 3, map[string][]card{
		"a": {c(3, "3")},
		"b": {c(4, "4")},
		"c": {c(5, "5")},
	}, nil, 0, 0)

	state = play(t, e, state, "a", []card{c(3, "3")})

	if w, _ := state["winner"].(string); w != "a" {
		t.Fatalf("winner=%v want a", state["winner"])
	}
	want := `{"winnerId":"a","winnerRole":"landlord","landlordId":"a","baseScore":3,"bombs":0,"rockets":0,"spring":true,"antiSpring":false,"multiplier":2,"score":6,"deltas":{"a":12,"b":-6,"c":-6},"authoritative":true}`
	if got := handResultJSON(t, state); got != want {
		t.Fatalf("春天结算不符:\n got=%s\nwant=%s", got, want)
	}
}

// TestSettleFarmerWinNoSpring 农民赢、地主已出过 2 手 → 无春天/反春，倍数 1。
func TestSettleFarmerWinNoSpring(t *testing.T) {
	e := New()
	state := newPlayState("a", "b", 2, map[string][]card{
		"a": {c(6, "6"), c(7, "7")},
		"b": {c(8, "8")},
		"c": {c(9, "9")},
	}, map[string]int{"a": 2}, 0, 0)

	state = play(t, e, state, "b", []card{c(8, "8")})

	want := `{"winnerId":"b","winnerRole":"farmers","landlordId":"a","baseScore":2,"bombs":0,"rockets":0,"spring":false,"antiSpring":false,"multiplier":1,"score":2,"deltas":{"a":-4,"b":2,"c":2},"authoritative":true}`
	if got := handResultJSON(t, state); got != want {
		t.Fatalf("普通农民胜利结算不符:\n got=%s\nwant=%s", got, want)
	}
}

// TestSettleAntiSpring 农民赢且地主只出过一手 → 反春 ×2。
func TestSettleAntiSpring(t *testing.T) {
	e := New()
	state := newPlayState("a", "b", 1, map[string][]card{
		"a": {c(6, "6")},
		"b": {c(9, "9")},
		"c": {c(10, "10")},
	}, map[string]int{"a": 1, "b": 1}, 0, 0)

	state = play(t, e, state, "b", []card{c(9, "9")})

	want := `{"winnerId":"b","winnerRole":"farmers","landlordId":"a","baseScore":1,"bombs":0,"rockets":0,"spring":false,"antiSpring":true,"multiplier":2,"score":2,"deltas":{"a":-4,"b":2,"c":2},"authoritative":true}`
	if got := handResultJSON(t, state); got != want {
		t.Fatalf("反春结算不符:\n got=%s\nwant=%s", got, want)
	}
}

// TestSettleBombAndRocketMultiplier 炸弹/王炸各 ×2；两次炸弹 = ×4。
func TestSettleBombAndRocketMultiplier(t *testing.T) {
	e := New()
	// 地主 a 用一手炸弹（四个 3）走完 → 炸弹 ×2，农民各出过一手故无春天。
	bombState := newPlayState("a", "a", 2, map[string][]card{
		"a": {c(3, "3"), c(3, "3"), c(3, "3"), c(3, "3")},
		"b": {c(5, "5")},
		"c": {c(6, "6")},
	}, map[string]int{"b": 1, "c": 1}, 0, 0)
	bombState = play(t, e, bombState, "a", []card{c(3, "3"), c(3, "3"), c(3, "3"), c(3, "3")})
	if got := stateInt(bombState, "multiplier"); got != 2 {
		t.Fatalf("炸弹后倍数应为 2，实际 %d", got)
	}
	if got := stateInt(bombState, "bombs"); got != 1 {
		t.Fatalf("bombs 应计 1，实际 %d", got)
	}
	wantBomb := `"bombs":1,"rockets":0,"spring":false,"antiSpring":false,"multiplier":2,"score":4,"deltas":{"a":8,"b":-4,"c":-4}`
	if got := handResultJSON(t, bombState); !contains(got, wantBomb) {
		t.Fatalf("炸弹结算不符: %s", got)
	}

	// 王炸（双王）一手走完 → rockets 计 1、bombs 不重复计。
	rocketState := newPlayState("a", "a", 1, map[string][]card{
		"a": {c(16, "小王"), c(17, "大王")},
		"b": {c(5, "5")},
		"c": {c(6, "6")},
	}, map[string]int{"b": 1, "c": 1}, 0, 0)
	rocketState = play(t, e, rocketState, "a", []card{c(16, "小王"), c(17, "大王")})
	if got := stateInt(rocketState, "rockets"); got != 1 {
		t.Fatalf("rockets 应计 1，实际 %d", got)
	}
	if got := stateInt(rocketState, "bombs"); got != 0 {
		t.Fatalf("王炸不应计入 bombs，实际 %d", got)
	}
	if got := handResultJSON(t, rocketState); !contains(got, `"bombs":0,"rockets":1,"spring":false,"antiSpring":false,"multiplier":2,"score":2,"deltas":{"a":4,"b":-2,"c":-2}`) {
		t.Fatalf("王炸结算不符: %s", got)
	}
}

// TestSettleClientMultiplierIgnored 客户端 payload 里的倍数不被采信。
func TestSettleClientMultiplierIgnored(t *testing.T) {
	e := New()
	state := newPlayState("a", "a", 1, map[string][]card{
		"a": {c(3, "3")},
		"b": {c(4, "4")},
		"c": {c(5, "5")},
	}, map[string]int{"b": 1, "c": 1}, 0, 0)

	payload, _ := json.Marshal(map[string]interface{}{
		"cards":      []card{c(3, "3")},
		"multiplier": 999,
		"bombs":      9,
		"rockets":    9,
	})
	next, err := e.ValidateMove(state, "a", "play", payload)
	if err != nil {
		t.Fatalf("出牌失败: %v", err)
	}
	if got := stateInt(next, "multiplier"); got != 1 {
		t.Fatalf("服务端不得采信客户端 multiplier，实际 %d", got)
	}
	if got := handResultJSON(t, next); !contains(got, `"multiplier":1,"score":1,"deltas":{"a":2,"b":-1,"c":-1}`) {
		t.Fatalf("结算不应采信客户端倍数: %s", got)
	}
}

// ===== 叫分/抢地主 =====

// TestBidHigherScoreWinsLandlord 高分抢到地主；低分不得覆盖。
func TestBidHigherScoreWinsLandlord(t *testing.T) {
	e := New()
	state, err := e.Init([]map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	state = bid(t, e, state, "a", 1)
	if got, _ := state["landlord"].(string); got != "a" {
		t.Fatalf("a 叫 1 分应暂为地主，实际 %q", got)
	}
	state = bid(t, e, state, "b", 3) // 抢地主：加分抢到
	if got, _ := state["landlord"].(string); got != "b" {
		t.Fatalf("b 叫 3 分应抢到地主，实际 %q", got)
	}
	state = bid(t, e, state, "c", 1) // 低分不能抢
	if got, _ := state["landlord"].(string); got != "b" {
		t.Fatalf("c 叫 1 分不得覆盖地主，实际 %q", got)
	}
	if got := stateInt(state, "pendingScore"); got != 3 {
		t.Fatalf("底分应为最高叫分 3，实际 %d", got)
	}
	if phase, _ := state["phase"].(string); phase != "play" {
		t.Fatalf("三人叫完应进入 play，实际 %q", phase)
	}
	// 地主手牌 = 17 + 3 底牌
	hands := e.handsMap(state)
	if n := len(hands["b"]); n != 20 {
		t.Fatalf("地主手牌应为 20 张，实际 %d", n)
	}
}

// TestBidAllPassRedeals 三人都不叫 → 重发牌重开叫分。
func TestBidAllPassRedeals(t *testing.T) {
	e := New()
	state, err := e.Init([]map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	state = bid(t, e, state, "a", 0)
	state = bid(t, e, state, "b", 0)
	state = bid(t, e, state, "c", 0)
	if phase, _ := state["phase"].(string); phase != "bid" {
		t.Fatalf("无人叫分应留在 bid 阶段，实际 %q", phase)
	}
	if got, _ := state["landlord"].(string); got != "" {
		t.Fatalf("无人叫分不应有地主，实际 %q", got)
	}
	if bids := e.bidsMap(state); len(bids) != 0 {
		t.Fatalf("重开叫分应清空 bids，实际 %v", bids)
	}
	if cur, _ := state["currentPlayer"].(string); cur != "a" {
		t.Fatalf("重开叫分应从首位玩家开始，实际 %q", cur)
	}
}

// TestBidTimeoutAutoPass 叫分阶段挂机 → 超时托管自动「不叫」并推进。
func TestBidTimeoutAutoPass(t *testing.T) {
	e := New()
	state, err := e.Init([]map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	state["turnStartedAt"] = time.Now().UTC().Unix() - (PlayTimeout + 1)

	next, changed := e.TickTimeout(state)
	if !changed {
		t.Fatal("叫分超时应触发托管")
	}
	if got := e.bidsMap(next)["a"]; got != 0 {
		t.Fatalf("超时应自动不叫（0 分），实际 %d", got)
	}
	if cur, _ := next["currentPlayer"].(string); cur != "b" {
		t.Fatalf("超时后应轮到 b，实际 %q", cur)
	}
	if phase, _ := next["phase"].(string); phase != "bid" {
		t.Fatalf("单人超时后仍应在 bid 阶段，实际 %q", phase)
	}
}

// ===== 幂等与异常 =====

// TestSettlementIdempotent 重复结算不改变结果；结束后再出牌被拒。
func TestSettlementIdempotent(t *testing.T) {
	e := New()
	state := newPlayState("a", "a", 3, map[string][]card{
		"a": {c(3, "3")},
		"b": {c(4, "4")},
		"c": {c(5, "5")},
	}, map[string]int{"b": 1, "c": 1}, 0, 0)
	state = play(t, e, state, "a", []card{c(3, "3")})
	first := handResultJSON(t, state)

	e.finishHand(state) // 二次调用应幂等
	if got := handResultJSON(t, state); got != first {
		t.Fatalf("重复 finishHand 改变了结算:\n first=%s\n  got=%s", first, got)
	}

	payload, _ := json.Marshal(map[string]interface{}{"cards": []card{c(4, "4")}})
	if _, err := e.ValidateMove(state, "a", "play", payload); err == nil {
		t.Fatal("对局已结束后再出牌应被拒绝")
	}
}

// TestInvalidPlayRejected 非法牌型/不存在的牌被服务端拒绝。
func TestInvalidPlayRejected(t *testing.T) {
	e := New()
	state := newPlayState("a", "a", 3, map[string][]card{
		"a": {c(3, "3"), c(4, "4"), c(5, "5")},
		"b": {c(6, "6")},
		"c": {c(7, "7")},
	}, map[string]int{"b": 1, "c": 1}, 0, 0)

	cases := []struct {
		name  string
		user  string
		cards []card
	}{
		{"非本回合玩家", "b", []card{c(6, "6")}},
		{"手牌里没有的牌", "a", []card{c(9, "9")}},
		{"非法牌型（3+4）", "a", []card{c(3, "3"), c(4, "4")}},
		{"三张不同点数的单张", "a", []card{c(3, "3"), c(4, "4"), c(5, "5")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, _ := json.Marshal(map[string]interface{}{"cards": tc.cards})
			if _, err := e.ValidateMove(state, tc.user, "play", payload); err == nil {
				t.Fatalf("%s 应被拒绝，实际通过", tc.name)
			}
		})
	}
}

// TestStateHidesBottomCardsBeforeReveal 叫分阶段底牌只保留张数、不暴露牌面；
// 翻明后通过 revealedBottomCards 公开（1.9.6-A1：修复底牌提前泄露）。
func TestStateHidesBottomCardsBeforeReveal(t *testing.T) {
	e := New()
	players := []map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}}
	state, err := e.Init(players)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	assertHidden := func(name string, view map[string]interface{}) {
		if got := cardsLen(view["bottomCards"]); got != 3 {
			t.Fatalf("%s：叫分阶段应保留 3 张底牌占位，实际 %d", name, got)
		}
		for _, raw := range view["bottomCards"].([]card) {
			if raw.Value != "" || raw.Suit != "" || raw.Rank != 0 {
				t.Fatalf("%s：叫分阶段不得暴露底牌牌面，实际 %+v", name, raw)
			}
		}
	}
	assertHidden("玩家视角", e.PlayerState(state, "a"))
	assertHidden("观战视角", e.SpectatorState(state))

	// JSON 往返后的形态（会话 state 存库再读）同样不得泄露。
	rawJSON, _ := json.Marshal(state)
	var round map[string]interface{}
	if err := json.Unmarshal(rawJSON, &round); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	roundView := e.PlayerState(round, "a")
	if got := cardsLen(roundView["bottomCards"]); got != 3 {
		t.Fatalf("JSON 往返后应保留 3 张底牌占位，实际 %d", got)
	}

	// 三人叫完 → 底牌翻明，牌面可见、bottomCards 清空。
	state = bid(t, e, state, "a", 3)
	state = bid(t, e, state, "b", 0)
	state = bid(t, e, state, "c", 0)
	view := e.PlayerState(state, "a")
	revealed, _ := view["revealedBottomCards"].([]card)
	if len(revealed) != 3 {
		t.Fatalf("翻明后 revealedBottomCards 应为 3 张，实际 %d", len(revealed))
	}
	for _, card := range revealed {
		if card.Value == "" {
			t.Fatalf("翻明后底牌牌面应可见，实际 %+v", card)
		}
	}
	if got := cardsLen(view["bottomCards"]); got != 0 {
		t.Fatalf("翻明后 bottomCards 应清空，实际 %d", got)
	}
}

func contains(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
