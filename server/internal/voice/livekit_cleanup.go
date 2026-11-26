package voice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
)

// RoomDeleter 是 LiveKit 房间删除能力的最小接口（*lksdk.RoomServiceClient 天然满足）。
//
// 抽成接口有两个目的：
//  1. 让 channel 包通过 ChannelVoiceCleaner 反向注入，voice 不必依赖 channel；
//  2. 单测可以注入 fake——CI 环境没有真实 LiveKit，只能验证「调用/超时/错误分支」，
//     真机行为留在部署窗口验证（CHANGELOG 里标注未验证项）。
type RoomDeleter interface {
	DeleteRoom(ctx context.Context, req *livekit.DeleteRoomRequest) (*livekit.DeleteRoomResponse, error)
}

const (
	// livekitCleanupPerRoomTimeout 单个房间删除的超时。删除房间是低频管理操作，
	// 3s 足够覆盖一次正常 RPC；超时视为该房间清理失败，继续处理下一个。
	livekitCleanupPerRoomTimeout = 3 * time.Second
	// livekitCleanupMaxRooms 单次删除频道最多清理的房间数。正常数据下 1 个频道
	// 只对应 1 个语音房间；上限用于防御历史脏数据把一次删除拖成长尾。
	livekitCleanupMaxRooms = 20
	// livekitCallTimeout 单次 LiveKit 管理类 RPC 的超时（静音/踢人）。
	livekitCallTimeout = 3 * time.Second
	// livekitRetryAttempts 是幂等 RPC 的最大尝试次数（含首次）。
	livekitRetryAttempts = 2
	// livekitRetryBackoff 是两次尝试之间的退避。
	livekitRetryBackoff = 200 * time.Millisecond
)

// removeParticipantFromLiveKit 把参与者从 LiveKit 房间移除，带一次有界重试。
// 幂等性：目标不存在（not_found）视为成功，不重试。ctx 为 nil 时用 Background。
func (s *Service) removeParticipantFromLiveKit(ctx context.Context, roomName, identity string) error {
	if s == nil || s.roomClient == nil || roomName == "" || identity == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	for attempt := 1; attempt <= livekitRetryAttempts; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, livekitCallTimeout)
		_, err := s.roomClient.RemoveParticipant(callCtx, &livekit.RoomParticipantIdentity{
			Room:     roomName,
			Identity: identity,
		})
		cancel()
		if err == nil || isLiveKitNotFound(err) {
			return nil
		}
		lastErr = err
		if attempt < livekitRetryAttempts {
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(livekitRetryBackoff):
			}
		}
	}
	return lastErr
}

// SetRoomDeleter 注入房间删除实现（测试用）。传 nil 回落 s.roomClient。
func (s *Service) SetRoomDeleter(d RoomDeleter) { s.roomDeleter = d }

// roomDeleterOrDefault 返回实际使用的 RoomDeleter：显式注入优先，其次 LiveKit
// 客户端；LiveKit 未配置（自托管单机测试/未启用语音）时返回 nil，调用方跳过。
func (s *Service) roomDeleterOrDefault() RoomDeleter {
	if s == nil {
		return nil
	}
	if s.roomDeleter != nil {
		return s.roomDeleter
	}
	if s.roomClient != nil {
		return s.roomClient
	}
	return nil
}

// CleanupDeletedChannel 清理被删除频道在 LiveKit 侧的房间（H2/H12）。
//
// 调用时机：channel.Handler.DeleteChannel 的 DB 事务已提交之后。因此本函数
// **不参与删除事务、失败也不回滚删除**——错误只是交给 handler 记 WARN。
// 房间不存在按「已清理」处理（幂等：重复调用或 LiveKit 已自行回收都不算失败）。
func (s *Service) CleanupDeletedChannel(ctx context.Context, channelID string, livekitRooms []string) error {
	deleter := s.roomDeleterOrDefault()
	if deleter == nil || len(livekitRooms) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rooms := livekitRooms
	if len(rooms) > livekitCleanupMaxRooms {
		log.Printf("[voice] 频道 %s 关联房间数 %d 超过上限 %d，仅清理前 %d 个",
			channelID, len(rooms), livekitCleanupMaxRooms, livekitCleanupMaxRooms)
		rooms = rooms[:livekitCleanupMaxRooms]
	}

	var errs []error
	for _, roomName := range rooms {
		if roomName == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, livekitCleanupPerRoomTimeout)
		_, err := deleter.DeleteRoom(callCtx, &livekit.DeleteRoomRequest{Room: roomName})
		cancel()
		if err == nil {
			continue
		}
		if isLiveKitNotFound(err) {
			log.Printf("[voice] 清理频道 %s 时 LiveKit 房间 %s 已不存在，视为已清理: %v", channelID, roomName, err)
			continue
		}
		errs = append(errs, fmt.Errorf("delete livekit room %s: %w", roomName, err))
	}
	if len(errs) > 0 {
		return fmt.Errorf("channel %s livekit cleanup: %w", channelID, errors.Join(errs...))
	}
	return nil
}

// isLiveKitNotFound 判断 LiveKit 返回的「资源不存在」错误。
//
// lksdk 走 twirp，NotFound 的 Error() 形如 `twirp error not_found: room not found`。
// 这里只做字符串判定而不引入 twirp 依赖：删除房间对不存在的目标是幂等成功语义，
// 误判成失败只会多一条 WARN，不会造成数据问题；反之漏判会污染错误聚合。
func isLiveKitNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not_found") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "does not exist")
}
