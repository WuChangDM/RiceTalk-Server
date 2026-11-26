package voice

import (
	"context"
	"log"
	"time"

	"github.com/livekit/protocol/livekit"

	"ridgericetalk/internal/model"
)

// ===== T-P3C-04：房间级视频码率上限巡检（SFU 超限降层） =====
//
// token metadata（T-P3C-03）只做告知通道；真正在 SFU 侧执行的是本巡检：
// 每 15s 一轮，遍历 DB 活跃语音房，ListParticipants 累加各房视频轨目标码率
// （TrackInfo.Layers[].Bitrate），超过房间上限（resolveVideoCap 现读，admin
// 改值 15s 内生效）且 enforced 时，对超限参与者 UpdateParticipant 收紧
// CanPublishSources 剥夺 SCREEN_SHARE 发布权（SFU 随即 unpublish 其共享轨）；
// 下一轮 sum<=cap 时再 UpdateParticipant 加回 SCREEN_SHARE，防共享端永久哑火。
//
// roomClient 未配置（lkRoomSvc==nil）或 LiveKit 不可达时静默跳过，不误伤。

// RoomService 是视频码率巡检所需的 LiveKit RoomService 能力面（测试注 fake，
// 照 roomDeleter 注入模式）。
type RoomService interface {
	ListParticipants(ctx context.Context, req *livekit.ListParticipantsRequest) (*livekit.ListParticipantsResponse, error)
	UpdateParticipant(ctx context.Context, req *livekit.UpdateParticipantRequest) (*livekit.ParticipantInfo, error)
}

// videoCapInterval 巡检节奏。超限处罚与恢复的最长延迟都由它决定；15s 是
// 「admin 改值即时生效」与 LiveKit RPC 压力的折中。
const videoCapInterval = 15 * time.Second

// injectRoomService 装配期注入：roomClient 非 nil 时以其作为巡检实现。
// 测试可直接 setServiceRoomService 注 fake。
func (s *Service) injectRoomService() {
	if s.roomClient != nil {
		s.lkRoomSvc = s.roomClient
	}
}

// EnforceVideoCapLoop 巡检主循环（app.go safeGo 挂载）。ctx 取消即退出。
func (s *Service) EnforceVideoCapLoop(ctx context.Context) {
	ticker := time.NewTicker(videoCapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.enforceVideoCap(ctx); err != nil {
				log.Printf("[voice] video cap: round failed: %v", err)
			}
		}
	}
}

// enforceVideoCap 跑一轮巡检。返回 error 仅表示本轮中断（如下一轮重试）；
// 单房失败记录后继续其余房间。
func (s *Service) enforceVideoCap(ctx context.Context) error {
	if s.lkRoomSvc == nil {
		return nil // 未配置 LiveKit：静默跳过（验收 4）
	}
	capKbps, enforced, policy := s.resolveVideoCap()
	// cap=0 表示「不限」，本轮不处罚（验收 4：cap=0 时调用次数==0）。
	// 注意：来源策略抢占（T-P3C-05）与媒体统计（T-P3C-06）独立于码率上限——
	// 即使 enforced=false/不限码率也照常巡检（统计永远要采集）。
	if !enforced && !s.mediaStatsEnabled() {
		return nil
	}

	var rooms []model.VoiceRoom
	if err := s.db.Find(&rooms).Error; err != nil {
		return err
	}
	for _, room := range rooms {
		lkRoom := room.LiveKitRoom
		if lkRoom == "" {
			continue
		}
		resp, err := s.lkRoomSvc.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: lkRoom})
		if err != nil {
			// LiveKit 不可达/房间不存在：跳过该房，下轮再试，不误伤。
			log.Printf("[voice] video cap: room=%s list participants: %v", lkRoom, err)
			continue
		}
		// T-P3C-06：媒体统计快照（每轮复用本批 ListParticipants，不额外打 LiveKit）。
		if s.mediaStatsEnabled() {
			s.collectMediaStats(room.ID, resp.Participants)
		}
		if !enforced {
			continue
		}
		// T-P3C-05：运行中抢占（screen_first/game_first 多共享互斥）。
		s.enforceSourcePolicyPreemption(ctx, lkRoom, room.ID, resp.Participants, policy)
		// cap=0（不限）跳过码率处罚，但策略抢占已完成。
		if capKbps <= 0 {
			continue
		}
		s.enforceRoomCap(ctx, lkRoom, resp.Participants, capKbps)
	}
	return nil
}

