package doudizhu

import (
	"encoding/json"

	"ridgericetalk/features/minigames/internal/util"
)

// 斗地主权威结算与倍数规则（1.9.6-A1，task-140）。
//
// 设计要点：
//  1. 倍数**只由服务端计算**：炸弹/王炸在出牌校验通过后由服务端计数，
//     客户端 payload 里哪怕带 multiplier 也不读（不信任客户端倍数）。
//  2. 规则表集中为本文件常量，便于口径审计与单测（TestSettlementRuleTable）。
//  3. 结算结构与 state 契约见 openapi.yaml `DoudizhuHandResult`，一页说明见
//     仓库根 tests/deploy-window/doudizhu-state-契约.md。
const (
	// 叫分口径：0=不叫，1/2/3=叫分（叫分即底分，必须严格高于当前最高叫分才算「抢」）。
	ruleBidPass = 0
	ruleBidMin  = 1
	ruleBidMax  = 3

	// 倍数因子（各自 ×2）。
	multiplierBomb      = 2 // 炸弹（四张同点）
	multiplierRocket    = 2 // 王炸（双王）
	multiplierSpring    = 2 // 春天 / 反春
	multiplierShowCards = 2 // 明牌：项目当前无明牌动作，口径保留但不启用

	// landlordShare 为地主份额：地主赢 +2 份，两农民各 -1 份（反之亦然）。
	landlordShare = 2
)

// handResultDoc 是一局结束时的权威结算结构（写入 state.handResult）。
// 字段与客户端 buildMultiplierParts / buildSettlementDeltas 的入参对齐。
type handResultDoc struct {
	WinnerID      string         `json:"winnerId"`      // 赢家 userId
	WinnerRole    string         `json:"winnerRole"`    // landlord | farmers
	LandlordID    string         `json:"landlordId"`    // 地主 userId
	BaseScore     int            `json:"baseScore"`     // 底分 = 叫分（pendingScore）
	Bombs         int            `json:"bombs"`         // 炸弹次数（不含王炸）
	Rockets       int            `json:"rockets"`       // 王炸次数
	Spring        bool           `json:"spring"`        // 春天：地主赢且两农民一张未出
	AntiSpring    bool           `json:"antiSpring"`    // 反春：农民赢且地主仅出过一手
	Multiplier    int            `json:"multiplier"`    // 总倍数（炸弹/王炸/春天，不含底分）
	Score         int            `json:"score"`         // 单农民单位分 = BaseScore × Multiplier
	Deltas        map[string]int `json:"deltas"`        // userId → 本局得分变化（地主 ±2 份）
	Authoritative bool           `json:"authoritative"` // 恒 true：结算由服务端给出，客户端只读
}

// recordPlay 在出牌校验通过后记录炸弹/王炸计数、出牌次数与实时倍数。
// sells 为 resolvePlay 后的 ratel 牌（用于牌型判定）。
func (e *Engine) recordPlay(state map[string]interface{}, userID string, cards []card, sells ratelPokers) {
	bomb, rocket := classifyBombRocket(cards, sells)
	if bomb {
		state["bombs"] = stateInt(state, "bombs") + 1
	}
	if rocket {
		state["rockets"] = stateInt(state, "rockets") + 1
	}
	counts := playCountsMap(state)
	counts[userID]++
	state["playCounts"] = counts
	state["multiplier"] = liveMultiplier(state)
}

// liveMultiplier 是出牌阶段的实时倍数（炸弹/王炸各 ×2，不含春天/反春）。
func liveMultiplier(state map[string]interface{}) int {
	return intPow(multiplierBomb, stateInt(state, "bombs")) *
		intPow(multiplierRocket, stateInt(state, "rockets"))
}

// classifyBombRocket 判定一手牌是否为炸弹或王炸。
// 王炸 = 恰好两张且为大小王；炸弹 = ratel 判定的四张同点（ratelFacesBomb 亦覆盖王炸，
// 因此先判王炸再判炸弹）。
func classifyBombRocket(cards []card, sells ratelPokers) (bomb bool, rocket bool) {
	if len(cards) == 2 {
		small, big := 0, 0
		for _, c := range cards {
			switch c.Rank {
			case 16:
				small++
			case 17:
				big++
			}
		}
		if small == 1 && big == 1 {
			return false, true
		}
	}
	if len(cards) == 0 {
		return false, false
	}
	for _, f := range ratelParseFaces(sells) {
		if f.Type == ratelFacesBomb {
			return true, false
		}
	}
	return false, false
}

