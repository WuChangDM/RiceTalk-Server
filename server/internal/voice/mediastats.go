package voice

import (
	"time"

	"github.com/livekit/protocol/livekit"
)

// ===== T-P3C-06：房间媒体统计采集（码率/层数/丢包） =====
//
// 进程内快照表（非持久化）：并入 T-P3C-04 巡检循环每 15s 一轮，复用同一批
// ListParticipants 结果，不额外打 LiveKit。丢包 LiveKit 无服务端 per-track
// loss 数据源，由客户端经 POST /media-stats 上报（钳 [0,100]）。
//
// 口径：
//   - PublishVideoKbps：非 muted 视频轨按 Layers[].Bitrate 最大层求和
//     （simulcast 多层是同一份流的不同档位，只有最高层是实际目标码率上限，
//     与 T-P3C-04 巡检的 ΣLayers 全层求和口径不同——巡检要的是「全部档位
//     合计占用的带宽预算」，这里要的是「发布端实际目标码率」）。
//   - PublishAudioKbps：TrackInfo 无音频码率字段，按参与者数×64kbps 估算
//     （Opus 语音典型码率口径，含共享音频时偏高估——仅作氛围指标）。
//   - SubscribedVideoLayers：Σ参与者视频轨的 len(Layers)（非 simulcast 单轨=1）。
//   - 房间空了（ListParticipants 0 参与者）或 room_finished 时删 map 项防泄漏。

// RoomMediaStat 是单房间媒体统计快照。
type RoomMediaStat struct {
	RoomID                string    `json:"roomId"`
	PublishVideoKbps      uint32    `json:"publishVideoKbps"`
	PublishAudioKbps      uint32    `json:"publishAudioKbps"`
	SubscribedVideoLayers uint32    `json:"subscribedVideoLayers"`
	PacketLossPct         float64   `json:"packetLossPct"`
	UpdatedAt             time.Time `json:"updatedAt"`
}

// collectMediaStats 对单个房间做统计快照（participants 为 ListParticipants 结果，
// 可复用码率巡检那一批）。bizRoomID 是业务房间 ID（voice_rooms.id），lkParticipants
// 空时删除该房快照（房间空了防泄漏）。
func (s *Service) collectMediaStats(bizRoomID string, lkParticipants []*livekit.ParticipantInfo) {
	if len(lkParticipants) == 0 {
		s.statsMu.Lock()
		delete(s.roomStats, bizRoomID)
		s.statsMu.Unlock()
		return
	}

	stat := &RoomMediaStat{
		RoomID:    bizRoomID,
		UpdatedAt: time.Now().UTC(),
	}
	for _, p := range lkParticipants {
		hasAudio := false
		for _, tr := range p.Tracks {
			if tr.Type == livekit.TrackType_VIDEO {
				if tr.Muted {
					continue
				}
				var maxLayer uint32
				for _, layer := range tr.Layers {
					if layer.Bitrate > maxLayer {
						maxLayer = layer.Bitrate
					}
				}
				if maxLayer == 0 {
					// 无 layers 信息（非 simulcast 单轨）：MimeType video/ 视为有流，
					// 码率未知记 0，层数仍计 1。
				}
				stat.PublishVideoKbps += maxLayer / 1000
				stat.SubscribedVideoLayers += uint32(len(tr.Layers))
				if len(tr.Layers) == 0 {
					stat.SubscribedVideoLayers += 1
				}
			} else if tr.Type == livekit.TrackType_AUDIO {
				// 麦克风/共享音频都算「语音参与者音频」估算基数的一部分。
				if tr.Source == livekit.TrackSource_MICROPHONE || tr.Source == livekit.TrackSource_SCREEN_SHARE_AUDIO {
					hasAudio = true
				}
			}
		}
		if hasAudio {
			// PublishAudioKbps = 参与者数 × 64kbps 估算（Opus 典型口径），
			// TrackInfo 无音频码率字段，仅作氛围指标不做治理依据。
			stat.PublishAudioKbps += 64
		}
	}

	s.statsMu.Lock()
	s.roomStats[bizRoomID] = stat
	s.statsMu.Unlock()
}

// collectAllMediaStats 巡检每轮入口：按业务房间批量快照（rooms 与 lkResp 一一对应）。
func (s *Service) collectAllMediaStats(rooms []roomParticipants) {
	for _, rp := range rooms {
		s.collectMediaStats(rp.bizRoomID, rp.participants)
	}
}

// roomParticipants 是一轮巡检内单房间的配对结果（业务 ID + LiveKit 参与者列表）。
type roomParticipants struct {
	bizRoomID    string
	participants []*livekit.ParticipantInfo
}

// ReportPacketLoss 客户端上报丢包（HTTP 端点入口）。钳 [0,100] 后写入对应房间。
func (s *Service) ReportPacketLoss(roomID string, packetLossPct float64) {
	if packetLossPct < 0 {
		packetLossPct = 0
	}
	if packetLossPct > 100 {
		packetLossPct = 100
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	stat, ok := s.roomStats[roomID]
	if !ok {
		// 房间还没有巡检快照（LiveKit 未配置等）：建一条仅含丢包的最小快照。
		stat = &RoomMediaStat{RoomID: roomID, UpdatedAt: time.Now().UTC()}
		s.roomStats[roomID] = stat
	}
	stat.PacketLossPct = packetLossPct
	stat.UpdatedAt = time.Now().UTC()
}

// GetRoomMediaStats 返回全部房间媒体统计快照（RLock 拷贝）。
func (s *Service) GetRoomMediaStats() []RoomMediaStat {
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()
	out := make([]RoomMediaStat, 0, len(s.roomStats))
	for _, stat := range s.roomStats {
		out = append(out, *stat)
	}
	return out
}

// clearRoomMediaStats 按 LiveKit 房名清快照（room_finished webhook 入口）。
// webhook 侧拿到的是 LiveKit room name，先换算业务 ID 再删。
func (s *Service) clearRoomMediaStats(lkRoomName string) {
	bizID := roomNameToRoomID(lkRoomName)
	if bizID == "" {
		return
	}
	s.statsMu.Lock()
	delete(s.roomStats, bizID)
	s.statsMu.Unlock()
}

// mediaStatsEnabled 报告媒体统计采集是否启用（进程内快照恒可用）。
// 预留开关位：未来接入配置项时只改这里。
func (s *Service) mediaStatsEnabled() bool { return true }
