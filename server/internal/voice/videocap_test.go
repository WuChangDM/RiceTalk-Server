package voice

import (
	"context"
	"testing"

	"github.com/livekit/protocol/livekit"

	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/model"
)

// ===== T-P3C-04：SFU 超限降层巡检测试（fake RoomService 注入） =====

// fakeRoomService 记录 UpdateParticipant 调用并按脚本返回参与者快照。
type fakeRoomService struct {
	participants map[string][]*livekit.ParticipantInfo // room -> participants
	updates      []*livekit.UpdateParticipantRequest
}

func (f *fakeRoomService) ListParticipants(ctx context.Context, req *livekit.ListParticipantsRequest) (*livekit.ListParticipantsResponse, error) {
	return &livekit.ListParticipantsResponse{Participants: f.participants[req.Room]}, nil
}

func (f *fakeRoomService) UpdateParticipant(ctx context.Context, req *livekit.UpdateParticipantRequest) (*livekit.ParticipantInfo, error) {
	f.updates = append(f.updates, req)
	return &livekit.ParticipantInfo{Identity: req.Identity}, nil
}

// videoParticipant 构造一个带视频轨的参与者（layers 每层 bitrate kbps 指定）。
func videoParticipant(identity string, layerBitrates ...uint32) *livekit.ParticipantInfo {
	var layers []*livekit.VideoLayer
	for _, bps := range layerBitrates {
		layers = append(layers, &livekit.VideoLayer{Quality: livekit.VideoQuality_HIGH, Bitrate: bps})
	}
	return &livekit.ParticipantInfo{
		Identity: identity,
		Tracks: []*livekit.TrackInfo{{
			Type:   livekit.TrackType_VIDEO,
			Source: livekit.TrackSource_SCREEN_SHARE,
			Layers: layers,
		}},
	}
}

// audioParticipant 构造一个仅音频轨的参与者。
func audioParticipant(identity string) *livekit.ParticipantInfo {
	return &livekit.ParticipantInfo{
		Identity: identity,
		Tracks: []*livekit.TrackInfo{{
			Type:   livekit.TrackType_AUDIO,
			Source: livekit.TrackSource_MICROPHONE,
		}},
	}
}

// setupVideoCapRoom 建 DB 语音房 + 注 fake RoomService + 种 AdminConfig。
func setupVideoCapRoom(t *testing.T, fake *fakeRoomService, lkRoom string) *Service {
	t.Helper()
	svc, _, roomID := setupTokenTestRoom(t)
	room := &model.VoiceRoom{}
	if err := svc.db.First(room, "id = ?", roomID).Error; err != nil {
		t.Fatalf("load room: %v", err)
	}
	room.LiveKitRoom = lkRoom
	if err := svc.db.Save(room).Error; err != nil {
		t.Fatalf("set LiveKitRoom: %v", err)
	}
	svc.lkRoomSvc = fake
	return svc
}

// seedAdminConfig 直接插 AdminConfig 行。两列均带 gorm default，Create 会跳过
// 零值（cap=0 落库成默认 6000、enforced=false 落库成 true）——建行后显式 Update。
func seedAdminConfig(t *testing.T, svc *Service, capKbps int, enforced bool) {
	t.Helper()
	ac := &model.AdminConfig{ID: idgen.NextString(), VideoMaxBitrateKbps: 6000, VideoCapEnforced: true}
	if err := svc.db.Create(ac).Error; err != nil {
		t.Fatalf("seed admin config: %v", err)
	}
	if err := svc.db.Model(ac).Updates(map[string]interface{}{
		"video_max_bitrate_kbps": capKbps,
		"video_cap_enforced":     enforced,
	}).Error; err != nil {
		t.Fatalf("set cap/enforced: %v", err)
	}
}

// hasScreenShareSource 断言 Permission.CanPublishSources 是否含 SCREEN_SHARE。
func hasScreenShareSource(perm *livekit.ParticipantPermission) bool {
	for _, s := range perm.GetCanPublishSources() {
		if s == livekit.TrackSource_SCREEN_SHARE {
			return true
		}
	}
	return false
}

// TestEnforceVideoCap_RestrictOverLimit（验收 2）：A 视频 8000kbps + B 音频，
// cap=6000/enforced=true → 对 A UpdateParticipant 且 CanPublishSources 不含 SCREEN_SHARE。
func TestEnforceVideoCap_RestrictOverLimit(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{
		lkRoom: {videoParticipant("user-A", 8000_000), audioParticipant("user-B")},
	}}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	seedAdminConfig(t, svc, 6000, true)

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("enforceVideoCap: %v", err)
	}

	if len(fake.updates) != 1 {
		t.Fatalf("UpdateParticipant calls = %d, want exactly 1 (only A)", len(fake.updates))
	}
	upd := fake.updates[0]
	if upd.Identity != "user-A" {
		t.Errorf("restricted identity = %q, want user-A (audio-only B untouched)", upd.Identity)
	}
	if upd.Room != lkRoom {
		t.Errorf("restricted room = %q, want %q", upd.Room, lkRoom)
	}
	if upd.Permission == nil {
		t.Fatal("expected Permission on update request")
	}
	if hasScreenShareSource(upd.Permission) {
		t.Errorf("CanPublishSources = %v, want no SCREEN_SHARE", upd.Permission.CanPublishSources)
	}
	if !upd.Permission.CanPublish || !upd.Permission.CanSubscribe || !upd.Permission.CanPublishData {
		t.Errorf("base perms = pub:%v sub:%v data:%v, want all true", upd.Permission.CanPublish, upd.Permission.CanSubscribe, upd.Permission.CanPublishData)
	}
}

