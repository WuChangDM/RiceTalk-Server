package channel

import (
	"context"
	"encoding/json"
	"log"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ridgericetalk/core/errors"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/internal/realtime"
	"ridgericetalk/middleware"
)

// ChannelVoiceCleaner 由 voice 模块实现（voice.Service），用于在频道删除后清理
// 该频道在 LiveKit 侧的房间资源（H12）。抽成接口是为了让 channel 不反向依赖
// voice 包，同时测试可注入 fake。
//
// 约定：调用发生在 DB 事务提交之后，实现方不得假设删除可以回滚；返回的错误
// 只会被记录为 WARN，不影响删除结果。
type ChannelVoiceCleaner interface {
	CleanupDeletedChannel(ctx context.Context, channelID string, livekitRooms []string) error
}

// Handler handles HTTP requests for channels
type Handler struct {
	service      *Service
	db           *gorm.DB
	cfg          *config.Config
	hub          *realtime.Hub
	voiceCleaner ChannelVoiceCleaner
}

// NewHandler creates a new channel handler.
//
// cleaners 为可选参数（变参，兼容既有调用点）：传入 voice.Service 后，删除频道
// 会顺带清理 LiveKit 房间；不传则退化为「只删 DB + 广播」。
func NewHandler(db *gorm.DB, cfg *config.Config, hub *realtime.Hub, cleaners ...ChannelVoiceCleaner) *Handler {
	h := &Handler{service: NewService(db), db: db, cfg: cfg, hub: hub}
	for _, cleaner := range cleaners {
		if cleaner != nil {
			h.voiceCleaner = cleaner
			break
		}
	}
	return h
}

// RegisterRoutes registers channel routes
func (h *Handler) RegisterRoutes(r *gin.RouterGroup) {
	// Space routes
	r.GET("/space", middleware.AuthRequired(h.cfg, h.db), h.GetSpace)
	r.PATCH("/space", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.UpdateSpace)
	r.PATCH("/space/members/:uid", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.UpdateMemberRole)
	r.DELETE("/space/members/:uid", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.RemoveMember)

	// Channel routes
	r.GET("/channels", middleware.AuthRequired(h.cfg, h.db), h.GetChannels)
	r.GET("/channels/:id", middleware.AuthRequired(h.cfg, h.db), h.GetChannel)
	r.POST("/channels", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.CreateChannel)
	r.PATCH("/channels/:id", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.UpdateChannel)
	r.DELETE("/channels/:id", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.DeleteChannel)
	r.PUT("/channels/:id/pin", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.PinMessage)
	r.DELETE("/channels/:id/pin", middleware.AuthRequired(h.cfg, h.db), middleware.RequireAdmin(), h.UnpinMessage)

	// T4/S-1 频道级静音：
	//   * GET /channels/mutes — 当前用户生效中的静音清单（静态段优先于 :id，gin ≥1.7 支持）；
	//   * PUT /channels/:id/mute — 本人开/关本人静音，频道可见性走 ChannelPermission
	//     （与 unread/mark-read 同一防线：admin-only 频道 MEMBER 会拿到 403）。
	r.GET("/channels/mutes", middleware.AuthRequired(h.cfg, h.db), h.ListChannelMutes)
	r.PUT("/channels/:id/mute", middleware.AuthRequired(h.cfg, h.db), middleware.ChannelPermission(h.db), h.SetChannelMute)
}

// GetSpace returns the current space info
func (h *Handler) GetSpace(c *gin.Context) {
	space, err := h.service.GetSpace()
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, space)
}

