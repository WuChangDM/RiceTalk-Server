package voice

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ridgericetalk/core/errors"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/internal/realtime"
	"ridgericetalk/middleware"
)

// Handler handles HTTP requests for voice
type Handler struct {
	service *Service
	db      *gorm.DB
	cfg     *config.Config
	hub     *realtime.Hub
}

// NewHandler creates a new voice handler
func NewHandler(db *gorm.DB, cfg *config.Config, hub *realtime.Hub) *Handler {
	return &Handler{service: NewService(db, cfg, hub), db: db, cfg: cfg, hub: hub}
}

// SetSfxTrigger injects the sfx trigger, forwarding to the service.
func (h *Handler) SetSfxTrigger(t SfxTrigger) { h.service.SetSfxTrigger(t) }

// CleanupParticipantForUser removes a user from a voice room and broadcasts
// the updated participant list. Intended to be called from main.go's
// OnUserFullyOffline hook so that ghost records are reaped when a user's last
// WebSocket disconnects.
func (h *Handler) CleanupParticipantForUser(userID, roomID string) error {
	return h.service.CleanupParticipant(userID, roomID)
}

// CleanupOnStartup removes any voice participant records that are not
// legitimate on server boot (orphans, stale entries, users with offline
// presence). Intended to be called from main.go right after hub.Run() so that
// any clients already connected see the correct participant list immediately.
func (h *Handler) CleanupOnStartup() {
	h.service.CleanupOnStartup()
}

// RegisterRoutes registers voice routes
func (h *Handler) RegisterRoutes(r *gin.RouterGroup) {
	voice := r.Group("/voice")
	voice.Use(middleware.AuthRequired(h.cfg, h.db))
	{
		voice.GET("/status", h.GetStatus)
		voice.POST("/token", h.GetToken)
		voice.POST("/token/refresh", h.RefreshToken)
		voice.GET("/participants/:id", h.GetParticipants)
		voice.POST("/join", h.JoinVoice)
		voice.POST("/leave", h.LeaveVoice)
		voice.POST("/participants/:id/mute", middleware.RequireAdmin(), h.MuteParticipant)
		voice.POST("/participants/:id/kick", middleware.RequireAdmin(), h.KickParticipant)
		voice.POST("/recordings", middleware.RequireAdmin(), h.StartRecording)
		voice.DELETE("/recordings", middleware.RequireAdmin(), h.StopRecording)
		voice.GET("/recordings", h.GetRecordings)
		voice.POST("/rooms/:id/media-stats", h.ReportMediaStats) // T-P3C-06 客户端丢包上报
		voice.GET("/media-stats", middleware.RequireAdmin(), h.GetMediaStats)
		// T-P42-05（DES-20261124-01）：E2EE passphrase-only 恢复。
		// GET key：空间成员可取房间 magic 校验 blob（不下发任何密钥本体）；
		// PUT passphrase：房间口令设置/清除，RequireAdmin（OWNER/ADMIN）。
		voice.GET("/e2ee/key", h.GetE2EEKey)
		voice.PUT("/e2ee/passphrase", middleware.RequireAdmin(), h.SetE2EEPassphrase)
	}
}

// broadcastVoiceEvent emits a real-time event to a voice room and, when the
// room is bound to a channel, to the channel subscribers as well. This keeps
// existing channel-subscribed clients working while also supporting independent
// room subscriptions.
func (h *Handler) broadcastVoiceEvent(roomID string, data []byte) {
	if h.hub == nil || roomID == "" {
		return
	}
	h.hub.BroadcastToRoom(roomID, data)
	// If the room is bound to a channel, also broadcast to channel subscribers.
	var room model.VoiceRoom
	if err := h.db.Select("bind_channel_id").First(&room, "id = ?", roomID).Error; err == nil {
		if room.BindChannelID != nil && *room.BindChannelID != "" {
			h.hub.BroadcastToChannel(*room.BindChannelID, data)
		}
	}
}

// voiceChannelAccessRow 是一次 JOIN（channels → 角色频道权限）的结果（R-02）。
type voiceChannelAccessRow struct {
	ID          string `gorm:"column:id"`
	ChannelType string `gorm:"column:type"`
	Visibility  string `gorm:"column:visibility"`
	CanView     *bool  `gorm:"column:can_view"`
}

