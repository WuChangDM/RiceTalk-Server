package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"gorm.io/gorm"

	"ridgericetalk/core/errors"
	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/config"
	gormrepo "ridgericetalk/internal/infra/gorm"
	"ridgericetalk/internal/model"
	"ridgericetalk/internal/realtime"
	"ridgericetalk/internal/repositories"
)

// Service handles voice business logic
// SfxTrigger is the seam the sfx module implements so voice can fire entrance/exit
// sounds without importing sfx (avoids a package cycle). All guards (dedup, binding
// lookup, bot filtering) live inside the sfx implementation.
type SfxTrigger interface {
	TriggerJoin(userID, roomID string)
	TriggerLeave(userID, roomID string)
}

type Service struct {
	db                   *gorm.DB
	cfg                  *config.Config
	hub                  *realtime.Hub
	roomClient           *lksdk.RoomServiceClient
	egressClient         *lksdk.EgressClient
	voiceRoomRepo        repositories.VoiceRoomRepository
	voiceParticipantRepo repositories.VoiceParticipantRepository
	sfx                  SfxTrigger
	// roomDeleter 是 LiveKit 删除房间能力的注入口（测试用 fake）；为 nil 时
	// CleanupDeletedChannel 回落到 roomClient，二者都为 nil 则跳过清理。
	roomDeleter RoomDeleter
	// lkRoomSvc 是视频码率巡检（T-P3C-04 videocap.go）的 LiveKit 能力面：
	// NewService 时注入 roomClient，测试注入 fake；nil 时巡检静默跳过。
	lkRoomSvc RoomService
	// removeShareParticipant 是来源策略抢占（T-P3C-05）的移除参与者 seam：
	// NewService 时由 roomClient 装配，测试注入 fake 记录调用；nil 时跳过 RPC。
	removeShareParticipant func(ctx context.Context, room, identity string)
	// statsMu/roomStats 是房间媒体统计快照表（T-P3C-06 mediastats.go，进程内非持久化）。
	statsMu   sync.RWMutex
	roomStats map[string]*RoomMediaStat
	// restrictedMu/restrictedPublishers 记录巡检自己剥夺过 SCREEN_SHARE 的
	// 参与者（room -> identities），用于超限回落后的精准恢复。
	restrictedMu         sync.Mutex
	restrictedPublishers map[string]map[string]bool
}

// SetSfxTrigger injects the sfx trigger (called once during app wiring).
func (s *Service) SetSfxTrigger(t SfxTrigger) { s.sfx = t }

// NewService creates a new voice service with default GORM-backed repositories.
// Use NewServiceWithRepos to inject mock repositories.
func NewService(db *gorm.DB, cfg *config.Config, hub *realtime.Hub) *Service {
	s := &Service{
		db:                   db,
		cfg:                  cfg,
		hub:                  hub,
		voiceRoomRepo:        gormrepo.NewGormVoiceRoomRepository(db),
		voiceParticipantRepo: gormrepo.NewGormVoiceParticipantRepository(db),
		restrictedPublishers: make(map[string]map[string]bool),
		roomStats:           make(map[string]*RoomMediaStat),
	}
	// Initialize LiveKit service clients if configured
	if cfg.LiveKitURL != "" && cfg.LiveKitAPIKey != "" && cfg.LiveKitAPISecret != "" {
		s.roomClient = lksdk.NewRoomServiceClient(cfg.LiveKitURL, cfg.LiveKitAPIKey, cfg.LiveKitAPISecret)
		s.egressClient = lksdk.NewEgressClient(cfg.LiveKitURL, cfg.LiveKitAPIKey, cfg.LiveKitAPISecret)
	}
	s.injectRoomService() // T-P3C-04：roomClient 非 nil 时注入巡检能力面
	s.injectShareRemover()
	return s
}

// injectShareRemover 装配期注入来源策略抢占用 RemoveParticipant 闭包
// （roomClient 非 nil 时以其为底；测试直接赋 removeShareParticipant）。
func (s *Service) injectShareRemover() {
	if s.roomClient == nil {
		return
	}
	s.removeShareParticipant = func(ctx context.Context, room, identity string) {
		_, _ = s.roomClient.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{
			Room:     room,
			Identity: identity,
		})
	}
}

// NewServiceWithRepos creates a new voice service with the given repositories.
func NewServiceWithRepos(db *gorm.DB, cfg *config.Config, hub *realtime.Hub, voiceRoomRepo repositories.VoiceRoomRepository, voiceParticipantRepo repositories.VoiceParticipantRepository) *Service {
	s := &Service{
		db:                   db,
		cfg:                  cfg,
		hub:                  hub,
		voiceRoomRepo:        voiceRoomRepo,
		voiceParticipantRepo: voiceParticipantRepo,
		restrictedPublishers: make(map[string]map[string]bool),
		roomStats:           make(map[string]*RoomMediaStat),
	}
	if voiceRoomRepo == nil {
		s.voiceRoomRepo = gormrepo.NewGormVoiceRoomRepository(db)
	}
	if voiceParticipantRepo == nil {
		s.voiceParticipantRepo = gormrepo.NewGormVoiceParticipantRepository(db)
	}
	if cfg.LiveKitURL != "" && cfg.LiveKitAPIKey != "" && cfg.LiveKitAPISecret != "" {
		s.roomClient = lksdk.NewRoomServiceClient(cfg.LiveKitURL, cfg.LiveKitAPIKey, cfg.LiveKitAPISecret)
		s.egressClient = lksdk.NewEgressClient(cfg.LiveKitURL, cfg.LiveKitAPIKey, cfg.LiveKitAPISecret)
	}
	return s
}

// GetStatus returns voice service status
func (s *Service) GetStatus() map[string]interface{} {
	return map[string]interface{}{
		"status":      "ready",
		"livekit_url": s.cfg.LiveKitURLForClient(),
	}
}

