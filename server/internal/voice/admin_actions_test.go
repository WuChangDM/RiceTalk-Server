package voice

// H7 回归：管理动作（静音/踢人）必须区分「目标不在房间」并暴露 LiveKit 同步结果。
//
// 修复前 MuteParticipant/KickParticipant 不检查 RowsAffected：踢一个早已离开的
// 用户也返回成功，管理端无法察觉操作落空；LiveKit 调用失败也被静默吞掉。
// 修复后：目标不在房间 → 404 VOICE_PARTICIPANT_NOT_FOUND；LiveKit 未同步 →
// 200 + livekitSynced=false（DB 已生效，客户端可提示手动重连）。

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
	"gorm.io/gorm"

	"ridgericetalk/core/errors"
	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/tests/testutil"
)

// fakeRoomDeleter 记录 DeleteRoom 调用（H12：删频道清理 LiveKit 房间）。
type fakeRoomDeleter struct {
	rooms []string
	errs  map[string]error
}

func (f *fakeRoomDeleter) DeleteRoom(_ context.Context, req *livekit.DeleteRoomRequest) (*livekit.DeleteRoomResponse, error) {
	f.rooms = append(f.rooms, req.Room)
	if f.errs != nil {
		if err, ok := f.errs[req.Room]; ok {
			return nil, err
		}
	}
	return &livekit.DeleteRoomResponse{}, nil
}

// newVoiceAdminFixture 建一个房间 + 一名在房参与者。
func newVoiceAdminFixture(t *testing.T) (*Service, *gorm.DB, *model.VoiceRoom, *model.VoiceParticipant) {
	t.Helper()
	db := testutil.MustSetupTestDB()
	// config.DefaultConfig() 内置 LiveKit 开发三件套（ws://localhost:7880 + devkey/devsecret，
	// 见 internal/config/config.go:202-204），NewService 见三者非空就会建真实 RoomServiceClient
	// （internal/voice/service.go:64-67）。那会让「未配置 LiveKit」分支永不可达：
	// 静音/踢人测试会真的去拨 localhost:7880，livekitSynced 恒为 false。
	// 这里显式清空三个字段，保证测试不依赖任何外部 LiveKit 实例。
	cfg := config.DefaultConfig()
	cfg.LiveKitURL = ""
	cfg.LiveKitAPIKey = ""
	cfg.LiveKitAPISecret = ""
	svc := NewService(db, cfg, nil)

	room := &model.VoiceRoom{ID: idgen.NextString(), SpaceID: idgen.NextString(), LiveKitRoom: "lk-" + idgen.NextString()}
	if err := db.Create(room).Error; err != nil {
		t.Fatalf("create room: %v", err)
	}
	p := &model.VoiceParticipant{ID: idgen.NextString(), RoomID: room.ID, UserID: "user-1", JoinedAt: time.Now()}
	if err := db.Create(p).Error; err != nil {
		t.Fatalf("create participant: %v", err)
	}
	return svc, db, room, p
}

func assertVoiceParticipantNotFound(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error for missing participant, got nil")
	}
	appErr, ok := err.(*errors.AppError)
	if !ok {
		t.Fatalf("expected *errors.AppError, got %T: %v", err, err)
	}
	if appErr.Code != errors.VOICE_PARTICIPANT_NOT_FOUND {
		t.Fatalf("expected code %s, got %s", errors.VOICE_PARTICIPANT_NOT_FOUND, appErr.Code)
	}
	if appErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", appErr.Status)
	}
}

func TestMuteParticipantRejectsMissingParticipant(t *testing.T) {
	svc, _, room, _ := newVoiceAdminFixture(t)

	// 不存在的用户
	if _, err := svc.MuteParticipant(context.Background(), "ghost", room.ID, true); err == nil {
		t.Fatal("expected error when target never joined")
	} else {
		assertVoiceParticipantNotFound(t, err)
	}

	// 已离开的用户：left_at 非空，同样必须 404（修复前会静默成功）
	p2 := &model.VoiceParticipant{ID: idgen.NextString(), RoomID: room.ID, UserID: "user-left", JoinedAt: time.Now()}
	leftAt := time.Now().Add(-time.Minute)
	p2.LeftAt = &leftAt
	if err := svc.db.Create(p2).Error; err != nil {
		t.Fatalf("create left participant: %v", err)
	}
	if _, err := svc.MuteParticipant(context.Background(), "user-left", room.ID, true); err == nil {
		t.Fatal("expected 404 for participant who already left")
	} else {
		assertVoiceParticipantNotFound(t, err)
	}
}

func TestMuteParticipantUpdatesStateWithoutLiveKit(t *testing.T) {
	svc, db, room, _ := newVoiceAdminFixture(t)

	synced, err := svc.MuteParticipant(context.Background(), "user-1", room.ID, true)
	if err != nil {
		t.Fatalf("mute: %v", err)
	}
	// roomClient == nil（未配置 LiveKit）时视为无需同步，返回 true
	if !synced {
		t.Fatal("expected livekitSynced=true when LiveKit is not configured")
	}

	var p model.VoiceParticipant
	if err := db.First(&p, "room_id = ? AND user_id = ?", room.ID, "user-1").Error; err != nil {
		t.Fatalf("reload participant: %v", err)
	}
	if !p.IsMuted {
		t.Fatal("is_muted should be true after mute")
	}

	if _, err := svc.MuteParticipant(context.Background(), "user-1", room.ID, false); err != nil {
		t.Fatalf("unmute: %v", err)
	}
	if err := db.First(&p, "room_id = ? AND user_id = ?", room.ID, "user-1").Error; err != nil {
		t.Fatalf("reload participant: %v", err)
	}
	if p.IsMuted {
		t.Fatal("is_muted should be false after unmute")
	}
}