// resolveVoiceRoomChannelID 解析语音房间对应的频道 ID（R-02）。
// 返回 ("", nil) 表示该房间未绑定频道（独立房间）：没有频道可见性可判，
// 由 service 层既有的「空间成员」校验兜底。
func (h *Handler) resolveVoiceRoomChannelID(roomID string) (string, *errors.AppError) {
	var room model.VoiceRoom
	if err := h.db.Select("id", "bind_channel_id").First(&room, "id = ?", roomID).Error; err == nil {
		if room.BindChannelID != nil && *room.BindChannelID != "" {
			return *room.BindChannelID, nil
		}
		return "", nil
	} else if err != gorm.ErrRecordNotFound {
		return "", errors.ErrInternal
	}

	// 房间记录尚未创建：roomID 可能就是频道 ID（findOrCreateVoiceRoom 会自动 provision），
	// 或已有独立房间绑定到该频道。两种情况都按该频道做可见性校验。
	var bound model.VoiceRoom
	if err := h.db.Select("id").First(&bound, "bind_channel_id = ?", roomID).Error; err == nil {
		return roomID, nil
	} else if err != gorm.ErrRecordNotFound {
		return "", errors.ErrInternal
	}
	var channel model.Channel
	if err := h.db.Select("id").First(&channel, "id = ?", roomID).Error; err == nil {
		return channel.ID, nil
	} else if err != gorm.ErrRecordNotFound {
		return "", errors.ErrInternal
	}
	return "", errors.New(errors.VOICE_ROOM_NOT_FOUND, "voice room not found")
}

// loadVoiceChannelAccess 用一次 JOIN 取频道可见性 + 当前角色的 can_view（R-02）。
func (h *Handler) loadVoiceChannelAccess(c *gin.Context, channelID string) (*voiceChannelAccessRow, *errors.AppError) {
	var row voiceChannelAccessRow
	if err := h.db.Table("channels AS c").
		Select("c.id AS id, COALESCE(c.type, '') AS type, COALESCE(c.visibility, '') AS visibility, crp.can_view AS can_view").
		Joins("LEFT JOIN channel_role_permissions AS crp ON crp.channel_id = c.id AND crp.role = ?", middleware.GetRole(c)).
		Where("c.id = ? AND c.deleted_at IS NULL", channelID).
		Take(&row).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, errors.New(errors.CHANNEL_NOT_FOUND, "channel not found")
		}
		return nil, errors.ErrInternal
	}
	return &row, nil
}

// authorizeVoiceRoomAccess 在**签发 LiveKit token / 加入房间之前**做频道可见性校验（R-02）。
// 事件注入与媒体面越权的共同入口：token 一旦签发即不可回收，因此校验必须前置到 service 调用之前。
// 复用 middleware.CheckChannelAccess 纯内核：DM → 404 CHANNEL_NOT_FOUND（先于 OWNER）、
// public 放行、admin-only 非 ADMIN → 403、role-specific 无行或 can_view=false → 403、
// 未知 visibility → 403；频道不存在/已软删 → 404 CHANNEL_NOT_FOUND。
func (h *Handler) authorizeVoiceRoomAccess(c *gin.Context, roomID string) bool {
	channelID, appErr := h.resolveVoiceRoomChannelID(roomID)
	if appErr != nil {
		errors.JSONError(c, appErr)
		return false
	}
	if channelID == "" {
		return true
	}
	row, appErr := h.loadVoiceChannelAccess(c, channelID)
	if appErr != nil {
		errors.JSONError(c, appErr)
		return false
	}
	if appErr := middleware.CheckChannelAccess(c, &model.Channel{
		ID:         row.ID,
		Type:       row.ChannelType,
		Visibility: row.Visibility,
	}, row.CanView); appErr != nil {
		errors.JSONError(c, appErr)
		return false
	}
	return true
}

// GetStatus returns voice service status
func (h *Handler) GetStatus(c *gin.Context) {
	errors.Success(c, h.service.GetStatus())
}

