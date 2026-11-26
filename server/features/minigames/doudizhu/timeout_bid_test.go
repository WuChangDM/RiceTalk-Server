package doudizhu

import (
	"testing"
	"time"
)

// 1.9.6（task-155 A1-L5）：叫分/出牌超时托管的边界行为。
// 生产路径：handler 在 GetState / tickTimedGames 里调 TickTimeout，一次只推进一着。

// TestBidTimeoutAdvancesOneStep 叫分阶段超时托管：只推进当前一人（自动不叫），
// 且已推进过的 state 不应被同一次超时重复处理。
func TestBidTimeoutAdvancesOneStep(t *testing.T) {
	e := New()
	state, err := e.Init([]map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	state["turnStartedAt"] = time.Now().UTC().Unix() - PlayTimeout - 1

	once, changed := e.TickTimeout(state)
	if !changed {
		t.Fatal("叫分超时应触发托管")
	}
	bids := e.bidsMap(once)
	if len(bids) != 1 || bids["a"] != ruleBidPass {
		t.Fatalf("托管应只为 a 记录不叫（bids={%q:%d}），实际 %v", "a", ruleBidPass, bids)
	}
	if got, _ := once["currentPlayer"].(string); got != "b" {
		t.Fatalf("托管后应轮到 b，实际 %q", got)
	}
	if phase, _ := once["phase"].(string); phase != "bid" {
		t.Fatalf("托管后仍应处于 bid 阶段，实际 %q", phase)
	}
	if landlord, _ := once["landlord"].(string); landlord != "" {
		t.Fatalf("仅一人不叫时不应产生地主，实际 %q", landlord)
	}

	// 已托管过的 state 再调一次：turnStartedAt 已刷新，不得二次变更。
	twice, changedAgain := e.TickTimeout(once)
	if changedAgain {
		againBids := e.bidsMap(twice)
		t.Fatalf("同一 state 不应被重复托管，实际再次推进：bids=%v current=%v", againBids, twice["currentPlayer"])
	}
	if againBids := e.bidsMap(twice); len(againBids) != 1 {
		t.Fatalf("重复调用不得新增叫分记录，实际 %v", againBids)
	}
	if got, _ := twice["currentPlayer"].(string); got != "b" {
		t.Fatalf("重复调用不得改变当前玩家，实际 %q", got)
	}
}

// TestBidTimeoutAllPassRedeals 三人依次超时（全不叫）→ 重发牌、清空叫分记录并回到首位。
func TestBidTimeoutAllPassRedeals(t *testing.T) {
	e := New()
	state, err := e.Init([]map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	firstBottom := e.bottomCards(state)

	for i := 0; i < 3; i++ {
		state["turnStartedAt"] = time.Now().UTC().Unix() - PlayTimeout - 1
		next, changed := e.TickTimeout(state)
		if !changed {
			t.Fatalf("第 %d 次叫分超时应触发托管", i+1)
		}
		state = next
	}

	if bids := e.bidsMap(state); len(bids) != 0 {
		t.Fatalf("无人叫分重开后应清空 bids，实际 %v", bids)
	}
	if phase, _ := state["phase"].(string); phase != "bid" {
		t.Fatalf("重开后应回到 bid 阶段，实际 %q", phase)
	}
	if got, _ := state["currentPlayer"].(string); got != "a" {
		t.Fatalf("重开后应从首位 a 重新叫分，实际 %q", got)
	}
	if landlord, _ := state["landlord"].(string); landlord != "" {
		t.Fatalf("重开不应有地主，实际 %q", landlord)
	}
	if revealed := e.revealedBottomCards(state); len(revealed) != 0 {
		t.Fatalf("重开不得暴露底牌，实际 %d 张", len(revealed))
	}
	// 重发牌：底牌仍是 3 张（内容允许与上一轮相同，按张数断言即可）。
	if got := len(e.bottomCards(state)); got != 3 {
		t.Fatalf("重开后底牌应为 3 张，实际 %d（上一轮 %d）", got, len(firstBottom))
	}
}

// TestPlayTimeoutAutoPassHandsOverTurn 出牌阶段超时且可不出 → 自动不出并移交回合，
// 手牌不变、lastPlayOwner 不变、不产生赢家。
func TestPlayTimeoutAutoPassHandsOverTurn(t *testing.T) {
	e := New()
	state, err := e.Init([]map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	// 直接构造「b 轮到出牌、上一手是 a」的场景（先叫分让底牌归位，避免 hands 为空）。
	state = bid(t, e, state, "a", 3)
	state = bid(t, e, state, "b", 0)
	state = bid(t, e, state, "c", 0)

	state["currentPlayer"] = "b"
	state["lastPlayOwner"] = "a"
	state["lastPlay"] = []card{{Rank: 3, Value: "3"}}
	state["turnStartedAt"] = time.Now().UTC().Unix() - PlayTimeout - 1
	handBefore := len(e.handsMap(state)["b"])

	next, changed := e.TickTimeout(state)
	if !changed {
		t.Fatal("出牌超时应触发托管")
	}
	if got, _ := next["currentPlayer"].(string); got != "c" {
		t.Fatalf("超时不出后应轮到 c，实际 %q", got)
	}
	if got, _ := next["lastPlayOwner"].(string); got != "a" {
		t.Fatalf("自动不出不得改变 lastPlayOwner，实际 %q", got)
	}
	if got := len(e.handsMap(next)["b"]); got != handBefore {
		t.Fatalf("自动不出不得改变 b 的手牌张数，%d → %d", handBefore, got)
	}
	if winner, _ := next["winner"].(string); winner != "" {
		t.Fatalf("自动不出不应产生赢家，实际 %q", winner)
	}
	if bids := e.bidsMap(next); len(bids) != 3 {
		t.Fatalf("出牌托管不得影响叫分记录，实际 %v", bids)
	}
}