// roomName returns the LiveKit room name for a voice room ID.
func roomName(roomID string) string {
	return "rrt-room-" + roomID
}

// getVoiceRoomByID fetches a voice room by its primary key.
func (s *Service) getVoiceRoomByID(roomID string) (*model.VoiceRoom, error) {
	room, err := s.voiceRoomRepo.GetByID(context.Background(), roomID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, errors.New(errors.VOICE_ROOM_NOT_FOUND, "voice room not found")
		}
		return nil, errors.ErrInternal
	}
	return room, nil
}

// findOrCreateVoiceRoom returns an existing VoiceRoom or auto-creates one.
// Auto-creation is supported when roomID matches an existing channel; in that
// case the new room inherits the channel's space and quality settings and binds
// to the channel. This preserves backward compatibility for clients that still
// pass a channel ID as the room identifier while keeping the service centred on
// VoiceRoom as the source of truth.
func (s *Service) findOrCreateVoiceRoom(roomID string) (*model.VoiceRoom, error) {
	var room model.VoiceRoom
	if err := s.db.First(&room, "id = ?", roomID).Error; err == nil {
		return &room, nil
	} else if err != gorm.ErrRecordNotFound {
		return nil, errors.ErrInternal
	}

	// Reuse an existing room bound to this channel (e.g. an independently-created
	// room whose ID differs from the channel ID). This prevents duplicate-room
	// creation and keeps the token/DB state consistent with the actual room.
	if err := s.db.First(&room, "bind_channel_id = ?", roomID).Error; err == nil {
		return &room, nil
	} else if err != gorm.ErrRecordNotFound {
		return nil, errors.ErrInternal
	}

	// Fallback: if roomID refers to a channel, provision an independent room.
	var channel model.Channel
	if err := s.db.First(&channel, "id = ?", roomID).Error; err == nil {
		quality := channel.VoiceQuality
		if quality == "" {
			quality = "standard"
		}
		bind := channel.ID
		room = model.VoiceRoom{
			ID:            roomID,
			SpaceID:       channel.SpaceID,
			BindChannelID: &bind,
			LiveKitRoom:   roomName(roomID),
			Quality:       quality,
		}
		if err := s.db.Create(&room).Error; err != nil {
			return nil, errors.New(errors.VOICE_SERVICE_UNAVAILABLE, "failed to create voice room: "+err.Error())
		}
		return &room, nil
	} else if err != gorm.ErrRecordNotFound {
		return nil, errors.ErrInternal
	}

	return nil, errors.New(errors.VOICE_ROOM_NOT_FOUND, "voice room not found")
}

// GenerateToken creates a LiveKit-compatible token for a user to join a voice room.
// Uses LiveKit's official auth package (go-jose signing, correct claim structure).
func (s *Service) GenerateToken(userID, username, role, roomID string) (string, error) {
	return s.GenerateTokenWithIdentity(userID, username, role, roomID, "")
}

// GenerateTokenWithIdentity 支持自定义 identity（屏幕共享原生模块以 {uid}:share
// 虚身份加入房间，与 renderer 主身份共存）。identity 为空时退化为 userID（现状行为）。
// userID 始终是真实用户 ID：空间成员校验、越权校验都以它为准，identity 只影响
// 签进 token 的 identity 字段。
//
// Deprecated（T-P42-02）：屏幕共享发布已并入 NAE 语音会话（客户端 native-voice:share*
// 命令通道，共享轨挂 {uid}:voice-native 会话身份），不再请求 {uid}:share 独立 token。
// 本方法与 {uid}:share 相关分支为兼容期旧客户端保留一版，下一版本随虚身份一并移除。
func (s *Service) GenerateTokenWithIdentity(userID, username, role, roomID, identity string) (string, error) {
	// 诊断日志：确认共享双轨虚身份 token 请求是否带上 identity（排查连接重建）
	if identity != "" {
		log.Printf("[voice] GenerateTokenWithIdentity user=%s room=%s identity=%s", userID, roomID, identity)
	}
	if identity == "" {
		identity = userID
	}
	if err := validateVirtualIdentity(identity, userID); err != nil {
		return "", err
	}

	room, err := s.findOrCreateVoiceRoom(roomID)
	if err != nil {
		return "", err
	}

	// T-P3C-05：来源策略拦截——screen_first/game_first 且房间已有活跃共享时，
	// 后进者的 :share 虚身份 token 拒发（普通身份不受影响）。
	if identity == userID+ShareIdentitySuffix {
		if err := s.enforceShareSourcePolicy(room.ID, identity); err != nil {
			return "", err
		}
	}

	// Verify user is a member of the space (OWNER and ADMIN are always allowed).
	if role != "OWNER" && role != "ADMIN" {
		var memberCount int64
		if err := s.db.Model(&model.Membership{}).Where("space_id = ? AND user_id = ?", room.SpaceID, userID).Count(&memberCount).Error; err != nil {
			return "", errors.ErrInternal
		}
		if memberCount == 0 {
			return "", errors.ErrForbidden
		}
	}

	quality := room.Quality
	if quality == "" {
		quality = "standard"
	}

	// T-P3C-03：房间级视频码率上限与来源策略（metadata 告知通道+共享虚身份发布源收紧）。
	capKbps, enforced, policy := s.resolveVideoCap()

	lkRoom := room.LiveKitRoom
	if lkRoom == "" {
		lkRoom = roomName(room.ID)
	}

	// 登录名 username 已退役（仅开发/运维定位用），token 的 name claim 必须用
	// 显示名 displayName——否则观看端会显示登录名（如 "alice"）而非 "爱丽丝"。
	// 非真实用户（bot 等）查库失败时回退传入的 username。
	tokenName := username
	var nameUser model.User
	if err := s.db.Select("display_name", "username").First(&nameUser, "id = ?", userID).Error; err == nil {
		if nameUser.DisplayName != "" {
			tokenName = nameUser.DisplayName
		} else if nameUser.Username != "" {
			tokenName = nameUser.Username
		}
	}

	at := auth.NewAccessToken(s.cfg.LiveKitAPIKey, s.cfg.LiveKitAPISecret)
	metadataMap := map[string]string{
		"voice_quality":       quality,
		"video_max_kbps":      strconv.Itoa(capKbps),
		"video_source_policy": policy,
	}
	if enforced {
		metadataMap["video_cap_enforced"] = "true"
	}
	// T-P42-05（DES-20261124-01）：口令房在 token metadata 标记 e2ee_passphrase，
	// 客户端据此前置口令弹窗并派生 E2EE 密钥（NAE 原生全轨加密）。
	// 仅按房间生效，无全局开关（2.2.0 的 LiveKitE2EEEnabled 配置项不恢复）。
	if room.E2EEPassphraseEnabled {
		metadataMap["e2ee_enabled"] = "true"
	}
	metadata, _ := json.Marshal(metadataMap)
	grant := &auth.VideoGrant{
		RoomJoin:       true,
		Room:           lkRoom,
		CanPublish:     boolPtr(true),
		CanSubscribe:   boolPtr(true),
		CanPublishData: boolPtr(true),
	}
	// T-P3C-03：屏幕共享虚身份收紧发布源（SCREEN_SHARE/SCREEN_SHARE_AUDIO）——
	// enforced 时共享端只能发共享类轨；常规身份（语音/文本）不设限（P3-c 只治视频）。
	if enforced && (identity == userID+ShareIdentitySuffix) {
		grant.SetCanPublishSources([]livekit.TrackSource{
			livekit.TrackSource_SCREEN_SHARE,
			livekit.TrackSource_SCREEN_SHARE_AUDIO,
		})
	}
	at.SetIdentity(identity).
		SetName(tokenName).
		SetValidFor(8 * time.Minute).
		SetMetadata(string(metadata)).
		SetVideoGrant(grant)

	tokenString, err := at.ToJWT()
	if err != nil {
		return "", errors.New(errors.VOICE_SERVICE_UNAVAILABLE, "failed to generate voice token: "+err.Error())
	}

	// Persist the latest room metadata. A failure here is non-fatal for the caller
	// (the LiveKit token has already been generated) but we log it so
	// operators can detect persistent DB issues.
	room.LiveKitRoom = lkRoom
	if err := s.db.Save(room).Error; err != nil {
		return "", errors.New(errors.VOICE_SERVICE_UNAVAILABLE, "failed to record voice room: "+err.Error())
	}

	return tokenString, nil
}

