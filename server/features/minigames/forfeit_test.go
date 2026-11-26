package minigames

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"ridgericetalk/internal/model"

	"gorm.io/gorm"
)

// seedPresenceSession 播种一局进行中的 1v1 井字棋会话，并写入指定心跳时间。
func seedPresenceSession(t *testing.T, db *gorm.DB, id string, aliceLast, bobLast time.Time) {
	t.Helper()
	now := time.Now().UTC()
	session := model.MinigameSession{
		ID:             id,
		GameType:       "tictactoe",
		SpaceID:        "space-1",
		HostID:         "alice",
		Status:         "playing",
		IsActive:       true,
		PlayersJSON:    `[{"userId":"alice"},{"userId":"bob"}]`,
		SpectatorsJSON: "[]",
		State: marshalState(map[string]interface{}{
			"players":       []string{"alice", "bob"},
			"currentPlayer": "alice",
			"board":         make([]interface{}, 9),
			"presence": map[string]interface{}{
				"alice": aliceLast.UnixMilli(),
				"bob":   bobLast.UnixMilli(),
			},
		}),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}
}

// TestLeaveForfeits1v1Immediately D3：1v1 对局中一方显式离开 → 对手立即判胜，
// 写历史 + 权威计分（胜场 +1），不再「无胜负结束」或「空等 2h 回收」。
func TestLeaveForfeits1v1Immediately(t *testing.T) {
	_, r, db := newRuleFixesRouter(t)

	now := time.Now().UTC()
	session := model.MinigameSession{
		ID:             "s-d3-leave",
		GameType:       "tictactoe",
		SpaceID:        "space-1",
		HostID:         "alice",
		Status:         "playing",
		IsActive:       true,
		PlayersJSON:    `[{"userId":"alice"},{"userId":"bob"}]`,
		SpectatorsJSON: "[]",
		State: marshalState(map[string]interface{}{
			"players":       []string{"alice", "bob"},
			"currentPlayer": "alice",
			"board":         make([]interface{}, 9),
		}),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}

	w := postJSONAs(r, "/api/v1/minigames/leave", "alice", map[string]interface{}{"sessionId": session.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("leave 应 200，实际 %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if winner, _ := resp.Data["winnerId"].(string); winner != "bob" {
		t.Fatalf("离开者判负，胜者应为 bob，实际 %v（响应 %s）", resp.Data["winnerId"], w.Body.String())
	}

	var got model.MinigameSession
	if err := db.First(&got, "id = ?", session.ID).Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if got.Status != "ended" {
		t.Fatalf("会话应结束，实际 status=%q", got.Status)
	}
	if winner, _ := parseState(got.State)["winner"].(string); winner != "bob" {
		t.Fatalf("state.winner 应为 bob，实际 %q", winner)
	}

	var hist int64
	db.Model(&model.MinigameHistory{}).Where("session_id = ?", session.ID).Count(&hist)
	if hist != 1 {
		t.Fatalf("应写 1 条历史，实际 %d", hist)
	}
	var row model.MinigameLeaderboard
	if err := db.Where("game_type = ? AND user_id = ?", "tictactoe", "bob").First(&row).Error; err != nil {
		t.Fatalf("胜者应获得权威计分: %v", err)
	}
	if row.BestScore != 1 {
		t.Fatalf("胜场应为 1，实际 %d", row.BestScore)
	}
}

// TestDisconnectTimeoutForfeits D3：超过 60s 宽限未心跳 → 判负、写历史、计分。
func TestDisconnectTimeoutForfeits(t *testing.T) {
	h, _, db := newRuleFixesRouter(t)

	now := time.Now().UTC()
	seedPresenceSession(t, db, "s-d3-timeout", now.Add(-70*time.Second), now.Add(-2*time.Second))

	h.tickTimedGames()

	var got model.MinigameSession
	if err := db.First(&got, "id = ?", "s-d3-timeout").Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if got.Status != "ended" {
		t.Fatalf("断线超时应结束对局，实际 status=%q（state=%s）", got.Status, got.State)
	}
	state := parseState(got.State)
	if winner, _ := state["winner"].(string); winner != "bob" {
		t.Fatalf("在线一方 bob 应判胜，实际 winner=%q", winner)
	}
	if reason, _ := state["endReason"].(string); reason != "disconnect_timeout" {
		t.Fatalf("endReason 应为 disconnect_timeout，实际 %q", reason)
	}
	if loser, _ := state["forfeitBy"].(string); loser != "alice" {
		t.Fatalf("forfeitBy 应为 alice，实际 %q", loser)
	}
	var hist int64
	db.Model(&model.MinigameHistory{}).Where("session_id = ?", "s-d3-timeout").Count(&hist)
	if hist != 1 {
		t.Fatalf("应写 1 条历史，实际 %d", hist)
	}
	var row model.MinigameLeaderboard
	if err := db.Where("game_type = ? AND user_id = ?", "tictactoe", "bob").First(&row).Error; err != nil {
		t.Fatalf("胜者应获得权威计分: %v", err)
	}
	if row.BestScore != 1 {
		t.Fatalf("胜场应为 1，实际 %d", row.BestScore)
	}
}

// TestDisconnectGraceReconnectNoForfeit D3：60s 宽限内（30s 未心跳）不判负。
func TestDisconnectGraceReconnectNoForfeit(t *testing.T) {
	h, _, db := newRuleFixesRouter(t)

	now := time.Now().UTC()
	seedPresenceSession(t, db, "s-d3-grace", now.Add(-30*time.Second), now.Add(-2*time.Second))

	h.tickTimedGames()

	var got model.MinigameSession
	if err := db.First(&got, "id = ?", "s-d3-grace").Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if got.Status != "playing" {
		t.Fatalf("宽限期内不应判负，实际 status=%q", got.Status)
	}
	var hist int64
	db.Model(&model.MinigameHistory{}).Where("session_id = ?", "s-d3-grace").Count(&hist)
	if hist != 0 {
		t.Fatalf("宽限期内不应写历史，实际 %d", hist)
	}
}

// seedPresenceSessionMap 播种一局进行中的 1v1 井字棋会话，心跳表由调用方给定
// （用于构造「某玩家从未上报心跳」的场景）。
func seedPresenceSessionMap(t *testing.T, db *gorm.DB, id string, presence map[string]time.Time) {
	t.Helper()
	now := time.Now().UTC()
	raw := make(map[string]interface{}, len(presence))
	for uid, ts := range presence {
		raw[uid] = ts.UnixMilli()
	}
	session := model.MinigameSession{
		ID:             id,
		GameType:       "tictactoe",
		SpaceID:        "space-1",
		HostID:         "alice",
		Status:         "playing",
		IsActive:       true,
		PlayersJSON:    `[{"userId":"alice"},{"userId":"bob"}]`,
		SpectatorsJSON: "[]",
		State: marshalState(map[string]interface{}{
			"players":       []string{"alice", "bob"},
			"currentPlayer": "alice",
			"board":         make([]interface{}, 9),
			"presence":      raw,
		}),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}
}

// TestIdlePlayerWithoutPresenceEventuallyForfeits T6-C2：
// 从不轮询 GetState 的玩家（心跳表里根本没有他）不能永远豁免——
// 旧实现 `if !ok { continue }` 让挂机者永不超时，curl 挂机即胜、双账号可循环刷胜场。
// 修复后：首轮补基线，宽限期一过照样判负。
func TestIdlePlayerWithoutPresenceEventuallyForfeits(t *testing.T) {
	h, _, db := newRuleFixesRouter(t)

	base := time.Now().UTC()
	seedPresenceSessionMap(t, db, "s-t6c2-idle", map[string]time.Time{
		"bob": base.Add(-2 * time.Second), // alice 从未上报心跳
	})

	var s model.MinigameSession
	reload := func() {
		if err := db.First(&s, "id = ?", "s-t6c2-idle").Error; err != nil {
			t.Fatalf("reload session failed: %v", err)
		}
	}
	reload()

	// 第 1 轮：给 alice 补基线，本轮不判负。
	if h.applyDisconnectForfeit(&s, base) {
		t.Fatal("首轮补基线时不应判负")
	}
	reload()
	if _, ok := presenceOf(parseState(s.State))["alice"]; !ok {
		t.Fatal("缺心跳玩家应被补上计时基线")
	}

	// 模拟 bob 正常轮询心跳（真实路径由 GetState 调 touchPresence）。
	t1 := base.Add(61 * time.Second)
	state := parseState(s.State)
	touchPresence(state, "bob", t1)
	if !h.persistPresence(&s, state, presenceOf(state)) {
		t.Fatal("写回 bob 心跳失败")
	}

	// 第 2 轮：alice 已超 60s 宽限 → bob 判胜。
	if !h.applyDisconnectForfeit(&s, t1) {
		t.Fatal("挂机玩家超过宽限期应判负（T6-C2 回归）")
	}
	reload()
	state = parseState(s.State)
	if got := s.Status; got != "ended" {
		t.Fatalf("会话应结束，实际 status=%q", got)
	}
	if winner, _ := state["winner"].(string); winner != "bob" {
		t.Fatalf("在线一方 bob 应判胜，实际 winner=%q", winner)
	}
	if reason, _ := state["endReason"].(string); reason != "disconnect_timeout" {
		t.Fatalf("endReason 应为 disconnect_timeout，实际 %q", reason)
	}
	if loser, _ := state["forfeitBy"].(string); loser != "alice" {
		t.Fatalf("forfeitBy 应为 alice，实际 %q", loser)
	}
	var hist int64
	db.Model(&model.MinigameHistory{}).Where("session_id = ?", "s-t6c2-idle").Count(&hist)
	if hist != 1 {
		t.Fatalf("应写 1 条历史，实际 %d", hist)
	}
	var row model.MinigameLeaderboard
	if err := db.Where("game_type = ? AND user_id = ?", "tictactoe", "bob").First(&row).Error; err != nil {
		t.Fatalf("胜者应获得权威计分: %v", err)
	}
	if row.BestScore != 1 {
		t.Fatalf("胜场应为 1，实际 %d", row.BestScore)
	}
}

// TestBothPlayersStaleDoesNotForfeitHost T6-C1（服务端侧）：
// 双方心跳同时过期（典型=服务端重启后 state 里的时间戳整体变旧）时不能按
// players[0]（房主）先判负。修复后重置双方基线并保持 playing，
// 由 cleanupStaleRooms 的「playing 2 小时无动作」回收兜底。
func TestBothPlayersStaleDoesNotForfeitHost(t *testing.T) {
	h, _, db := newRuleFixesRouter(t)

	base := time.Now().UTC()
	seedPresenceSession(t, db, "s-t6c1-both", base.Add(-120*time.Second), base.Add(-90*time.Second))

	var s model.MinigameSession
	reload := func() {
		if err := db.First(&s, "id = ?", "s-t6c1-both").Error; err != nil {
			t.Fatalf("reload session failed: %v", err)
		}
	}
	reload()

	if h.applyDisconnectForfeit(&s, base) {
		t.Fatal("双方同时超时不应判负（否则房主白送一负）")
	}
	reload()
	if s.Status != "playing" {
		t.Fatalf("双超时后应保持 playing，实际 status=%q", s.Status)
	}
	if winner, _ := parseState(s.State)["winner"].(string); winner != "" {
		t.Fatalf("双超时不应产生胜者，实际 winner=%q", winner)
	}
	var hist int64
	db.Model(&model.MinigameHistory{}).Where("session_id = ?", "s-t6c1-both").Count(&hist)
	if hist != 0 {
		t.Fatalf("双超时不应写历史，实际 %d", hist)
	}

	// 基线已重置为 base：紧接着的下一 tick 也不能判负。
	pres := presenceOf(parseState(s.State))
	for _, uid := range []string{"alice", "bob"} {
		ms, ok := pres[uid]
		if !ok {
			t.Fatalf("重置后应保留 %s 的基线", uid)
		}
		if age := base.UnixMilli() - ms; age > int64(5*time.Second/time.Millisecond) {
			t.Fatalf("重置后 %s 的基线应≈base，实际偏差 %dms", uid, age)
		}
	}
	if h.applyDisconnectForfeit(&s, base.Add(time.Second)) {
		t.Fatal("基线重置后紧接着的 tick 不应判负")
	}
}

// TestMultiplayerLeaveUnaffected D3：1v1 之外的多人房保持既有行为（不判负、不写胜负历史）。
func TestMultiplayerLeaveUnaffected(t *testing.T) {
	_, r, db := newRuleFixesRouter(t)

	now := time.Now().UTC()
	session := model.MinigameSession{
		ID:             "s-d3-multi",
		GameType:       "doudizhu",
		SpaceID:        "space-1",
		HostID:         "alice",
		Status:         "playing",
		IsActive:       true,
		PlayersJSON:    `[{"userId":"alice"},{"userId":"bob"},{"userId":"carol"}]`,
		SpectatorsJSON: "[]",
		State:          marshalState(map[string]interface{}{"currentPlayer": "alice"}),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}

	w := postJSONAs(r, "/api/v1/minigames/leave", "alice", map[string]interface{}{"sessionId": session.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("leave 应 200，实际 %d: %s", w.Code, w.Body.String())
	}

	var got model.MinigameSession
	if err := db.First(&got, "id = ?", session.ID).Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if winner, _ := parseState(got.State)["winner"].(string); winner != "" {
		t.Fatalf("多人房离开不应产生判负胜者，实际 winner=%q", winner)
	}
	var hist int64
	db.Model(&model.MinigameHistory{}).Where("session_id = ?", session.ID).Count(&hist)
	if hist != 0 {
		t.Fatalf("多人房离开不应写胜负历史，实际 %d", hist)
	}
}
