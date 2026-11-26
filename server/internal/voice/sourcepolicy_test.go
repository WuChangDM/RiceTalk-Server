package voice

import (
	"context"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"

	"ridgericetalk/core/errors"
	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/model"
	"ridgericetalk/middleware"
)

// ===== T-P3C-05：来源策略（共享 vs 游戏抢占）测试 =====

// seedSharePolicy 设 AdminConfig 行 policy（cap 固定 6000/enforced=true）。
// GORM default 零值陷阱：VideoSourcePolicy 默认 coexist 非零值可 Create 写入，
// 但为统一口径仍走 seedAdminConfig 后显式 Update。
func seedSharePolicy(t *testing.T, svc *Service, policy string) {
	t.Helper()
	seedAdminConfig(t, svc, 6000, true)
	ac := &model.AdminConfig{}
	if err := svc.db.First(ac).Error; err != nil {
		t.Fatalf("load admin config: %v", err)
	}
	if err := svc.db.Model(ac).Update("video_source_policy", policy).Error; err != nil {
		t.Fatalf("set policy: %v", err)
	}
}

// addSpaceMember 给既有空间的另一用户补 membership（createSpaceAndMembership
// 会以新 OwnerID 重建同 ID space 触发主键冲突，故单独建 membership）。
func addSpaceMember(t *testing.T, svc *Service, spaceID, userID string) {
	t.Helper()
	membership := &model.Membership{
		ID:      idgen.NextString(),
		SpaceID: spaceID,
		UserID:  userID,
		Role:    middleware.RoleMember,
	}
	if err := svc.db.Create(membership).Error; err != nil {
		t.Fatalf("create membership: %v", err)
	}
}

// seedShareSession 建活跃共享会话（StartedAt 可控，供最早保留判定）。
func seedShareSession(t *testing.T, svc *Service, userID, roomID string, startedAt time.Time) {
	t.Helper()
	sess := &model.ScreenShareSession{
		ID:        idgen.NextString(),
		UserID:    userID,
		SpaceID:   idgen.NextString(),
		ChannelID: roomID,
		ShareType: "screen",
		Active:    true,
		Status:    "active",
		StartedAt: startedAt,
	}
	if err := svc.db.Create(sess).Error; err != nil {
		t.Fatalf("seed share session: %v", err)
	}
}

// sharePublisher 构造带 SCREEN_SHARE 轨的参与者。
func sharePublisher(identity string) *livekit.ParticipantInfo {
	return &livekit.ParticipantInfo{
		Identity: identity,
		Tracks: []*livekit.TrackInfo{{
			Type:   livekit.TrackType_VIDEO,
			Source: livekit.TrackSource_SCREEN_SHARE,
			Layers: []*livekit.VideoLayer{{Quality: livekit.VideoQuality_HIGH, Bitrate: 3000_000}},
		}},
	}
}

// TestSourcePolicy_TokenRejectWhenActive（验收 2）：screen_first 且 DB 已有该
// channel 活跃会话 → B 的 :share token 返回 SCREEN_SHARE_ALREADY_ACTIVE；
// B 的普通身份 token（identity=""）仍正常签发。
func TestSourcePolicy_TokenRejectWhenActive(t *testing.T) {
	svc, userIDA, roomID := setupTokenTestRoom(t)
	seedSharePolicy(t, svc, "screen_first")
	seedShareSession(t, svc, userIDA, roomID, time.Now().Add(-time.Minute))

	userB := idgen.NextString()
	addSpaceMember(t, svc, roomSpaceID(t, svc, roomID), userB)

	_, err := svc.GenerateTokenWithIdentity(userB, "userb", middleware.RoleMember, roomID, userB+ShareIdentitySuffix)
	if err == nil {
		t.Fatal("expected :share token rejection, got nil")
	}
	appErr, ok := err.(*errors.AppError)
	if !ok || appErr.Code != errors.SCREEN_SHARE_ALREADY_ACTIVE {
		t.Fatalf("expected SCREEN_SHARE_ALREADY_ACTIVE, got %v", err)
	}

	// 普通身份不受影响（语音仍可进）。
	token, err := svc.GenerateTokenWithIdentity(userB, "userb", middleware.RoleMember, roomID, "")
	if err != nil {
		t.Fatalf("normal identity token should pass, got %v", err)
	}
	if token == "" {
		t.Fatal("expected non-empty token")
	}
}