// UpdateSpace updates the space info
func (h *Handler) UpdateSpace(c *gin.Context) {
	var body struct {
		Name          string `json:"name"`
		Icon          string `json:"icon"`
		AllowRegister *bool  `json:"allowRegister"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	updates := map[string]interface{}{}
	if body.Name != "" {
		updates["name"] = body.Name
	}
	if body.Icon != "" {
		updates["icon"] = body.Icon
	}
	if body.AllowRegister != nil {
		updates["allow_register"] = *body.AllowRegister
	}

	if err := h.service.UpdateSpace(updates); err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, gin.H{"message": "space updated"})
}

// GetMembers returns all space members
func (h *Handler) GetMembers(c *gin.Context) {
	// This is handled by user handler, but we need it here for the route
	errors.Success(c, gin.H{"message": "use /api/v1/users for members"})
}

// UpdateMemberRole updates a member's role
func (h *Handler) UpdateMemberRole(c *gin.Context) {
	uid := c.Param("uid")
	var body struct {
		Role string `json:"role"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	if err := h.service.UpdateMemberRole(uid, body.Role); err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, gin.H{"message": "role updated"})
}

// RemoveMember removes a member from the space
func (h *Handler) RemoveMember(c *gin.Context) {
	uid := c.Param("uid")
	currentUserID := middleware.GetUserID(c)
	if uid == currentUserID {
		errors.JSONError(c, errors.New(errors.SYSTEM_BAD_REQUEST, "cannot remove yourself"))
		return
	}

	if err := h.service.RemoveMember(uid); err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, gin.H{"message": "member removed"})
}

// GetChannels returns all channels visible to the current user
func (h *Handler) GetChannels(c *gin.Context) {
	userID := middleware.GetUserID(c)
	userRole := middleware.GetRole(c)
	channels, err := h.service.GetChannels(userID, userRole)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, channels)
}

// GetChannel returns a single channel by ID.
func (h *Handler) GetChannel(c *gin.Context) {
	id := c.Param("id")
	channel, err := h.service.GetChannel(id)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, channel)
}

// CreateChannel creates a new channel
func (h *Handler) CreateChannel(c *gin.Context) {
	var body struct {
		Name         string `json:"name"`
		Type         string `json:"type"`
		IsPrivate    bool   `json:"isPrivate"`
		AudioQuality string `json:"audioQuality"`
		Visibility   string `json:"visibility"`
		SortGroup    string `json:"sortGroup"` // A1-S1：可选分组名，空串=未分组
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	if body.Type == "" {
		body.Type = "text"
	}

	// FEATURE is treated as text (text channel with featured content)
	if body.Type == "FEATURE" || body.Type == "TEXT" {
		body.Type = "text"
	}
	if body.Type == "VOICE" {
		body.Type = "voice"
	}
	ch, err := h.service.CreateChannel(body.Name, body.Type, body.IsPrivate, body.AudioQuality, body.Visibility, body.SortGroup)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, ch)
}

// UpdateChannel updates a channel
func (h *Handler) UpdateChannel(c *gin.Context) {
	id := c.Param("id")
	var body struct {
		Name         string  `json:"name"`
		IsPrivate    *bool   `json:"isPrivate"`
		Visibility   string  `json:"visibility"`
		Position     *int    `json:"position"`
		AudioQuality string  `json:"audioQuality"`
		SortGroup    *string `json:"sortGroup"` // A1-S1：指针语义——未传不改；传空串=移出分组
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}

	updates := map[string]interface{}{}
	if body.Name != "" {
		updates["name"] = body.Name
	}
	if body.Visibility != "" {
		switch body.Visibility {
		case "public", "admin-only", "role-specific":
			updates["visibility"] = body.Visibility
		default:
			errors.JSONError(c, errors.New(errors.SYSTEM_BAD_REQUEST, "invalid visibility"))
			return
		}
	} else if body.IsPrivate != nil {
		// Legacy isPrivate flag: map to new visibility values
		if *body.IsPrivate {
			updates["visibility"] = "admin-only"
		} else {
			updates["visibility"] = "public"
		}
	}
	if body.Position != nil {
		updates["position"] = *body.Position
	}
	// A1-S1：分组名指针语义——未传（nil）不修改；传空串 = 移出分组（清空 sort_group）。
	// 校验（trim + rune 数上限）与 service.CreateChannel 共用 NormalizeSortGroup。
	if body.SortGroup != nil {
		normalized, err := NormalizeSortGroup(*body.SortGroup)
		if err != nil {
			errors.JSONError(c, err)
			return
		}
		updates["sort_group"] = normalized
	}
	// P0-3: 音质此前根本没被 body 接收，导致选择器静默无效。
	// 取值域与 service.CreateChannel 一致（fluent/standard/high/ultra）。
	if body.AudioQuality != "" {
		switch body.AudioQuality {
		case "fluent", "standard", "high", "ultra":
			updates["voice_quality"] = body.AudioQuality
		default:
			errors.JSONError(c, errors.New(errors.SYSTEM_BAD_REQUEST, "invalid audioQuality, must be one of: fluent, standard, high, ultra"))
			return
		}
	}

	if err := h.service.UpdateChannel(id, updates); err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, gin.H{"message": "channel updated"})
}