// settle 计算并返回权威结算结构（不修改 state，由调用方写入）。
//
// 规则：
//   - 底分 = 叫分（pendingScore，1..3）；
//   - 倍数 = 2^炸弹 × 2^王炸 × （春天/反春 ? 2 : 1）；
//   - 地主赢：地主 +2×底分×倍数，两农民各 −底分×倍数；农民赢则相反；
//   - 春天：地主赢且两个农民 playCounts 均为 0；
//   - 反春：农民赢且地主 playCounts == 1。
func (e *Engine) settle(state map[string]interface{}) handResultDoc {
	landlord, _ := state["landlord"].(string)
	winner, _ := state["winner"].(string)
	players := util.GetStringSlice(state, "players")
	counts := playCountsMap(state)

	landlordWin := winner != "" && winner == landlord
	role := "farmers"
	if landlordWin {
		role = "landlord"
	}
	var farmers []string
	for _, p := range players {
		if p != landlord {
			farmers = append(farmers, p)
		}
	}

	spring := false
	if landlordWin {
		spring = true
		for _, f := range farmers {
			if counts[f] > 0 {
				spring = false
				break
			}
		}
	}
	antiSpring := false
	if !landlordWin && landlord != "" && counts[landlord] == 1 {
		antiSpring = true
	}

	bombs := stateInt(state, "bombs")
	rockets := stateInt(state, "rockets")
	multiplier := intPow(multiplierBomb, bombs) * intPow(multiplierRocket, rockets)
	if spring || antiSpring {
		multiplier *= multiplierSpring
	}

	baseScore := stateInt(state, "pendingScore")
	if baseScore < ruleBidMin {
		baseScore = ruleBidMin // 理论不可达（无叫分不会进 play），兜底避免 0 分结算
	}
	score := baseScore * multiplier

	deltas := make(map[string]int, len(players))
	landlordDelta := score * landlordShare
	if !landlordWin {
		landlordDelta = -landlordDelta
	}
	if landlord != "" {
		deltas[landlord] = landlordDelta
	}
	for _, f := range farmers {
		if landlordWin {
			deltas[f] = -score
		} else {
			deltas[f] = score
		}
	}

	return handResultDoc{
		WinnerID:      winner,
		WinnerRole:    role,
		LandlordID:    landlord,
		BaseScore:     baseScore,
		Bombs:         bombs,
		Rockets:       rockets,
		Spring:        spring,
		AntiSpring:    antiSpring,
		Multiplier:    multiplier,
		Score:         score,
		Deltas:        deltas,
		Authoritative: true,
	}
}

// finishHand 在对局产生赢家后写入权威结算（幂等：已有 handResult 则不重算）。
func (e *Engine) finishHand(state map[string]interface{}) {
	if state["handResult"] != nil {
		return
	}
	winner, _ := state["winner"].(string)
	if winner == "" {
		return
	}
	if _, ok := state["landlord"].(string); !ok {
		return
	}
	if state["landlord"] == "" {
		return
	}
	result := e.settle(state)
	state["handResult"] = result
	state["multiplier"] = result.Multiplier
	state["winnerRole"] = result.WinnerRole
}

// stateInt 读取 state 中的整数字段，兼容 int / int64 / float64（JSON 往返）三种形态。
func stateInt(state map[string]interface{}, key string) int {
	switch v := state[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}

// playCountsMap 读取/初始化「各家非 pass 出牌次数」（JSON 往返后为 map[string]interface{}）。
func playCountsMap(state map[string]interface{}) map[string]int {
	if m, ok := state["playCounts"].(map[string]int); ok {
		return m
	}
	out := make(map[string]int)
	if raw, ok := state["playCounts"].(map[string]interface{}); ok {
		for k, v := range raw {
			switch n := v.(type) {
			case int:
				out[k] = n
			case float64:
				out[k] = int(n)
			}
		}
	}
	return out
}

// intPow 返回 base 的 exp 次幂（exp<0 视为 0 次幂 1）。
func intPow(base, exp int) int {
	if exp <= 0 {
		return 1
	}
	out := 1
	for i := 0; i < exp; i++ {
		out *= base
	}
	return out
}
