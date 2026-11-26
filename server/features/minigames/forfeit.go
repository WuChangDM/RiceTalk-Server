package minigames

import (
	"log"
	"time"

	"ridgericetalk/internal/model"
)

// D3（task-65）：1v1 判负（断线 / 离开）。
//
// 语义（Lead 拍板）：
//   - 仅 1v1 联机棋类（GameInfo.Players == 2 且 Online）；
//   - 「彻底离开」（显式 leave）→ 对手立即判胜；
//   - 「断线超时」：超过 60s 无心跳/动作 → 判负；窗口内重连（拉取状态或提交动作即心跳）不判负；
//   - 判负后对手获胜、走统一终局出口（写历史 + 权威计分），并广播 game_ended；
//   - 1v1 之外的多人房逻辑完全不变（仍走 Leave / cleanupStaleRooms 的既有分支）。
//
// 心跳载体：state["presence"] = {userId: unix 毫秒}，由 Action / GetState 顺带刷新（节流 15s），
// 不新增数据库列、不加迁移（task-65 明确禁止迁移）。
const (
	// disconnectGrace 断线重连宽限期：窗口内重连不判负。
	disconnectGrace = 60 * time.Second
	// presenceHeartbeat 心跳写回节流：避免每次轮询都写库。
	presenceHeartbeat = 15 * time.Second
)

const presenceKey = "presence"

// is1v1Game 判断是否为 1v1 联机对局（仅棋类：井字棋/国际象棋/中国象棋/五子棋）。
func is1v1Game(gameType string) bool {
	info, ok := getGameInfo(gameType)
	return ok && info.Online && info.Players == 2
}

// presenceOf 读取 state 内的心跳表（userId → unix 毫秒）。
func presenceOf(state map[string]interface{}) map[string]int64 {
	out := make(map[string]int64)
	raw, ok := state[presenceKey].(map[string]interface{})
	if !ok {
		return out
	}
	for uid, v := range raw {
		switch n := v.(type) {
		case float64:
			out[uid] = int64(n)
		case int64:
			out[uid] = n
		case int:
			out[uid] = int64(n)
		}
	}
	return out
}

// touchPresence 刷新某玩家的心跳；返回是否需要把 state 写回（节流窗口内返回 false）。
func touchPresence(state map[string]interface{}, userID string, now time.Time) bool {
	if userID == "" {
		return false
	}
	nowMs := now.UnixMilli()
	current := presenceOf(state)
	if last, ok := current[userID]; ok && nowMs-last < presenceHeartbeat.Milliseconds() {
		return false
	}
	current[userID] = nowMs
	raw := make(map[string]interface{}, len(current))
	for uid, ms := range current {
		raw[uid] = ms
	}
	state[presenceKey] = raw
	return true
}

// forfeit1v1 把 1v1 对局判给 winnerID。
// reason："opponent_left"（显式离开）/ "disconnect_timeout"（断线超时）。
// 返回 true 表示已成功落库并完成结算（调用方不应再走普通 Leave/超时逻辑）。
func (h *Handler) forfeit1v1(session *model.MinigameSession, winnerID, loserID, reason string) bool {
	now := time.Now().UTC()
	state := parseState(session.State)
	state["winner"] = winnerID
	state["endReason"] = reason
	state["forfeitBy"] = loserID
	prevState := session.State
	session.State = marshalState(state)
	session.Status = "ended"
	session.UpdatedAt = now
	if err := h.persistSessionState(session, prevState); err != nil {
		return false
	}
	// 统一终局出口：写历史 + 权威计分（棋类胜场 +1）。
	if err := h.finishGame(session, winnerID, false); err != nil {
		log.Printf("[minigames] 结算权威计分失败 session=%s game=%s winner=%s: %v",
			session.ID, session.GameType, winnerID, err)
	}
	h.broadcastToRoom(session.ID, map[string]interface{}{
		"gameId":    session.ID,
		"eventType": "game_ended",
		"winnerId":  winnerID,
		"reason":    reason,
		"status":    "ended",
	})
	return true
}

// persistPresence 把心跳表写回 session.State（乐观锁）。
// 返回 false 表示本轮没有写入成功（并发动作抢先更新了 state），调用方应直接跳过本轮判定。
func (h *Handler) persistPresence(session *model.MinigameSession, state map[string]interface{}, presence map[string]int64) bool {
	raw := make(map[string]interface{}, len(presence))
	for uid, ms := range presence {
		raw[uid] = ms
	}
	state[presenceKey] = raw
	prev := session.State
	session.State = marshalState(state)
	if err := h.persistSessionState(session, prev); err != nil {
		// 乐观锁冲突属正常竞态；必须留痕，不能静默吞掉（规则 1）。
		log.Printf("[minigames] 写回心跳基线失败 session=%s: %v", session.ID, err)
		session.State = prev
		return false
	}
	return true
}

// applyDisconnectForfeit 检查 1v1 对局是否有人超过宽限期未心跳；有则判负并返回 true。
// 由 tickTimedGames 每 2s 调用一次。
func (h *Handler) applyDisconnectForfeit(session *model.MinigameSession, now time.Time) bool {
	if session.Status != "playing" || !is1v1Game(session.GameType) {
		return false
	}
	players := parsePlayers(session.PlayersJSON)
	if len(players) != 2 {
		return false
	}
	state := parseState(session.State)
	presence := presenceOf(state)
	nowMs := now.UnixMilli()
	graceMs := disconnectGrace.Milliseconds()

	// T6-C2：每个玩家都必须有计时起点。
	// 旧实现「presence 里没有该玩家就 continue」，导致从不轮询 GetState 的挂机者永不超时：
	// curl 挂机即胜，两个账号互相挂机还能循环刷胜场。
	// 这里给首见玩家补一个「现在」基线（本轮不判负），之后按正常宽限期推进。
	seeded := false
	for _, p := range players {
		uid, _ := p["userId"].(string)
		if uid == "" {
			continue
		}
		if _, ok := presence[uid]; ok {
			continue
		}
		presence[uid] = nowMs
		seeded = true
	}
	if seeded && !h.persistPresence(session, state, presence) {
		return false
	}

	stale := make([]int, 0, 2)
	for i, p := range players {
		uid, _ := p["userId"].(string)
		if uid == "" {
			continue
		}
		last, ok := presence[uid]
		if !ok {
			continue
		}
		if nowMs-last > graceMs {
			stale = append(stale, i)
		}
	}
	if len(stale) == 0 {
		return false
	}
	if len(stale) > 1 {
		// T6-C1：双方同时超时（典型场景：服务端重启后 presence 时间戳整体过期）。
		// 旧实现按遍历顺序把 players[0]（房主）先判负，等于房主白送一负。
		// 这里重置双方基线、不判负；双方都真掉线的对局由 cleanupStaleRooms 的
		// 「playing 2 小时无动作」回收兜底（handler.go:1245）。
		for _, i := range stale {
			if uid, _ := players[i]["userId"].(string); uid != "" {
				presence[uid] = nowMs
			}
		}
		if h.persistPresence(session, state, presence) {
			log.Printf("[minigames] 1v1 双方同时断线超时，重置心跳基线不判负 session=%s game=%s",
				session.ID, session.GameType)
		}
		return false
	}
	i := stale[0]
	uid, _ := players[i]["userId"].(string)
	other, _ := players[1-i]["userId"].(string)
	if uid == "" || other == "" {
		return false
	}
	return h.forfeit1v1(session, other, uid, "disconnect_timeout")
}