func boolPtr(b bool) *bool {
	return &b
}

// resolveVideoCap 读房间级视频码率上限（T-P3C-03）：直接读 AdminConfig 单行
// （voice 包不经 admin 包，避免循环依赖）；无行/查询失败回落 config 侧值。
// 返回 (capKbps, enforced, policy)。
// T-P3C-04 修正：有行即用行值——0=不限是 T-P3C-02 定义的合法显式值，admin 面
// 设 0 后 token/巡检都应按不限执行；原 `cap > 0` 附加判断会把显式 0 误回落
// 到 env 侧值，令「不限」永远无法生效。
func (s *Service) resolveVideoCap() (int, bool, string) {
	var ac model.AdminConfig
	if err := s.db.First(&ac).Error; err == nil {
		return ac.VideoMaxBitrateKbps, ac.VideoCapEnforced, ac.VideoSourcePolicy
	}
	return s.cfg.VideoMaxBitrateKbps, s.cfg.VideoCapEnforced, s.cfg.VideoSourcePolicy
}

// ShareIdentitySuffix 是屏幕共享虚身份的固定后缀：{uid}:share。
//
// Deprecated（T-P42-02）：客户端共享发布已并入 NAE 会话（共享轨挂 {uid}:voice-native
// 会话身份），不再使用 {uid}:share 独立身份。本常量与相关分支为兼容期旧客户端保留
// 一版，下一版本移除。
const ShareIdentitySuffix = ":share"

// VoiceIdentitySuffix 是原生语音发布虚身份的固定后缀：{uid}:voice-native。
// T28（DES-20261001-01 §13.4）：原生音频经 native-screenshare 模块以该虚身份
// 独立连接 LiveKit 发布麦克风轨（LiveKit 同身份第二连接会踢掉原连接，故不能
// 复用主 token 主连接）。与 :share 同权限模型：归属校验以 userID 为准。
const VoiceIdentitySuffix = ":voice-native"

// ReservedNativeAudioIdentitySuffix 预留给 M2 的原生音频专用身份后缀（{uid}:nae）。
// 当前服务端不签发该身份，但 webhook 侧已按虚身份过滤，避免将来接入时在成员列表
// 里冒出「查不到用户」的幽灵成员。
//
// Deprecated（T-P42-03）：身份收口确认 `{uid}:nae` 从未签发（NAE 实际身份链为
// `{uid}:voice-native`，token JWT 承载），webhook 虚身份过滤已随本卡移除该后缀；
// 常量仅为兼容期旧代码引用保留，下一版本删除。
const ReservedNativeAudioIdentitySuffix = ":nae"

// validateVirtualIdentity 校验虚身份格式与归属：仅允许真实身份本身，或该用户
// 自己的 {uid}:share / {uid}:voice-native 虚身份，其余一律拒绝（防止冒用他人
// 虚身份进房）。{uid}:share 分支已 Deprecated（T-P42-02 共享并入 NAE 会话），
// 为兼容期旧客户端保留。
func validateVirtualIdentity(identity, userID string) error {
	if identity == userID {
		return nil
	}
	if identity == userID+ShareIdentitySuffix { //nolint:staticcheck // SA1019 兼容期旧客户端
		return nil
	}
	if identity == userID+VoiceIdentitySuffix {
		return nil
	}
	return errors.ErrForbidden
}

