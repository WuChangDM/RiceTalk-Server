package voice

import (
	"context"
	"log"
	"time"

	"github.com/livekit/protocol/livekit"

	"ridgericetalk/core/errors"
	"ridgericetalk/internal/model"
)

// ===== T-P3C-05：来源策略（screen_first / game_first / coexist） =====
//
// 现状语义（卡面核查）：服务端无「小游戏视频」独立发布通道，游戏画面上房间
// 靠的是用户开屏幕共享——所以「共享 vs 游戏」优先级落在现有实体上就是同房间
// SCREEN_SHARE 视频源之间的互斥与让位。
//
// 三条策略（policy 每轮随 resolveVideoCap 现读，admin 改值 15s 内生效）：
//   - coexist：现状不拦截（默认）。
//   - screen_first：若房间已有活跃共享会话，后进者的 :share token 拒发
//     （SCREEN_SHARE_ALREADY_ACTIVE，409）；game_first 同语义（占位：待小游戏
//     视频轨真接入后在 parseSharePolicy seam 扩展游戏会话维度）。
//   - game_first：暂映射为 screen_first 同语义。
//
// 运行中抢占（绕过 token 拦截的直连兜底）：并入 T-P3C-04 巡检循环，同房
// SCREEN_SHARE 轨发布身份 >1 且 policy!=coexist 时，保留最早 StartedAt 会话
// 对应身份，RemoveParticipant 其余 :share 身份并级联收 DB（endActiveScreenShares）。

// enforceShareSourcePolicy 在 GenerateTokenWithIdentity 签发 :share 虚身份
// token 前调用：policy!=coexist 且房间已有活跃共享会话时拒发。
// roomID 为业务房间 ID（voice_rooms.id），identity 已过 validateVirtualIdentity。
func (s *Service) enforceShareSourcePolicy(roomID, identity string) error {
	_, _, policy := s.resolveVideoCap()
	if policy == "" || policy == "coexist" {
		return nil
	}
	// 只拦 :share 虚身份（语音/文本身份不受影响）。
	if len(identity) <= len(ShareIdentitySuffix) || identity[len(identity)-len(ShareIdentitySuffix):] != ShareIdentitySuffix {
		return nil
	}
	var activeCount int64
	if err := s.db.Model(&model.ScreenShareSession{}).
		Where("channel_id = ? AND active = ?", roomID, true).
		Count(&activeCount).Error; err != nil {
		return errors.ErrInternal
	}
	if activeCount > 0 {
		return errors.New(errors.SCREEN_SHARE_ALREADY_ACTIVE, "source policy "+policy+": an active screen share already exists on this channel")
	}
	return nil
}

// enforceSourcePolicyPreemption 巡检运行中抢占（每轮与码率巡检共用
// ListParticipants 结果）。policy==coexist 或 :share 发布身份 <=1 时直接返回。
// 保留最早 StartedAt 会话对应身份，其余 RemoveParticipant + endActiveScreenShares。
func (s *Service) enforceSourcePolicyPreemption(ctx context.Context, lkRoom, bizRoomID string, participants []*livekit.ParticipantInfo, policy string) {
	if policy == "" || policy == "coexist" {
		return
	}
	shareSuffix := ShareIdentitySuffix
	var sharePublishers []string
	for _, p := range participants {
		for _, tr := range p.Tracks {
			if tr.Type == livekit.TrackType_VIDEO && tr.Source == livekit.TrackSource_SCREEN_SHARE {
				sharePublishers = append(sharePublishers, p.Identity)
				break
			}
		}
	}
	if len(sharePublishers) <= 1 {
		return
	}

	keeper, err := s.oldestShareSessionUser(bizRoomID)
	if err != nil || keeper == "" {
		// 查不到会话归属（脏数据/直连绕过 Start）：保守不动，记日志待人工。
		log.Printf("[voice] source policy: room=%s %d share publishers but no session owner, skip", lkRoom, len(sharePublishers))
		return
	}

	keeperIdentity := keeper + shareSuffix
	for _, identity := range sharePublishers {
		if identity == keeperIdentity {
			continue
		}
		uid := identity[:len(identity)-len(shareSuffix)]
		s.preemptSharePublisher(ctx, lkRoom, bizRoomID, uid, identity, keeper, policy)
	}
}

// oldestShareSessionUser 查该房间最早 StartedAt 的活跃共享会话归属用户。
func (s *Service) oldestShareSessionUser(bizRoomID string) (string, error) {
	var sess model.ScreenShareSession
	err := s.db.Where("channel_id = ? AND active = ?", bizRoomID, true).
		Order("started_at ASC").First(&sess).Error
	if err != nil {
		return "", err
	}
	return sess.UserID, nil
}

// preemptSharePublisher 踢出被抢占者的 :share LiveKit 连接并级联收 DB 会话。
func (s *Service) preemptSharePublisher(ctx context.Context, lkRoom, bizRoomID, uid, identity, keeper, policy string) {
	if s.removeShareParticipant != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		s.removeShareParticipant(cctx, lkRoom, identity)
		cancel()
	}
	// 级联结束该用户全部活跃共享会话（kicker 传 nil：LiveKit 连接上面已移除）。
	endActiveScreenShares(s.db, s.hub, uid, bizRoomID, "source_policy_preempt", nil)
	log.Printf("[voice] source policy: room=%s policy=%s preempted=%s keeper=%s", lkRoom, policy, identity, keeper)
}