// GetToken generates a LiveKit token for a room
func (h *Handler) GetToken(c *gin.Context) {
	var body struct {
		RoomID   string `json:"roomId"`
		Identity string `json:"identity,omitempty"` // 可选虚身份（{uid}:share），屏幕共享原生模块用
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	// R-02：签发 token 之前先做频道可见性校验（token 一旦返回即不可回收）。
	if !h.authorizeVoiceRoomAccess(c, body.RoomID) {
		return
	}

	userID := middleware.GetUserID(c)
	username := middleware.GetUsername(c)
	role := middleware.GetRole(c)

	token, err := h.service.GenerateTokenWithIdentity(userID, username, role, body.RoomID, body.Identity)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	errors.Success(c, gin.H{
		"token":      token,
		"room":       "rrt-room-" + body.RoomID,
		"livekitUrl": h.cfg.LiveKitURLForClient(),
		"expiresIn":  480,
	})
}

// GetParticipants returns participants in a voice room
func (h *Handler) GetParticipants(c *gin.Context) {
	roomID := c.Param("id")
	// R-04：参与者名单同样受频道可见性保护（私有房的成员名单/是否有人在房属于敏感信息）。
	if !h.authorizeVoiceRoomAccess(c, roomID) {
		return
	}
	participants, err := h.service.GetParticipants(roomID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, participants)
}

// JoinVoice records a user joining a voice room.
// service.JoinVoice internally broadcasts voice_participants_updated with the
// fresh full list, so the handler does not emit a separate joined event.
func (h *Handler) JoinVoice(c *gin.Context) {
	var body struct {
		RoomID string `json:"roomId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	// R-02：加入房间（媒体面）之前同样做频道可见性校验。
	if !h.authorizeVoiceRoomAccess(c, body.RoomID) {
		return
	}

	userID := middleware.GetUserID(c)
	if err := h.service.JoinVoice(userID, body.RoomID); err != nil {
		errors.JSONError(c, err)
		return
	}

	errors.Success(c, gin.H{"message": "joined voice room"})
}

// LeaveVoice records a user leaving a voice room.
// service.LeaveVoice internally broadcasts voice_participants_updated.
func (h *Handler) LeaveVoice(c *gin.Context) {
	var body struct {
		RoomID string `json:"roomId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	userID := middleware.GetUserID(c)
	if err := h.service.LeaveVoice(userID, body.RoomID); err != nil {
		errors.JSONError(c, err)
		return
	}

	errors.Success(c, gin.H{"message": "left voice room"})
}

// RefreshToken refreshes the LiveKit token for the current room
func (h *Handler) RefreshToken(c *gin.Context) {
	var body struct {
		RoomID   string `json:"roomId"`
		Identity string `json:"identity,omitempty"` // 可选虚身份（{uid}:share），屏幕共享原生模块用
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	// R-02：签发 token 之前先做频道可见性校验（token 一旦返回即不可回收）。
	if !h.authorizeVoiceRoomAccess(c, body.RoomID) {
		return
	}

	userID := middleware.GetUserID(c)
	username := middleware.GetUsername(c)
	role := middleware.GetRole(c)

	token, err := h.service.GenerateTokenWithIdentity(userID, username, role, body.RoomID, body.Identity)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	errors.Success(c, gin.H{
		"token":      token,
		"room":       "rrt-room-" + body.RoomID,
		"livekitUrl": h.cfg.LiveKitURLForClient(),
		"expiresIn":  480,
	})
}

// MuteParticipant allows admin to force mute/unmute a user
func (h *Handler) MuteParticipant(c *gin.Context) {
	userID := c.Param("id")
	var body struct {
		RoomID string `json:"roomId"`
		Muted  bool   `json:"muted"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	livekitSynced, err := h.service.MuteParticipant(c.Request.Context(), userID, body.RoomID, body.Muted)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	// Broadcast mute state change
	if h.hub != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type": "voice_state_change",
			"payload": map[string]interface{}{
				"room_id":    body.RoomID,
				"channel_id": body.RoomID, // backward compatibility
				"user_id":    userID,
				"event":      map[bool]string{true: "muted", false: "unmuted"}[body.Muted],
			},
		})
		h.broadcastVoiceEvent(body.RoomID, data)
	}

	// livekitSynced=false 表示 DB 已生效但 LiveKit 侧未同步成功（或未配置 LiveKit），
	// 管理端据此决定是否提示用户手动重连（审计 H7）。
	errors.Success(c, gin.H{"user_id": userID, "muted": body.Muted, "livekitSynced": livekitSynced})
}

// KickParticipant allows admin to remove a user from a voice room
func (h *Handler) KickParticipant(c *gin.Context) {
	userID := c.Param("id")
	var body struct {
		RoomID string `json:"roomId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	livekitSynced, err := h.service.KickParticipant(c.Request.Context(), userID, body.RoomID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	// Broadcast kick event
	if h.hub != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type": "voice_state_change",
			"payload": map[string]interface{}{
				"room_id":    body.RoomID,
				"channel_id": body.RoomID, // backward compatibility
				"user_id":    userID,
				"event":      "kicked",
			},
		})
		h.broadcastVoiceEvent(body.RoomID, data)
	}

	// H7：改 200 + body（原 204）。核心理由是让管理端看得见 LiveKit 是否同步成功；
	// 客户端 api-core 只按 code 判失败、不读 body，因此对旧客户端向后兼容。
	errors.Success(c, gin.H{"userId": userID, "livekitSynced": livekitSynced})
}

// Service 暴露底层 Service，供 channel 模块在删除频道后清理 LiveKit 房间（H12）。
// 通过接口注入而非包依赖，避免 channel → voice 的循环依赖。
func (h *Handler) Service() *Service {
	return h.service
}

// StartRecording starts voice room recording
func (h *Handler) StartRecording(c *gin.Context) {
	var body struct {
		RoomID string `json:"roomId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	userID := middleware.GetUserID(c)
	recording, err := h.service.StartRecording(userID, body.RoomID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	// Broadcast recording started
	if h.hub != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type": "recording_started",
			"payload": map[string]interface{}{
				"room_id":      body.RoomID,
				"channel_id":   body.RoomID, // backward compatibility
				"recording_id": recording.ID,
				"started_by":   userID,
			},
		})
		h.broadcastVoiceEvent(body.RoomID, data)
	}

	errors.Success(c, gin.H{
		"recording_id":          recording.ID,
		"started_at":            recording.StartedAt,
		"participants_notified": true,
	})
}

// StopRecording stops voice room recording
func (h *Handler) StopRecording(c *gin.Context) {
	var body struct {
		RoomID string `json:"roomId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	recording, err := h.service.StopRecording(body.RoomID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	// Broadcast recording stopped
	if h.hub != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type": "recording_stopped",
			"payload": map[string]interface{}{
				"room_id":      body.RoomID,
				"channel_id":   body.RoomID, // backward compatibility
				"recording_id": recording.ID,
			},
		})
		h.broadcastVoiceEvent(body.RoomID, data)
	}

	errors.Success(c, gin.H{
		"recording_id":     recording.ID,
		"file_url":         recording.FileURL,
		"duration_seconds": 0,
		"file_size_mb":     0,
	})
}

