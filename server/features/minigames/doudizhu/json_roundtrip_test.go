package doudizhu

import (
	"encoding/json"
	"testing"
)

// jsonRoundTripState 模拟生产形态：会话 state 以 JSON 存库（TEXT/JSONB）后再读回，
// 得到 map[string]interface{} + float64/[]interface{} 的形态。
// 1.9.6（task-155 A1-L3）：此前用例多用内存直构的 map[string]any，未覆盖解码路径。
func jsonRoundTripState(t *testing.T, state map[string]interface{}) map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	var round map[string]interface{}
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	return round
}

// TestHiddenBottomCardsAfterJSONRoundTrip 标准 JSON 往返后读底牌：
// 叫分阶段只保留 3 张占位（牌面为 JSON 零值），地主确定后才由 revealedBottomCards 公开牌面。
// 1.9.6（task-155 A1-L3）：补「JSON 编解码后」的读底牌断言，覆盖生产存库/读库路径。
func TestHiddenBottomCardsAfterJSONRoundTrip(t *testing.T) {
	e := New()
	players := []map[string]interface{}{{"userId": "a"}, {"userId": "b"}, {"userId": "c"}}
	state, err := e.Init(players)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	assertMasked := func(name string, view map[string]interface{}) {
		hidden := parseCardsInterface(view["bottomCards"])
		if len(hidden) != 3 {
			t.Fatalf("%s：叫分阶段应保留 3 张底牌占位，实际 %d", name, len(hidden))
		}
		for _, c := range hidden {
			if c.Rank != 0 || c.Value != "" || c.Suit != "" {
				t.Fatalf("%s：叫分阶段不得暴露底牌牌面，实际 %+v", name, c)
			}
		}
		if revealed := parseCardsInterface(view["revealedBottomCards"]); len(revealed) != 0 {
			t.Fatalf("%s：尚未翻明时 revealedBottomCards 应为空，实际 %d 张", name, len(revealed))
		}
	}

	round := jsonRoundTripState(t, state)
	assertMasked("玩家视角（JSON 往返后）", e.PlayerState(round, "a"))
	assertMasked("观战视角（JSON 往返后）", e.SpectatorState(round))

	// 继续在 JSON 往返态上推进叫分（验证 bids/hands 解码路径），再往返一次后读底牌。
	round = bid(t, e, round, "a", 3)
	round = bid(t, e, round, "b", 0)
	round = bid(t, e, round, "c", 0)

	finalView := e.PlayerState(jsonRoundTripState(t, round), "a")
	if len(parseCardsInterface(finalView["bottomCards"])) != 0 {
		t.Fatalf("翻明后 bottomCards 应清空，实际仍剩 %d 张", len(parseCardsInterface(finalView["bottomCards"])))
	}
	revealed := parseCardsInterface(finalView["revealedBottomCards"])
	if len(revealed) != 3 {
		t.Fatalf("翻明后 revealedBottomCards 应为 3 张，实际 %d", len(revealed))
	}
	for _, c := range revealed {
		if c.Rank < 3 || c.Rank > 17 || c.Value == "" {
			t.Fatalf("翻明后底牌应带完整牌面，实际 %+v", c)
		}
	}

	// 观战视角同样能看到已翻明的底牌（翻明即公开）。
	if got := len(parseCardsInterface(e.SpectatorState(jsonRoundTripState(t, round))["revealedBottomCards"])); got != 3 {
		t.Fatalf("翻明后观战视角 revealedBottomCards 应为 3 张，实际 %d", got)
	}
}