// shareVirtualKicker 返回踢出该房间 :share 虚身份连接的闭包；roomClient 不可用
// 时返回 nil。LeaveVoice/KickParticipant/CleanupParticipant 级联结束共享时调用，
// 防止原生模块的独立 LiveKit 连接悬挂在房间里。
//
// Deprecated（T-P42-02）：共享发布已并入 NAE 会话（{uid}:voice-native 同一连接），
// 不再有 :share 独立连接需要踢出。本函数为兼容期旧客户端保留一版，下一版本移除。
func (s *Service) shareVirtualKicker(roomID string) func(userID string) {
	if s.roomClient == nil {
		return nil
	}
	livekitRoom := "rrt-room-" + roomID
	if room, err := s.getVoiceRoomByID(roomID); err == nil && room.LiveKitRoom != "" {
		livekitRoom = room.LiveKitRoom
	}
	return func(userID string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.roomClient.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{
			Room:     livekitRoom,
			Identity: userID + ShareIdentitySuffix,
		})
	}
}

// JoinVoice records a user joining a voice room.
func (s *Service) JoinVoice(userID, roomID string) error {
	room, err := s.findOrCreateVoiceRoom(roomID)
	if err != nil {
		return err
	}

	// 检查用户是否已在房间中（去重，仅检查活跃参与者）
	var existing model.VoiceParticipant
	if err := s.db.Where("room_id = ? AND user_id = ? AND left_at IS NULL", room.ID, userID).First(&existing).Error; err == nil {
		s.BroadcastParticipantsList(room.ID)
		return nil
	} else if err != gorm.ErrRecordNotFound {
		return err
	}

	// Add participant
	now := time.Now()
	participant := &model.VoiceParticipant{
		ID:           idgen.GenerateID(idgen.PrefixSession),
		RoomID:       room.ID,
		UserID:       userID,
		JoinedAt:     now,
		LastActiveAt: now,
	}
	if err := s.db.Create(participant).Error; err != nil {
		return err
	}
	// 广播完整列表给房间订阅者（成员快照携带每个人的音效绑定 ID，客户端本地播放进出音）
	s.BroadcastParticipantsList(room.ID)
	return nil
}

// LeaveVoice removes a user from a voice room.
func (s *Service) LeaveVoice(userID, roomID string) error {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		if appErr, ok := err.(*errors.AppError); ok && appErr.Code == errors.VOICE_ROOM_NOT_FOUND {
			return nil // Room doesn't exist, nothing to do
		}
		return err
	}

	// 软删除：记录离开时间和原因，便于后续诊断；定期清理超过7天的记录
	now := time.Now().UTC()
	res := s.db.Model(&model.VoiceParticipant{}).
		Where("room_id = ? AND user_id = ? AND left_at IS NULL", room.ID, userID).
		Updates(map[string]interface{}{
			"left_at":           &now,
			"disconnect_reason": "user_left",
		})
	if res.Error != nil {
		return res.Error
	}
	// 级联结束该用户在此房间的活跃屏幕共享（连接断开则共享终止）
	endActiveScreenShares(s.db, s.hub, userID, room.ID, "user_left", s.shareVirtualKicker(room.ID))
	// 广播完整列表给房间订阅者（成员快照携带音效绑定 ID，客户端本地播放进出音）
	s.BroadcastParticipantsList(room.ID)
	// 额外定向推给离开者本人（其可能已退订频道，收不到上面的房间广播）
	s.BroadcastParticipantsListToUser(userID, room.ID)
	return nil
}

// CleanupParticipant removes a user from a specific room and broadcasts the updated list.
// Used by OnUserFullyOffline when a user fully disconnects.
func (s *Service) CleanupParticipant(userID, roomID string) error {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		if appErr, ok := err.(*errors.AppError); ok && appErr.Code == errors.VOICE_ROOM_NOT_FOUND {
			return nil
		}
		return err
	}
	// 软删除：记录离开时间和原因
	now := time.Now().UTC()
	res := s.db.Model(&model.VoiceParticipant{}).
		Where("room_id = ? AND user_id = ? AND left_at IS NULL", room.ID, userID).
		Updates(map[string]interface{}{
			"left_at":           &now,
			"disconnect_reason": "server_cleanup",
		})
	if res.Error != nil {
		return res.Error
	}
	// 级联结束该用户在此房间的活跃屏幕共享（用户完全离线则共享终止）
	endActiveScreenShares(s.db, s.hub, userID, room.ID, "server_cleanup", s.shareVirtualKicker(room.ID))
	s.BroadcastParticipantsList(room.ID)
	// 定向推给离开者本人（覆盖其已退订的情况）
	s.BroadcastParticipantsListToUser(userID, room.ID)
	return nil
}

// broadcastTargets returns the destinations for a room's real-time events.
func broadcastTargets(room *model.VoiceRoom) []string {
	if room.BindChannelID != nil && *room.BindChannelID != "" {
		return []string{room.ID, *room.BindChannelID}
	}
	return []string{room.ID}
}

// buildParticipantsSnapshot 构造 voice_participants_updated 消息体（房间当前权威成员列表）。
func (s *Service) buildParticipantsSnapshot(roomID string) ([]byte, error) {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return nil, err
	}
	participants, err := s.GetParticipants(roomID)
	if err != nil {
		return nil, err
	}

	payload := map[string]interface{}{
		"roomId":       room.ID,
		"participants": participants,
	}
	if room.BindChannelID != nil && *room.BindChannelID != "" {
		payload["channelId"] = *room.BindChannelID
	}

	return json.Marshal(map[string]interface{}{
		"type":    "voice_participants_updated",
		"payload": payload,
	})
}