// enforceRoomCap 对单个房间执行超限判定与双向往返。
// sumKbps：全房 Type==VIDEO 轨的 Layers[].Bitrate 求和（目标码率口径）。
// 超限 → 剥夺房内每个「有视频轨」参与者的 SCREEN_SHARE 发布权；
// 回落 → 加回 SCREEN_SHARE（仅对上一轮被剥夺者，避免无谓 RPC 打扰正常参与者）。
func (s *Service) enforceRoomCap(ctx context.Context, lkRoom string, participants []*livekit.ParticipantInfo, capKbps int) {
	var sumKbps uint64
	videoPublishers := make(map[string]bool) // 有视频轨的参与者 identity
	for _, p := range participants {
		hasVideo := false
		for _, tr := range p.Tracks {
			if tr.Type != livekit.TrackType_VIDEO {
				continue
			}
			hasVideo = true
			for _, layer := range tr.Layers {
				sumKbps += uint64(layer.Bitrate) / 1000
			}
		}
		if hasVideo {
			videoPublishers[p.Identity] = true
		}
	}

	if sumKbps > uint64(capKbps) {
		// 超限：剥夺所有视频发布者的 SCREEN_SHARE 发布权（降层到仅麦克风）。
		for identity := range videoPublishers {
			if err := s.restrictSharePublish(ctx, lkRoom, identity, false); err != nil {
				log.Printf("[voice] video cap: room=%s restrict %s: %v", lkRoom, identity, err)
				continue
			}
			log.Printf("[voice] video cap: room=%s identity=%s sum=%dkbps cap=%dkbps restricted", lkRoom, identity, sumKbps, capKbps)
		}
		return
	}

	// 未超限：恢复上一轮被剥夺者（防共享端永久哑火）。
	s.restrictedMu.Lock()
	ids := make([]string, 0, len(s.restrictedPublishers[lkRoom]))
	for identity := range s.restrictedPublishers[lkRoom] {
		ids = append(ids, identity)
	}
	s.restrictedMu.Unlock()

	for _, identity := range ids {
		if err := s.restrictSharePublish(ctx, lkRoom, identity, true); err != nil {
			log.Printf("[voice] video cap: room=%s restore %s: %v", lkRoom, identity, err)
			continue
		}
		log.Printf("[voice] video cap: room=%s identity=%s sum=%dkbps cap=%dkbps restored", lkRoom, identity, sumKbps, capKbps)
	}
}

// restrictSharePublish 对单个参与者收紧/恢复发布源。restrict=false 时
// CanPublishSources 仅 MICROPHONE（剥夺 SCREEN_SHARE）；restore=true 时
// 显式加回全部常规源含 SCREEN_SHARE（卡面验收 3 口径：恢复后 CanPublishSources
// 重新含 SCREEN_SHARE——客户端无需重连换 token 即可再开共享）。
// 成功后同步维护 restrictedPublishers 记录（仅巡检自己剥夺的参与者才恢复，
// 不打扰 token 侧本来就没限、或由其它机制管理的参与者）。
func (s *Service) restrictSharePublish(ctx context.Context, lkRoom, identity string, restore bool) error {
	perm := &livekit.ParticipantPermission{
		CanSubscribe:   true,
		CanPublish:     true,
		CanPublishData: true,
	}
	if restore {
		perm.CanPublishSources = []livekit.TrackSource{
			livekit.TrackSource_CAMERA,
			livekit.TrackSource_MICROPHONE,
			livekit.TrackSource_SCREEN_SHARE,
			livekit.TrackSource_SCREEN_SHARE_AUDIO,
		}
	} else {
		perm.CanPublishSources = []livekit.TrackSource{livekit.TrackSource_MICROPHONE}
	}
	_, err := s.lkRoomSvc.UpdateParticipant(ctx, &livekit.UpdateParticipantRequest{
		Room:       lkRoom,
		Identity:   identity,
		Permission: perm,
	})
	if err != nil {
		return err
	}
	s.restrictedMu.Lock()
	if restore {
		delete(s.restrictedPublishers[lkRoom], identity)
	} else {
		if s.restrictedPublishers[lkRoom] == nil {
			s.restrictedPublishers[lkRoom] = make(map[string]bool)
		}
		s.restrictedPublishers[lkRoom][identity] = true
	}
	s.restrictedMu.Unlock()
	return nil
}