// DeleteChannel deletes a channel
//
// H2/H12：删除成功后必须让客户端知道（否则用户界面会留着一个已不存在的频道，
// 客户端还会继续尝试向它发消息/加入语音），并回收该频道在 LiveKit 的房间资源
// （否则 LiveKit 侧房间/参与者在频道删除后继续存活，形成幽灵房间）。
//
// 顺序与失败语义：
//  1. DB 事务删除（失败直接返回错误，此时什么都没发生）；
//  2. 向空间成员广播 channel_deleted —— 广播失败只记 WARN，不回滚删除；
//  3. 清理 LiveKit 房间 —— 失败只记 WARN（客户端收到事件后会主动断开语音，
//     LiveKit 残留房间由服务端空房回收兜底）。
func (h *Handler) DeleteChannel(c *gin.Context) {
	id := c.Param("id")
	deleted, err := h.service.DeleteChannel(id)
	if err != nil {
		errors.JSONError(c, err)
		return
	}

	BroadcastChannelDeleted(h.hub, h.service, deleted)
	if h.voiceCleaner != nil && len(deleted.LiveKitRooms) > 0 {
		if err := h.voiceCleaner.CleanupDeletedChannel(c.Request.Context(), deleted.ID, deleted.LiveKitRooms); err != nil {
			log.Printf("[channel] 删除频道后清理 LiveKit 资源失败 channel=%s rooms=%v: %v",
				deleted.ID, deleted.LiveKitRooms, err)
		}
	}

	errors.Success(c, gin.H{"message": "channel deleted"})
}

// BroadcastChannelDeleted 把 channel_deleted 事件定向送达该空间的全部在线成员。
//
// 供两条删除路径共用：客户端频道接口（channel.Handler.DeleteChannel）与
// 管理后台（admin.Handler.AdminDeleteChannel）——后者同样需要通知在线客户端，
// 否则用户界面上会残留一个已删除的频道。
//
// 不用 BroadcastToChannel：频道删除后订阅关系已无意义，且「频道列表」页面上的
// 用户未必订阅了该频道，只有按空间成员投递才能覆盖所有需要移除条目的人。
// 成员查询失败时跳过广播（fail-closed，审计 N9 先例）。
//
// 本函数不返回错误：广播失败只影响实时性（客户端下次拉取频道列表即自愈），
// 绝不能因此让删除结果变成失败。
func BroadcastChannelDeleted(hub *realtime.Hub, svc *Service, deleted *DeletedChannel) {
	if hub == nil || svc == nil || deleted == nil || deleted.SpaceID == "" {
		return
	}
	members := svc.SpaceMemberIDs(deleted.SpaceID)
	if len(members) == 0 {
		log.Printf("[channel] 频道已删除但未找到空间成员，跳过广播 channel=%s space=%s", deleted.ID, deleted.SpaceID)
		return
	}
	data, err := json.Marshal(map[string]interface{}{
		"type": "channel_deleted",
		"payload": map[string]interface{}{
			"channelId": deleted.ID,
			"spaceId":   deleted.SpaceID,
			"name":      deleted.Name,
			"type":      deleted.Type,
		},
	})
	if err != nil {
		log.Printf("[channel] 序列化 channel_deleted 事件失败 channel=%s: %v", deleted.ID, err)
		return
	}
	hub.BroadcastToUsers(members, data)
}