// BroadcastParticipantsList 广播房间内完整参与者列表给所有订阅者
func (s *Service) BroadcastParticipantsList(roomID string) {
	if s.hub == nil {
		return
	}
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return
	}
	data, err := s.buildParticipantsSnapshot(roomID)
	if err != nil {
		return
	}
	for _, target := range broadcastTargets(room) {
		if room.BindChannelID != nil && target == *room.BindChannelID {
			s.hub.BroadcastToChannel(target, data)
		} else {
			s.hub.BroadcastToRoom(target, data)
		}
	}
}

// BroadcastParticipantsListToUser 把房间内完整参与者列表定向推送给指定用户。
// 彻底解决"离开者收不到自己已离开的快照"问题：BroadcastToChannel 只发给仍订阅
// 该频道的客户端，刚离开/断连的用户可能已退订，恰恰收不到最该收到的快照。
// 对齐 KOOK/Discord：成员变化对所有相关在线用户可见，不依赖客户端订阅时序。
func (s *Service) BroadcastParticipantsListToUser(userID, roomID string) {
	if s.hub == nil || userID == "" {
		return
	}
	data, err := s.buildParticipantsSnapshot(roomID)
	if err != nil {
		return
	}
	s.hub.BroadcastToUser(userID, data)
}

// CleanupOnStartup reconciles voice_participants with the actual LiveKit
// state on server boot. Any record that does not correspond to a participant
// currently present in the LiveKit room is removed, and the affected rooms
// receive a fresh voice_participants_updated so already-connected clients
// see the correct state immediately.
//
// On boot there is no reliable in-process source of truth for "is this user
// really in the room?" — the previous server may have been killed before its
// OnUserFullyOffline hook could fire, and the user_presences table tracks
// connection state that is not 1:1 with voice room membership. We therefore
// cross-check against LiveKit, with a safe fallback when LiveKit is not
// available: drop any record that fails basic sanity checks (orphan, or
// older than 24h).
func (s *Service) CleanupOnStartup() {
	// 宽限期：等待 LiveKit 子进程就绪 + 已连接客户端重连。服务端重启时内嵌
	// LiveKit 会一并重启，客户端 LiveKit 连接在秒级内自动重连（媒体保持正常），
	// 若本函数立即执行，新 LiveKit 房间还是空的，ListParticipants 返回空集合，
	// 活跃的 voice_participants 会被误判为 stale 而全部软删——这是成员列表
	// 塌陷（多人仍能通话/共享但列表只剩自己）的根因。等待重连后再核对 LiveKit。
	time.Sleep(10 * time.Second)

	// 1. Find affected rooms
	var affectedRoomIDs []string
	_ = s.db.Model(&model.VoiceParticipant{}).
		Distinct("voice_rooms.id").
		Joins("JOIN voice_rooms ON voice_rooms.id = voice_participants.room_id").
		Pluck("voice_rooms.id", &affectedRoomIDs)
	// Note: GORM may wrap a nil error in a non-nil interface. The query
	// succeeded (affectedRoomIDs is populated) so we proceed regardless.
	if len(affectedRoomIDs) == 0 {
		return
	}

	// 2. Try to build the LiveKit truth set.
	liveSet := make(map[string]map[string]bool) // roomID -> userID set
	liveKitReachable := false
	if s.roomClient != nil {
		var rooms []model.VoiceRoom
		if err := s.db.Find(&rooms).Error; err == nil {
			for _, room := range rooms {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				resp, err := s.roomClient.ListParticipants(ctx, &livekit.ListParticipantsRequest{
					Room: room.LiveKitRoom,
				})
				cancel()
				if err != nil || resp == nil {
					continue
				}
				liveKitReachable = true
				liveSet[room.ID] = make(map[string]bool)
				for _, p := range resp.Participants {
					liveSet[room.ID][p.Identity] = true
				}
			}
		}
	}

	// 3. Decide which DB rows to keep, then bulk-soft-delete the rest.
	// 仅检查活跃参与者（left_at IS NULL），已离开的记录由定期清理任务处理
	var participants []model.VoiceParticipant
	if err := s.db.Where("left_at IS NULL").Find(&participants).Error; err != nil {
		return
	}
	// On server boot, the previous process is gone. Any voice_participants
	// row that does not match a real LiveKit participant is stale — the
	// user's WebSocket / LiveKit connection was severed when the server
	// died. LiveKit's webhook will re-insert a record for anyone who is
	// truly still connected (their LiveKit client will re-establish).
	staleCutoff := time.Now().Add(-1 * time.Hour) // generous grace window
	var toDelete []string
	for _, p := range participants {
		// Always drop orphan records.
		var userExists int64
		if err := s.db.Model(&model.User{}).Where("id = ?", p.UserID).Count(&userExists).Error; err != nil {
			// Conservative: don't delete on query failure
			continue
		}
		if userExists == 0 {
			toDelete = append(toDelete, p.ID)
			continue
		}
		var roomExists int64
		if err := s.db.Model(&model.VoiceRoom{}).Where("id = ?", p.RoomID).Count(&roomExists).Error; err != nil {
			continue
		}
		if roomExists == 0 {
			toDelete = append(toDelete, p.ID)
			continue
		}
		// If LiveKit is reachable, cross-check: only keep records that match
		// a real LiveKit participant.
		if liveKitReachable {
			if liveSet[p.RoomID] == nil || !liveSet[p.RoomID][p.UserID] {
				toDelete = append(toDelete, p.ID)
				continue
			}
		}
		// LiveKit not reachable (or participant is real): fall back to the
		// staleCutoff check. Records older than this are presumed dead.
		if p.LastActiveAt.Before(staleCutoff) {
			toDelete = append(toDelete, p.ID)
		}
	}
	if len(toDelete) > 0 {
		// 软删除：标记为启动清理，保留诊断信息
		now := time.Now().UTC()
		s.db.Model(&model.VoiceParticipant{}).
			Where("id IN ?", toDelete).
			Updates(map[string]interface{}{
				"left_at":           &now,
				"disconnect_reason": "startup_cleanup",
			})
	}

	// 4. Broadcast updated list to each affected room
	for _, roomID := range affectedRoomIDs {
		s.BroadcastParticipantsList(roomID)
	}
}

