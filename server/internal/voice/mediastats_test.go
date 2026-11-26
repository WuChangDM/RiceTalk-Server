package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/livekit/protocol/livekit"

	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/tests/testutil"
)

// ===== T-P3C-06：房间媒体统计采集测试 =====

// TestMediaStats_CollectVideoAndAudio（验收 2）：fake ListParticipants 返回
// 1 条 SCREEN_SHARE 视频轨（3 层，最高 5000kbps）+ 1 条麦克风轨 → 一轮采集后
// PublishVideoKbps==5000、SubscribedVideoLayers==3、PublishAudioKbps==64。
func TestMediaStats_CollectVideoAndAudio(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	p := &livekit.ParticipantInfo{
		Identity: "user-A",
		Tracks: []*livekit.TrackInfo{
			{
				Type:     livekit.TrackType_VIDEO,
				Source:   livekit.TrackSource_SCREEN_SHARE,
				MimeType: "video/vp8",
				Layers: []*livekit.VideoLayer{
					{Quality: livekit.VideoQuality_LOW, Bitrate: 500_000},
					{Quality: livekit.VideoQuality_MEDIUM, Bitrate: 2000_000},
					{Quality: livekit.VideoQuality_HIGH, Bitrate: 5000_000},
				},
			},
			{Type: livekit.TrackType_AUDIO, Source: livekit.TrackSource_MICROPHONE, MimeType: "audio/opus"},
		},
	}
	fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{lkRoom: {p}}}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	seedAdminConfig(t, svc, 6000, true)

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("enforceVideoCap: %v", err)
	}

	stats := svc.GetRoomMediaStats()
	if len(stats) != 1 {
		t.Fatalf("stats rooms = %d, want 1", len(stats))
	}
	st := stats[0]
	if st.RoomID != svcDBRoomID(t, svc) {
		t.Errorf("RoomID = %q, want %q", st.RoomID, svcDBRoomID(t, svc))
	}
	if st.PublishVideoKbps != 5000 {
		// 最高层口径：simulcast 三层是同流三档，只有 HIGH 5000kbps 计入。
		t.Errorf("PublishVideoKbps = %d, want 5000 (max-layer口径)", st.PublishVideoKbps)
	}
	if st.SubscribedVideoLayers != 3 {
		t.Errorf("SubscribedVideoLayers = %d, want 3", st.SubscribedVideoLayers)
	}
	if st.PublishAudioKbps != 64 {
		t.Errorf("PublishAudioKbps = %d, want 64 (1 语音参与者估算)", st.PublishAudioKbps)
	}
}

// TestMediaStats_ReportPacketLossEndpoint（验收 3）：POST /rooms/:id/media-stats
// {"packetLossPct":4.2} → 200 且快照 PacketLossPct==4.2；120 被钳到 100。
func TestMediaStats_ReportPacketLossEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testutil.MustSetupTestDB()
	svc := NewService(db, config.DefaultConfig(), nil)
	h := &Handler{service: svc, db: db, cfg: config.DefaultConfig(), hub: nil}

	auth := func(c *gin.Context) {
		c.Set("user_id", "user-1")
		c.Set("username", "tester")
		c.Set("role", "MEMBER")
		c.Next()
	}
	r := gin.New()
	r.POST("/voice/rooms/:id/media-stats", auth, h.ReportMediaStats)

	report := func(loss float64) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]float64{"packetLossPct": loss})
		req, _ := http.NewRequest(http.MethodPost, "/voice/rooms/room-x/media-stats", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	if w := report(4.2); w.Code != http.StatusOK {
		t.Fatalf("report 4.2 status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var found *RoomMediaStat
	for i, st := range svc.GetRoomMediaStats() {
		if st.RoomID == "room-x" {
			found = &svc.GetRoomMediaStats()[i]
		}
	}
	if found == nil {
		t.Fatal("room-x snapshot missing after report")
	}
	if found.PacketLossPct != 4.2 {
		t.Errorf("PacketLossPct = %v, want 4.2", found.PacketLossPct)
	}

	// 120 钳到 100
	if w := report(120); w.Code != http.StatusOK {
		t.Fatalf("report 120 status = %d, want 200", w.Code)
	}
	for _, st := range svc.GetRoomMediaStats() {
		if st.RoomID == "room-x" && st.PacketLossPct != 100 {
			t.Errorf("PacketLossPct clamped = %v, want 100", st.PacketLossPct)
		}
	}
}

// TestMediaStats_EmptyRoomCleared：ListParticipants 返回 0 参与者的一轮后，
// 该房快照从 GetRoomMediaStats 消失（map 项已删防泄漏）。
func TestMediaStats_EmptyRoomCleared(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	p := &livekit.ParticipantInfo{
		Identity: "user-A",
		Tracks: []*livekit.TrackInfo{{
			Type: livekit.TrackType_VIDEO, Source: livekit.TrackSource_SCREEN_SHARE,
			Layers: []*livekit.VideoLayer{{Bitrate: 1000_000}},
		}},
	}
	fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{lkRoom: {p}}}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	seedAdminConfig(t, svc, 6000, true)

	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("round1: %v", err)
	}
	if len(svc.GetRoomMediaStats()) != 1 {
		t.Fatalf("round1 stats = %d rooms, want 1", len(svc.GetRoomMediaStats()))
	}

	// 房间空了
	fake.participants[lkRoom] = nil
	if err := svc.enforceVideoCap(context.Background()); err != nil {
		t.Fatalf("round2: %v", err)
	}
	if got := svc.GetRoomMediaStats(); len(got) != 0 {
		t.Errorf("round2 stats = %d rooms (%v), want 0 (empty room cleared)", len(got), got)
	}
}