// TestEnforceVideoCap_RestoreUnderLimit（验收 3）：第一轮 A 超 8000kbps 被剥夺；
// 第二轮 A 降为 3000kbps → 对 A 再次 UpdateParticipant 且 CanPublishSources 重新含 SCREEN_SHARE。
func TestEnforceVideoCap_RestoreUnderLimit(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	shared := map[string][]*livekit.ParticipantInfo{
		lkRoom: {videoParticipant("user-A", 8000_000)},
	}
	fake := &fakeRoomService{participants: shared}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	seedAdminConfig(t, svc, 6000, true)
	ctx := context.Background()

	// 第一轮：超限剥夺
	if err := svc.enforceVideoCap(ctx); err != nil {
		t.Fatalf("round1: %v", err)
	}
	if len(fake.updates) != 1 {
		t.Fatalf("round1 updates = %d, want 1", len(fake.updates))
	}

	// 第二轮：降到 3000kbps，恢复
	shared[lkRoom] = []*livekit.ParticipantInfo{videoParticipant("user-A", 3000_000)}
	if err := svc.enforceVideoCap(ctx); err != nil {
		t.Fatalf("round2: %v", err)
	}
	if len(fake.updates) != 2 {
		t.Fatalf("round2 updates = %d, want 2 (restore call issued)", len(fake.updates))
	}
	restored := fake.updates[1]
	if restored.Identity != "user-A" {
		t.Errorf("restored identity = %q, want user-A", restored.Identity)
	}
	if !hasScreenShareSource(restored.Permission) {
		t.Errorf("restored CanPublishSources = %v, want SCREEN_SHARE back", restored.Permission.CanPublishSources)
	}
}

// TestEnforceVideoCap_DisabledOrUnlimited（验收 4 前半）：enforced=false 或
// cap=0（不限）时任何 bitrate 下 UpdateParticipant 调用次数==0。
func TestEnforceVideoCap_DisabledOrUnlimited(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capKbps  int
		enforced bool
		bitrate  uint32
	}{
		{"not_enforced", 6000, false, 8000_000},
		{"cap_zero_unlimited", 0, true, 8000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lkRoom := "lk-" + idgen.NextString()
			fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{
				lkRoom: {videoParticipant("user-A", tc.bitrate)},
			}}
			svc := setupVideoCapRoom(t, fake, lkRoom)
			seedAdminConfig(t, svc, tc.capKbps, tc.enforced)

			if err := svc.enforceVideoCap(context.Background()); err != nil {
				t.Fatalf("enforceVideoCap: %v", err)
			}
			if len(fake.updates) != 0 {
				t.Errorf("UpdateParticipant calls = %d, want 0 (%s)", len(fake.updates), tc.name)
			}
		})
	}
}

// TestEnforceVideoCap_NilRoomService（验收 4 后半）：未配置 LiveKit
// （lkRoomSvc==nil）时 enforceVideoCap 直接 nil 不 panic。
func TestEnforceVideoCap_NilRoomService(t *testing.T) {
	svc, _, roomID := setupTokenTestRoom(t)
	room := &model.VoiceRoom{}
	if err := svc.db.First(room, "id = ?", roomID).Error; err != nil {
		t.Fatalf("load room: %v", err)
	}
	room.LiveKitRoom = "lk-" + idgen.NextString()
	if err := svc.db.Save(room).Error; err != nil {
		t.Fatalf("save: %v", err)
	}
	seedAdminConfig(t, svc, 6000, true)

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("enforceVideoCap with nil lkRoomSvc = %v, want nil", err)
	}
}

// TestEnforceVideoCap_LiveKitUnreachable：ListParticipants 报错时本轮跳过不误伤
// （UpdateParticipant 次数==0，错误不上抛终止循环）。
func TestEnforceVideoCap_LiveKitUnreachable(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	boom := &errRoomService{listErr: context.DeadlineExceeded}
	svc := setupVideoCapRoom(t, nil, lkRoom)
	svc.lkRoomSvc = boom
	seedAdminConfig(t, svc, 6000, true)

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("enforceVideoCap should skip unreachable room, got %v", err)
	}
	if len(boom.updates) != 0 {
		t.Errorf("updates = %d, want 0", len(boom.updates))
	}
}

// errRoomService 恒报错的 fake（模拟 LiveKit 不可达）。
type errRoomService struct {
	listErr error
	updates []*livekit.UpdateParticipantRequest
}

func (e *errRoomService) ListParticipants(ctx context.Context, req *livekit.ListParticipantsRequest) (*livekit.ListParticipantsResponse, error) {
	return nil, e.listErr
}

func (e *errRoomService) UpdateParticipant(ctx context.Context, req *livekit.UpdateParticipantRequest) (*livekit.ParticipantInfo, error) {
	e.updates = append(e.updates, req)
	return nil, nil
}