// PinMessage pins a message to the channel
func (h *Handler) PinMessage(c *gin.Context) {
	channelID := c.Param("id")
	var body struct {
		MessageID string `json:"messageId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.MessageID == "" {
		errors.JSONError(c, errors.ErrBadRequest.WithDetails("messageId required"))
		return
	}

	// Get previous pinned message ID for the broadcast payload
	var ch model.Channel
	previousPinnedID := ""
	if err := h.db.Select("pinned_message_id").First(&ch, "id = ?", channelID).Error; err == nil {
		if ch.PinnedMessageID != nil {
			previousPinnedID = *ch.PinnedMessageID
		}
	}

	if err := h.service.PinMessage(channelID, body.MessageID); err != nil {
		errors.JSONError(c, err)
		return
	}

	// Broadcast channel_pin_updated event
	if h.hub != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type": "channel_pin_updated",
			"payload": map[string]interface{}{
				"channelId":               channelID,
				"pinnedMessageId":         body.MessageID,
				"previousPinnedMessageId": previousPinnedID,
			},
		})
		h.hub.BroadcastToChannel(channelID, data)
	}

	errors.Success(c, gin.H{"message": "message pinned"})
}

// UnpinMessage removes the pinned message from the channel
func (h *Handler) UnpinMessage(c *gin.Context) {
	channelID := c.Param("id")
	if err := h.service.UnpinMessage(channelID); err != nil {
		errors.JSONError(c, err)
		return
	}

	// Broadcast channel_pin_updated event (pinnedMessageId is null)
	if h.hub != nil {
		data, _ := json.Marshal(map[string]interface{}{
			"type": "channel_pin_updated",
			"payload": map[string]interface{}{
				"channelId":               channelID,
				"pinnedMessageId":         nil,
				"previousPinnedMessageId": nil,
			},
		})
		h.hub.BroadcastToChannel(channelID, data)
	}

	errors.Success(c, gin.H{"message": "unpinned"})
}

// SetChannelMute 开/关当前用户对某个频道的静音（T4/S-1）。
// body: { muted: bool, durationMinutes?: int }——durationMinutes > 0 表示限时静音，缺省永久。
func (h *Handler) SetChannelMute(c *gin.Context) {
	channelID := c.Param("id")
	userID := middleware.GetUserID(c)

	var body struct {
		Muted           bool `json:"muted"`
		DurationMinutes int  `json:"durationMinutes"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		errors.JSONError(c, errors.ErrBadRequest)
		return
	}
	if body.DurationMinutes < 0 {
		errors.JSONError(c, errors.ErrBadRequest.WithDetails("durationMinutes must be >= 0"))
		return
	}

	if err := h.service.SetChannelMute(userID, channelID, body.Muted, body.DurationMinutes); err != nil {
		errors.JSONError(c, err)
		return
	}
	message := "channel unmuted"
	if body.Muted {
		message = "channel muted"
	}
	errors.Success(c, gin.H{"message": message})
}

// ListChannelMutes 返回当前用户生效中的频道静音清单（供客户端启动时批量拉取）。
func (h *Handler) ListChannelMutes(c *gin.Context) {
	userID := middleware.GetUserID(c)
	mutes, err := h.service.ListChannelMutes(userID)
	if err != nil {
		errors.JSONError(c, err)
		return
	}
	errors.Success(c, mutes)
}