// TestMediaStats_RoomFinishedWebhook（验收 4）：room_finished webhook 后该房
// 从 GetRoomMediaStats() 消失。
func TestMediaStats_RoomFinishedWebhook(t *testing.T) {
	db := testutil.MustSetupTestDB()
	svc := NewService(db, config.DefaultConfig(), nil)
	h := &Handler{service: svc, db: db, cfg: config.DefaultConfig(), hub: nil}

	room := model.VoiceRoom{ID: idgen.NextString(), SpaceID: idgen.NextString()}
	if err := db.Create(&room).Error; err != nil {
		t.Fatalf("create room: %v", err)
	}
	roomName := "rrt-room-" + room.ID

	// 先造一条快照
	svc.collectMediaStats(room.ID, []*livekit.ParticipantInfo{{
		Identity: "user-A",
		Tracks: []*livekit.TrackInfo{{
			Type: livekit.TrackType_VIDEO, Source: livekit.TrackSource_SCREEN_SHARE,
			Layers: []*livekit.VideoLayer{{Bitrate: 2000_000}},
		}},
	}})
	if len(svc.GetRoomMediaStats()) != 1 {
		t.Fatalf("pre-finish stats = %d, want 1", len(svc.GetRoomMediaStats()))
	}

	h.handleRoomFinished(&WebhookEvent{
		Event: "room_finished",
		Room:  &livekit.Room{Name: roomName},
	})

	if got := svc.GetRoomMediaStats(); len(got) != 0 {
		t.Errorf("post-finish stats = %v, want empty (map item deleted)", got)
	}
}

// TestMediaStats_MaxLayerVsCapSum 口径区分注释锚：同房内两个发布者各自最高层
// 求和（5000+3000=8000）参与 PublishVideoKbps；码率巡检（T-P3C-04）全层求和
// 另有口径——两者互不影响。
func TestMediaStats_TwoPublishers(t *testing.T) {
	lkRoom := "lk-" + idgen.NextString()
	fake := &fakeRoomService{participants: map[string][]*livekit.ParticipantInfo{
		lkRoom: {
			{Identity: "user-A", Tracks: []*livekit.TrackInfo{{
				Type: livekit.TrackType_VIDEO, Source: livekit.TrackSource_SCREEN_SHARE,
				Layers: []*livekit.VideoLayer{{Bitrate: 5000_000}, {Bitrate: 500_000}},
			}}},
			{Identity: "user-B", Tracks: []*livekit.TrackInfo{{
				Type: livekit.TrackType_VIDEO, Source: livekit.TrackSource_CAMERA,
				Layers: []*livekit.VideoLayer{{Bitrate: 3000_000}},
			}}},
		},
	}}
	svc := setupVideoCapRoom(t, fake, lkRoom)
	seedAdminConfig(t, svc, 6000, true)

	_ = svc.enforceVideoCap(context.Background())
	var got *RoomMediaStat
	for i := range svc.GetRoomMediaStats() {
		st := svc.GetRoomMediaStats()[i]
		if st.RoomID == svcDBRoomID(t, svc) {
			got = &st
		}
	}
	if got == nil {
		t.Fatal("stats missing")
	}
	// user-A 最高层 5000 + user-B 3000 = 8000（跨发布者求和，发布者内取最高层）
	if got.PublishVideoKbps != 8000 {
		t.Errorf("PublishVideoKbps = %d, want 8000", got.PublishVideoKbps)
	}
	// user-A 2 层 + user-B 1 层 = 3
	if got.SubscribedVideoLayers != 3 {
		t.Errorf("SubscribedVideoLayers = %d, want 3", got.SubscribedVideoLayers)
	}
	if got.UpdatedAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("UpdatedAt in future: %v", got.UpdatedAt)
	}
}