// GetRecordings returns recording history for a room
func (h *Handler) GetRecordings(c *gin.Context) {
	roomID := c.Query("roomId")
	recordings, err := h.service.GetRecordings(roomID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, gin.H{"recordings": recordings})
}

// ReportMediaStats 接收客户端丢包上报（T-P3C-06）：LiveKit 无服务端 per-track
// loss 数据源，由客户端连接质量回调上报；服务端只存 min(100,max(0,v))。
func (h *Handler) ReportMediaStats(c *gin.Context) {
	roomID := c.Param("id")
	if roomID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "room id required"})
		return
	}
	var body struct {
		PacketLossPct float64 `json:"packetLossPct"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	h.service.ReportPacketLoss(roomID, body.PacketLossPct)
	errors.Success(c, gin.H{"reported": true})
}

// GetMediaStats 返回进程内房间媒体统计快照（内部/运维排查用；admin 聚合走
// T-P3C-07 的 metrics 注入）。
func (h *Handler) GetMediaStats(c *gin.Context) {
	errors.Success(c, gin.H{"rooms": h.service.GetRoomMediaStats()})
}

// GetE2EEKey returns the E2EE material for a room (T-P42-05 / DES-20261124-01).
// passphrase-only：口令房回 {"mode":"passphrase","magic":"<blob>"}，绝不返回密钥
// 本体；明文房回 {"mode":"passphrase"}（magic 为空），客户端按未启用 E2EE 处理。
func (h *Handler) GetE2EEKey(c *gin.Context) {
	roomID := c.Query("roomId")
	if roomID == "" {
		errors.JSONError(c, errors.ErrBadRequest.WithDetails("roomId is required"))
		return
	}
	userID := middleware.GetUserID(c)
	info, err := h.service.GetE2EEKey(roomID, userID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, gin.H{"mode": info.Mode, "magic": info.Magic})
}

// SetE2EEPassphrase sets or clears the room passphrase magic blob.
// body {"roomId": "...", "magic": "<blob>"|null}。
// magic 非空 = 启用口令模式（≤4KB、合法 base64）；null/空 = 清除，退回明文房。
// 权限：路由层 RequireAdmin()（OWNER/ADMIN，与频道设置写接口一致）。
func (h *Handler) SetE2EEPassphrase(c *gin.Context) {
	var body struct {
		RoomID string  `json:"roomId"`
		Magic  *string `json:"magic"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}
	if body.RoomID == "" {
		errors.JSONError(c, errors.ErrBadRequest.WithDetails("roomId is required"))
		return
	}
	if err := h.service.SetE2EEPassphrase(body.RoomID, body.Magic); err != nil {
		errors.JSONError(c, err)
		return
	}
	enabled := body.Magic != nil && *body.Magic != ""
	errors.Success(c, gin.H{
		"message":           map[bool]string{true: "房间口令已更新", false: "房间口令已清除"}[enabled],
		"passphraseEnabled": enabled,
	})
}