// GetParticipants returns participants in a voice room.
func (s *Service) GetParticipants(roomID string) ([]map[string]interface{}, error) {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		if appErr, ok := err.(*errors.AppError); ok && appErr.Code == errors.VOICE_ROOM_NOT_FOUND {
			return []map[string]interface{}{}, nil
		}
		return nil, errors.ErrInternal
	}

	// Return all current participants in this room.
	// 软删除模式：仅返回 left_at IS NULL 的活跃参与者
	// Joining/leaving is now fully responsible for keeping the table accurate
	// (JoinVoice / LeaveVoice / Webhook / OnUserFullyOffline). No 24h filter.
	participants, err := s.voiceParticipantRepo.GetActiveByRoomID(context.Background(), room.ID)
	if err != nil {
		return nil, errors.ErrInternal
	}

	// Batch query user info
	userIDs := make([]string, 0, len(participants))
	for _, p := range participants {
		userIDs = append(userIDs, p.UserID)
	}
	var users []model.User
	userMap := make(map[string]*model.User)
	if len(userIDs) > 0 {
		if err := s.db.Select("id, username, display_name, avatar").Where("id IN ?", userIDs).Find(&users).Error; err == nil {
			for i := range users {
				userMap[users[i].ID] = &users[i]
			}
		}
	}

	result := make([]map[string]interface{}, 0, len(participants))
	// 批量加载每个参与者的音效绑定（joinSoundId/leaveSoundId），随成员快照下发。
	// 客户端据此在成员 diff 时本地播放对应音效（TeamSpeak 本地事件音模型，不再服务端广播音频）。
	soundSettings := map[string]*model.UserSoundSettings{}
	if len(userIDs) > 0 {
		var sts []model.UserSoundSettings
		if err := s.db.Where("user_id IN ? AND (join_sound_id IS NOT NULL OR leave_sound_id IS NOT NULL)", userIDs).Find(&sts).Error; err == nil {
			for i := range sts {
				soundSettings[sts[i].UserID] = &sts[i]
			}
		}
	}
	for _, p := range participants {
		user := userMap[p.UserID]
		username := ""
		displayName := ""
		avatar := ""
		if user != nil {
			username = user.Username
			displayName = user.DisplayName
			if displayName == "" {
				displayName = username
			}
			avatar = user.Avatar
		}
		item := map[string]interface{}{
			"userId":          p.UserID,
			"username":        username,
			"displayName":     displayName,
			"avatar":          avatar,
			"isMuted":         p.IsMuted,
			"isSpeaking":      p.IsSpeaking,
			"isScreenSharing": p.IsScreenSharing,
			"speakerMuted":    p.SpeakerMuted,
			"lastLatencyMs":   p.LastLatencyMs,
			"joinedAt":        p.JoinedAt,
		}
		if st := soundSettings[p.UserID]; st != nil {
			if st.JoinSoundID != nil {
				item["joinSoundId"] = *st.JoinSoundID
			}
			if st.LeaveSoundID != nil {
				item["leaveSoundId"] = *st.LeaveSoundID
			}
		}
		result = append(result, item)
	}

	return result, nil
}

// getParticipantAudioTrackSIDs returns audio track SIDs for a participant in a room.
func (s *Service) getParticipantAudioTrackSIDs(ctx context.Context, roomName, identity string) ([]string, error) {
	if s.roomClient == nil {
		return nil, nil
	}
	resp, err := s.roomClient.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: roomName})
	if err != nil {
		return nil, err
	}
	var sids []string
	for _, p := range resp.Participants {
		if p.Identity == identity {
			for _, t := range p.Tracks {
				if t.Source == livekit.TrackSource_MICROPHONE {
					sids = append(sids, t.Sid)
				}
			}
		}
	}
	return sids, nil
}

// MuteParticipant force mutes/unmutes a user (DB + LiveKit)
//
// 返回 livekitSynced 表示 LiveKit 侧是否确认同步成功：DB 是真相源，LiveKit
// 失败不回滚（音频轨由客户端自行恢复/重连兜底），但管理端需要知道这次操作
// 「只改了一半」，所以把结果透出给调用方而不是静默吞掉（审计 H7）。
func (s *Service) MuteParticipant(ctx context.Context, userID, roomID string, muted bool) (bool, error) {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return false, err
	}
	// Update DB first (source of truth) — 仅更新活跃参与者
	res := s.db.Model(&model.VoiceParticipant{}).
		Where("room_id = ? AND user_id = ? AND left_at IS NULL", room.ID, userID).
		Update("is_muted", muted)
	if res.Error != nil {
		return false, errors.ErrInternal
	}
	// RowsAffected==0 说明目标用户不在该房间（已离开/从未加入/被踢）：
	// 不能返回成功，否则管理端会以为已静音一个不在场的用户（审计 H7）。
	if res.RowsAffected == 0 {
		return false, errors.New(errors.VOICE_PARTICIPANT_NOT_FOUND, "participant is not in the voice room")
	}
	// Call LiveKit to actually mute/unmute audio tracks (best effort)
	if s.roomClient == nil {
		return true, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, livekitCallTimeout)
	defer cancel()
	sids, err := s.getParticipantAudioTrackSIDs(callCtx, room.LiveKitRoom, userID)
	if err != nil {
		log.Printf("[voice] 静音 %s 时查询 LiveKit 音频轨失败 room=%s: %v", userID, room.LiveKitRoom, err)
		return false, nil
	}
	synced := true
	for _, sid := range sids {
		if _, err := s.roomClient.MutePublishedTrack(callCtx, &livekit.MuteRoomTrackRequest{
			Room:     room.LiveKitRoom,
			TrackSid: sid,
			Muted:    muted,
		}); err != nil {
			log.Printf("[voice] 静音 %s 时 LiveKit 静音音轨失败 room=%s track=%s: %v", userID, room.LiveKitRoom, sid, err)
			synced = false
		}
	}
	return synced, nil
}