func TestKickParticipantMarksLeftAndRejectsSecondKick(t *testing.T) {
	svc, db, room, _ := newVoiceAdminFixture(t)

	synced, err := svc.KickParticipant(context.Background(), "user-1", room.ID)
	if err != nil {
		t.Fatalf("kick: %v", err)
	}
	if !synced {
		t.Fatal("expected livekitSynced=true when LiveKit is not configured")
	}

	var p model.VoiceParticipant
	if err := db.First(&p, "room_id = ? AND user_id = ?", room.ID, "user-1").Error; err != nil {
		t.Fatalf("reload participant: %v", err)
	}
	if p.LeftAt == nil {
		t.Fatal("left_at should be set after kick")
	}
	if p.DisconnectReason != "kicked" {
		t.Fatalf("disconnect_reason = %q, want kicked", p.DisconnectReason)
	}

	// 重复踢：修复前恒成功，现在必须 404（幂等性由调用方展示而非服务端伪装成功）
	if _, err := svc.KickParticipant(context.Background(), "user-1", room.ID); err == nil {
		t.Fatal("expected 404 when kicking an already-left participant")
	} else {
		assertVoiceParticipantNotFound(t, err)
	}
}

func TestCleanupDeletedChannelDeletesRooms(t *testing.T) {
	svc, _, _, _ := newVoiceAdminFixture(t)
	deleter := &fakeRoomDeleter{}
	svc.SetRoomDeleter(deleter)

	if err := svc.CleanupDeletedChannel(context.Background(), "ch-1", []string{"lk-a", "lk-b", ""}); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if len(deleter.rooms) != 2 {
		t.Fatalf("expected 2 DeleteRoom calls (empty room name skipped), got %v", deleter.rooms)
	}
}

func TestCleanupDeletedChannelToleratesNotFound(t *testing.T) {
	svc, _, _, _ := newVoiceAdminFixture(t)
	deleter := &fakeRoomDeleter{errs: map[string]error{"lk-gone": &fakeTwirpError{"twirp error not_found: room not found"}}}
	svc.SetRoomDeleter(deleter)

	if err := svc.CleanupDeletedChannel(context.Background(), "ch-1", []string{"lk-gone"}); err != nil {
		t.Fatalf("not_found must be treated as already cleaned, got %v", err)
	}
}

func TestCleanupDeletedChannelAggregatesFailures(t *testing.T) {
	svc, _, _, _ := newVoiceAdminFixture(t)
	deleter := &fakeRoomDeleter{errs: map[string]error{
		"lk-bad": &fakeTwirpError{"twirp error internal: boom"},
	}}
	svc.SetRoomDeleter(deleter)

	err := svc.CleanupDeletedChannel(context.Background(), "ch-1", []string{"lk-bad"})
	if err == nil {
		t.Fatal("expected error when DeleteRoom fails")
	}
	if want := "lk-bad"; !bytes.Contains([]byte(err.Error()), []byte(want)) {
		t.Fatalf("error should mention failing room %q, got %v", want, err)
	}
}

type fakeTwirpError struct{ msg string }

func (e *fakeTwirpError) Error() string { return e.msg }

// newVoiceAdminRouter 挂 mute/kick 两条路由，注入已登录上下文。
func newVoiceAdminRouter(t *testing.T) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testutil.MustSetupTestDB()
	h := NewHandler(db, config.DefaultConfig(), nil)
	auth := func(c *gin.Context) {
		c.Set("user_id", "admin-1")
		c.Set("username", "admin")
		c.Set("role", "ADMIN")
		c.Next()
	}
	r := gin.New()
	api := r.Group("/api/v1")
	api.POST("/voice/participants/:id/mute", auth, h.MuteParticipant)
	api.POST("/voice/participants/:id/kick", auth, h.KickParticipant)
	return h, r
}

func TestHandlerMuteReturns404ForMissingParticipant(t *testing.T) {
	h, r := newVoiceAdminRouter(t)
	room := &model.VoiceRoom{ID: idgen.NextString(), SpaceID: idgen.NextString()}
	if err := h.db.Create(room).Error; err != nil {
		t.Fatalf("create room: %v", err)
	}

	body, _ := json.Marshal(map[string]interface{}{"roomId": room.ID, "muted": true})
	req := httptest.NewRequest("POST", "/api/v1/voice/participants/ghost/mute", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["code"] != string(errors.VOICE_PARTICIPANT_NOT_FOUND) {
		t.Fatalf("expected code %s, got %v", errors.VOICE_PARTICIPANT_NOT_FOUND, resp["code"])
	}
}

func TestHandlerKickReturns200WithLivekitSynced(t *testing.T) {
	h, r := newVoiceAdminRouter(t)
	room := &model.VoiceRoom{ID: idgen.NextString(), SpaceID: idgen.NextString()}
	if err := h.db.Create(room).Error; err != nil {
		t.Fatalf("create room: %v", err)
	}
	p := &model.VoiceParticipant{ID: idgen.NextString(), RoomID: room.ID, UserID: "target-1", JoinedAt: time.Now()}
	if err := h.db.Create(p).Error; err != nil {
		t.Fatalf("create participant: %v", err)
	}

	body, _ := json.Marshal(map[string]interface{}{"roomId": room.ID})
	req := httptest.NewRequest("POST", "/api/v1/voice/participants/target-1/kick", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data["userId"] != "target-1" {
		t.Fatalf("body.userId = %v, want target-1", resp.Data["userId"])
	}
	if resp.Data["livekitSynced"] != true {
		t.Fatalf("body.livekitSynced = %v, want true (LiveKit not configured)", resp.Data["livekitSynced"])
	}
}