// TestSourcePolicy_CoexistAndGameFirst（验收 3）：coexist 时 :share token 正常签出
// （回归现状）；game_first 行为与 screen_first 一致（同错误码）。
func TestSourcePolicy_CoexistAndGameFirst(t *testing.T) {
	// coexist：已有活跃会话，:share token 仍签出
	svc, userIDA, roomID := setupTokenTestRoom(t)
	seedSharePolicy(t, svc, "coexist")
	seedShareSession(t, svc, userIDA, roomID, time.Now())
	userB := idgen.NextString()
	addSpaceMember(t, svc, roomSpaceID(t, svc, roomID), userB)

	if _, err := svc.GenerateTokenWithIdentity(userB, "userb", middleware.RoleMember, roomID, userB+ShareIdentitySuffix); err != nil {
		t.Fatalf("coexist: :share token should pass, got %v", err)
	}

	// game_first：同场景拒发，同错误码
	svc2, userIDA2, roomID2 := setupTokenTestRoom(t)
	seedSharePolicy(t, svc2, "game_first")
	seedShareSession(t, svc2, userIDA2, roomID2, time.Now())
	userC := idgen.NextString()
	addSpaceMember(t, svc2, roomSpaceID(t, svc2, roomID2), userC)

	_, err := svc2.GenerateTokenWithIdentity(userC, "userc", middleware.RoleMember, roomID2, userC+ShareIdentitySuffix)
	if err == nil {
		t.Fatal("game_first: expected rejection")
	}
	appErr, ok := err.(*errors.AppError)
	if !ok || appErr.Code != errors.SCREEN_SHARE_ALREADY_ACTIVE {
		t.Fatalf("game_first: expected SCREEN_SHARE_ALREADY_ACTIVE, got %v", err)
	}
}

// TestSourcePolicy_PreemptionKeepsOldest（验收 4）：fake ListParticipants 返回
// 两个 :share 身份的 SCREEN_SHARE 发布者，DB 较早 StartedAt 属 A → 一轮后
// removeShareParticipant seam 收到 identity==B+":share"，且 B 的会话行
// active=false、A 保持 true。
func TestSourcePolicy_PreemptionKeepsOldest(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	now := time.Now()
	fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{
		lkRoom: {sharePublisher("userA" + ShareIdentitySuffix), sharePublisher("userB" + ShareIdentitySuffix)},
	}}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	var removed []string
	svc.removeShareParticipant = func(ctx context.Context, room, identity string) {
		removed = append(removed, room+"|"+identity)
	}
	// 抢占不依赖码率上限，但 enforced=false 会整轮跳过——保持 enforced=true/cap=6000。
	seedSharePolicy(t, svc, "screen_first")
	seedShareSession(t, svc, "userA", svcDBRoomID(t, svc), now.Add(-5*time.Minute))
	seedShareSession(t, svc, "userB", svcDBRoomID(t, svc), now)

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("enforceVideoCap: %v", err)
	}

	// RPC 断言：仅 B+:share 被移除（room 对得上）
	if len(removed) != 1 {
		t.Fatalf("RemoveParticipant calls = %d (%v), want exactly 1", len(removed), removed)
	}
	if removed[0] != lkRoom+"|userB"+ShareIdentitySuffix {
		t.Errorf("removed = %q, want %q", removed[0], lkRoom+"|userB"+ShareIdentitySuffix)
	}

	// DB 级联断言
	var sessA, sessB model.ScreenShareSession
	if err := svc.db.Where("channel_id = ? AND user_id = ?", svcDBRoomID(t, svc), "userA").First(&sessA).Error; err != nil {
		t.Fatalf("load A session: %v", err)
	}
	if err := svc.db.Where("channel_id = ? AND user_id = ?", svcDBRoomID(t, svc), "userB").First(&sessB).Error; err != nil {
		t.Fatalf("load B session: %v", err)
	}
	if !sessA.Active {
		t.Errorf("keeper A session active = false, want true")
	}
	if sessB.Active {
		t.Errorf("preempted B session active = true, want false")
	}
	if sessB.EndedReason != "source_policy_preempt" {
		t.Errorf("B ended_reason = %q, want source_policy_preempt", sessB.EndedReason)
	}
}

// TestSourcePolicy_SinglePublisherNoOp：单 :share 发布者不触发抢占（回归）。
func TestSourcePolicy_SinglePublisherNoOp(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{
		lkRoom: {sharePublisher("userA" + ShareIdentitySuffix)},
	}}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	seedSharePolicy(t, svc, "screen_first")
	seedShareSession(t, svc, "userA", svcDBRoomID(t, svc), time.Now())

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("enforceVideoCap: %v", err)
	}
	var sess model.ScreenShareSession
	if err := svc.db.Where("channel_id = ?", svcDBRoomID(t, svc)).First(&sess).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if !sess.Active {
		t.Errorf("single publisher session should stay active")
	}
}

// roomSpaceID 查房间所属空间 ID。
func roomSpaceID(t *testing.T, svc *Service, roomID string) string {
	t.Helper()
	var room model.VoiceRoom
	if err := svc.db.First(&room, "id = ?", roomID).Error; err != nil {
		t.Fatalf("load room: %v", err)
	}
	return room.SpaceID
}

// svcDBRoomID 查 LiveKit 房名对应的业务房间 ID。
func svcDBRoomID(t *testing.T, svc *Service) string {
	t.Helper()
	var room model.VoiceRoom
	if err := svc.db.Where("live_kit_room LIKE ?", "lk-%").First(&room).Error; err != nil {
		t.Fatalf("load room by lk name: %v", err)
	}
	return room.ID
}