// KickParticipant removes a user from a voice room (DB + LiveKit)
//
// 与 MuteParticipant 同一口径：DB 为准、RowsAffected==0 → 404、LiveKit 结果
// 通过 livekitSynced 透出。LiveKit 的 RemoveParticipant 带一次有界重试。
func (s *Service) KickParticipant(ctx context.Context, userID, roomID string) (bool, error) {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return false, err
	}
	// 软删除：记录离开时间和原因
	now := time.Now().UTC()
	res := s.db.Model(&model.VoiceParticipant{}).
		Where("room_id = ? AND user_id = ? AND left_at IS NULL", room.ID, userID).
		Updates(map[string]interface{}{
			"left_at":           &now,
			"disconnect_reason": "kicked",
		})
	if res.Error != nil {
		return false, errors.ErrInternal
	}
	if res.RowsAffected == 0 {
		return false, errors.New(errors.VOICE_PARTICIPANT_NOT_FOUND, "participant is not in the voice room")
	}
	// 级联结束该用户在此房间的活跃屏幕共享（被踢则共享终止）
	endActiveScreenShares(s.db, s.hub, userID, room.ID, "kicked", s.shareVirtualKicker(room.ID))
	// Call LiveKit to remove participant (best effort, 有界重试)
	synced := true
	if s.roomClient != nil {
		if err := s.removeParticipantFromLiveKit(ctx, room.LiveKitRoom, userID); err != nil {
			log.Printf("[voice] 踢出 %s 后 LiveKit 移除参与者失败 room=%s: %v", userID, room.LiveKitRoom, err)
			synced = false
		}
	}
	// 定向推给被踢者本人（其可能已退订频道，收不到房间广播的成员快照）
	s.BroadcastParticipantsListToUser(userID, room.ID)
	return synced, nil
}

// StartRecording creates a recording record and starts LiveKit Egress
func (s *Service) StartRecording(userID, roomID string) (*model.VoiceRecording, error) {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return nil, err
	}
	// T-P42-05（DES-20261124-01）：加密房间的轨在 Egress 侧无法解密
	// （egress 参与者拿不到客户端密钥），录出来必然是噪声/黑屏。
	// 与其产出坏录像，不如明确拒绝并给出原因。
	if room.E2EEPassphraseEnabled {
		return nil, errors.New(
			errors.VOICE_E2EE_RECORDING_UNSUPPORTED,
			"room "+room.ID+" has end-to-end encryption enabled, recording is not supported",
		)
	}

	rec := &model.VoiceRecording{
		ID:        idgen.GenerateID(idgen.PrefixSession),
		RoomID:    room.ID,
		StartedBy: userID,
		StartedAt: time.Now(),
		Status:    "recording",
	}
	if err := s.db.Create(rec).Error; err != nil {
		return nil, errors.New(errors.VOICE_SERVICE_UNAVAILABLE, "failed to create recording")
	}
	// Start LiveKit Egress (best effort)
	if s.egressClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		egressInfo, err := s.egressClient.StartRoomCompositeEgress(ctx, &livekit.RoomCompositeEgressRequest{
			RoomName: room.LiveKitRoom,
			FileOutputs: []*livekit.EncodedFileOutput{
				{
					FileType: livekit.EncodedFileType_MP4,
					Filepath: "recordings/" + rec.ID + ".mp4",
				},
			},
		})
		if err == nil && egressInfo != nil {
			s.db.Model(rec).Update("egress_id", egressInfo.EgressId)
		} else if err != nil {
			// Mark recording as failed so clients don't wait forever.
			s.db.Model(rec).Update("status", "failed")
		}
	}
	return rec, nil
}

// StopRecording stops an active recording (DB + LiveKit Egress)
func (s *Service) StopRecording(roomID string) (*model.VoiceRecording, error) {
	var rec model.VoiceRecording
	if err := s.db.Where("room_id = ? AND status = ?", roomID, "recording").First(&rec).Error; err != nil {
		return nil, errors.New(errors.VOICE_RECORDING_NOT_FOUND, "no active recording found")
	}
	// Stop LiveKit Egress if we have an egress ID
	if s.egressClient != nil && rec.EgressID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := s.egressClient.StopEgress(ctx, &livekit.StopEgressRequest{
			EgressId: rec.EgressID,
		}); err != nil {
			// Continue to update DB; the Egress may already be stopped.
		}
	}
	now := time.Now()
	fileURL := "/storage/recordings/" + roomID + "_" + now.Format("20060102_150405") + ".mp4"
	durationSeconds := int(now.Sub(rec.StartedAt).Seconds())
	if durationSeconds < 0 {
		durationSeconds = 0
	}

	// Compute file size if the recording file already exists on local storage.
	fileSizeMB := 0.0
	filename := filepath.Base(fileURL)
	diskPath := filepath.Join(s.cfg.LocalDataPath, "recordings", filename)
	if fi, err := os.Stat(diskPath); err == nil {
		fileSizeMB = float64(fi.Size()) / (1024 * 1024)
	}

	if err := s.db.Model(&rec).Updates(map[string]interface{}{
		"stopped_at":       now,
		"status":           "completed",
		"file_url":         fileURL,
		"duration_seconds": durationSeconds,
		"file_size_mb":     fileSizeMB,
	}).Error; err != nil {
		return nil, errors.New(errors.VOICE_SERVICE_UNAVAILABLE, "failed to stop recording")
	}
	rec.StoppedAt = &now
	rec.FileURL = fileURL
	rec.Status = "completed"
	rec.DurationSeconds = durationSeconds
	rec.FileSizeMB = fileSizeMB
	return &rec, nil
}

// GetRecordings returns recording history for a room.
func (s *Service) GetRecordings(roomID string) ([]model.VoiceRecording, error) {
	var recordings []model.VoiceRecording
	query := s.db.Order("started_at DESC").Limit(50)
	if roomID != "" {
		query = query.Where("room_id = ?", roomID)
	}
	if err := query.Find(&recordings).Error; err != nil {
		return nil, errors.New(errors.VOICE_SERVICE_UNAVAILABLE, "failed to get recordings")
	}
	return recordings, nil
}

// ===================== E2EE（T-P42-05 / DES-20261124-01，passphrase-only 恢复版） =====================
//
// 语义变化（相对 2.1.0 旧实现，git a0cbd4c^）：
//   - 仅恢复 passphrase（房间口令零知识）模式：服务端只保管 magic 校验 blob，
//     不存/不下发任何密钥本体（E2EEModeServer 与 model.E2EEKey 不恢复，000050 已物理清理）；
//   - 客户端用口令在本端派生密钥（PBKDF2 210000 轮）喂 NAE 原生全轨加密，
//     RoomOptions.encryption 由 Rust 侧装配，服务端只负责「房间是否口令房」的状态与 blob 存取；
//   - rotate 接口一期专用，不恢复。

const (
	// E2EEModePassphrase：房间口令零知识模式——服务端只回 magic 校验 blob，
	// 密钥由各成员在本端用口令派生，服务端接触不到口令与密钥。
	E2EEModePassphrase = "passphrase"
)

// E2EEKeyInfo 是 GET /voice/e2ee/key 的服务层结果（passphrase-only：只填 Magic）。
type E2EEKeyInfo struct {
	Mode  string `json:"mode"`
	Magic string `json:"magic,omitempty"`
}

// magic blob 约束：base64(12B salt || AES-GCM 密文)。
// 密文 = 17B 固定明文 "RRT-E2EE-MAGIC-V1" + 16B GCM tag，理论 45B/60 字符，
// 上限放宽到 4KB（防御异常超大 payload 落库）。
const (
	e2eeMagicMaxBase64Len = 4096
	e2eeMagicMinRawLen    = 12 + 16 // salt12 + GCM tag（不带明文的理论下限）
	e2eeMagicMaxRawLen    = 3072
)

// validateE2EEMagicBlob 校验客户端上传的 magic blob：必须是合法 base64
// （带/不带 padding 均接受），解码后长度在 [salt12+tag, 3KB] 区间内。
func validateE2EEMagicBlob(blob string) error {
	if blob == "" {
		return errors.ErrBadRequest.WithDetails("magic blob is empty")
	}
	if len(blob) > e2eeMagicMaxBase64Len {
		return errors.ErrBadRequest.WithDetails("magic blob too large (max 4KB)")
	}
	decoded, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		// 容忍无 padding 的 base64（部分客户端实现会去 padding）
		if decoded, err = base64.RawStdEncoding.DecodeString(blob); err != nil {
			return errors.ErrBadRequest.WithDetails("magic blob is not valid base64")
		}
	}
	if len(decoded) < e2eeMagicMinRawLen {
		return errors.ErrBadRequest.WithDetails("magic blob too short")
	}
	if len(decoded) > e2eeMagicMaxRawLen {
		return errors.ErrBadRequest.WithDetails("magic blob too large")
	}
	return nil
}

// GetE2EEKey returns the E2EE material for a room (passphrase-only).
// 口令房（E2EEPassphraseEnabled 且已存 magic）只回 magic 校验 blob，
// 绝不返回密钥本体（零知识边界：服务端不持有也不下发密钥）。
// 非口令房/口令字段异常丢失的兜底：mode=passphrase 且 magic 为空，
// 客户端按「未启用 E2EE」处理（明文房），不再回落任何服务端分发模式。
func (s *Service) GetE2EEKey(roomID, userID string) (*E2EEKeyInfo, error) {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return nil, err
	}

	// Verify user is a member of the room's space.
	var count int64
	if err := s.db.Model(&model.Membership{}).Where("space_id = ? AND user_id = ?", room.SpaceID, userID).Count(&count).Error; err != nil {
		return nil, errors.ErrInternal
	}
	if count == 0 {
		return nil, errors.ErrForbidden
	}

	if room.E2EEPassphraseEnabled && room.E2EEMagic != "" {
		return &E2EEKeyInfo{Mode: E2EEModePassphrase, Magic: room.E2EEMagic}, nil
	}
	// 明文房：mode=passphrase + 空 magic（客户端据此走明文路径）。
	return &E2EEKeyInfo{Mode: E2EEModePassphrase}, nil
}

// SetE2EEPassphrase 设置/清除房间口令（PUT /voice/e2ee/passphrase）。
//   - magic 非 nil 且非空 = 启用口令模式：校验 blob 后落库（只存密文，口令不出端）；
//   - magic 为 nil 或空 = 清除：房间回明文（成员下次入房不再要求口令）。
//
// 权限由路由层 middleware.RequireAdmin() 把关（与频道设置写接口一致）。
func (s *Service) SetE2EEPassphrase(roomID string, magic *string) error {
	room, err := s.getVoiceRoomByID(roomID)
	if err != nil {
		return err
	}

	if magic != nil && *magic != "" {
		if err := validateE2EEMagicBlob(*magic); err != nil {
			return err
		}
		room.E2EEMagic = *magic
		room.E2EEPassphraseEnabled = true
	} else {
		room.E2EEMagic = ""
		room.E2EEPassphraseEnabled = false
	}

	if err := s.db.Save(room).Error; err != nil {
		return errors.ErrInternal
	}
	return nil
}
