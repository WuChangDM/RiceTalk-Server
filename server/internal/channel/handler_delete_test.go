package channel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/internal/realtime"
	"ridgericetalk/tests/testutil"
)

// fakeVoiceCleaner 记录频道删除后是否被要求清理 LiveKit 房间（H12）。
type fakeVoiceCleaner struct {
	calls     int
	channelID string
	rooms     []string
	err       error
}

func (f *fakeVoiceCleaner) CleanupDeletedChannel(_ context.Context, channelID string, livekitRooms []string) error {
	f.calls++
	f.channelID = channelID
	f.rooms = append([]string(nil), livekitRooms...)
	return f.err
}

// newDeleteChannelFixture 造一个「空间 + 语音频道 + LiveKit 房间 + 两名成员」的现场。
func newDeleteChannelFixture(t *testing.T, cleaner ChannelVoiceCleaner) (*Handler, *realtime.Hub, *model.Space, *model.Channel, *model.VoiceRoom) {
	t.Helper()
	db := testutil.MustSetupTestDB()
	cfg := config.DefaultConfig()
	hub := realtime.NewHub(testutil.TestLogger())
	go hub.Run()
	time.Sleep(50 * time.Millisecond)

	space := createTestSpace(db)
	for _, userID := range []string{"member-1", "member-2"} {
		m := &model.Membership{ID: idgen.NextString(), UserID: userID, SpaceID: space.ID, Role: "MEMBER", JoinedAt: time.Now()}
		if err := db.Create(m).Error; err != nil {
			t.Fatalf("create membership: %v", err)
		}
	}

	ch := &model.Channel{ID: idgen.NextString(), SpaceID: space.ID, Name: "voice-1", Type: "voice", Position: 0}
	if err := db.Create(ch).Error; err != nil {
		t.Fatalf("create channel: %v", err)
	}
	room := &model.VoiceRoom{ID: idgen.NextString(), SpaceID: space.ID, BindChannelID: &ch.ID, LiveKitRoom: "lk-room-" + ch.ID}
	if err := db.Create(room).Error; err != nil {
		t.Fatalf("create voice room: %v", err)
	}
	participant := &model.VoiceParticipant{ID: idgen.NextString(), RoomID: room.ID, UserID: "member-2", JoinedAt: time.Now()}
	if err := db.Create(participant).Error; err != nil {
		t.Fatalf("create voice participant: %v", err)
	}

	var handler *Handler
	if cleaner != nil {
		handler = NewHandler(db, cfg, hub, cleaner)
	} else {
		handler = NewHandler(db, cfg, hub)
	}
	return handler, hub, space, ch, room
}

// deleteRouter 装配 DELETE 路由；wsUserID 非空时同时挂一个真实 WS 端点，
// 用于验证 channel_deleted 真的送到了在线客户端（而不只是「调了广播函数」）。
func deleteRouter(t *testing.T, handler *Handler, hub *realtime.Hub, wsUserID string) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.DELETE("/channels/:id", func(c *gin.Context) {
		setupAuthContext(c, "member-1", "member1", "ADMIN")
		c.Next()
	}, handler.DeleteChannel)
	if wsUserID != "" {
		r.GET("/ws", func(c *gin.Context) {
			c.Set("user_id", wsUserID)
			hub.HandleWebSocket(c)
		})
	}
	return httptest.NewServer(r)
}

// readChannelDeleted 在 WS 上等待 channel_deleted 事件（跳过 welcome 握手帧）。
func readChannelDeleted(t *testing.T, ws *websocket.Conn) map[string]interface{} {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var got map[string]interface{}
		if err := ws.ReadJSON(&got); err != nil {
			t.Fatalf("read broadcast: %v", err)
		}
		if got["type"] == "welcome" {
			continue
		}
		return got
	}
}

// TestDeleteChannelBroadcastsAndCleansUp 是 H2/H12 的端到端回归：
// 删除频道后 ①在线空间成员必须收到 channel_deleted（payload 带 channelId），
// ②该频道的 LiveKit 房间必须交给 voice 清理器。
func TestDeleteChannelBroadcastsAndCleansUp(t *testing.T) {
	cleaner := &fakeVoiceCleaner{}
	handler, hub, space, ch, room := newDeleteChannelFixture(t, cleaner)
	server := deleteRouter(t, handler, hub, "member-1")
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?token=test-token"
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer ws.Close()
	time.Sleep(100 * time.Millisecond) // 等连接在 hub 事件循环注册完成

	req, _ := http.NewRequest("DELETE", server.URL+"/channels/"+ch.ID, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete channel: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	got := readChannelDeleted(t, ws)
	if got["type"] != "channel_deleted" {
		t.Fatalf("unexpected event type: %v", got["type"])
	}
	payload, _ := got["payload"].(map[string]interface{})
	if payload["channelId"] != ch.ID {
		t.Fatalf("payload.channelId = %v, want %s", payload["channelId"], ch.ID)
	}
	if payload["spaceId"] != space.ID {
		t.Fatalf("payload.spaceId = %v, want %s", payload["spaceId"], space.ID)
	}
	if payload["type"] != "voice" {
		t.Fatalf("payload.type = %v, want voice", payload["type"])
	}

	if cleaner.calls != 1 {
		t.Fatalf("cleaner calls = %d, want 1", cleaner.calls)
	}
	if cleaner.channelID != ch.ID {
		t.Fatalf("cleaner channelID = %q, want %q", cleaner.channelID, ch.ID)
	}
	if len(cleaner.rooms) != 1 || cleaner.rooms[0] != room.LiveKitRoom {
		t.Fatalf("cleaner rooms = %v, want [%s]", cleaner.rooms, room.LiveKitRoom)
	}

	// 删除必须真的落库（软删除）。
	var stored model.Channel
	if err := handler.db.Unscoped().First(&stored, "id = ?", ch.ID).Error; err != nil {
		t.Fatalf("reload channel: %v", err)
	}
	if !stored.DeletedAt.Valid {
		t.Fatal("channel should be soft deleted")
	}
}

// TestDeleteChannelSucceedsWhenCleanupFails 锁定「清理失败不影响删除结果」：
// LiveKit 清理报错时接口仍必须 200，否则管理员会以为频道没删掉而重复操作。
func TestDeleteChannelSucceedsWhenCleanupFails(t *testing.T) {
	cleaner := &fakeVoiceCleaner{err: errors.New("livekit unavailable")}
	handler, hub, _, ch, _ := newDeleteChannelFixture(t, cleaner)
	server := deleteRouter(t, handler, hub, "")
	defer server.Close()

	req, _ := http.NewRequest("DELETE", server.URL+"/channels/"+ch.ID, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete channel: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cleanup failure must not fail deletion, got %d", resp.StatusCode)
	}
	if cleaner.calls != 1 {
		t.Fatalf("cleaner calls = %d, want 1", cleaner.calls)
	}

	var body map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	data, _ := body["data"].(map[string]interface{})
	if data["message"] != "channel deleted" {
		t.Fatalf("unexpected body: %v", body)
	}
}

// TestDeleteChannelSkipsCleanupWithoutVoiceRooms 锁定「文字频道不触发 LiveKit 调用」，
// 避免每次删文字频道都白跑一次外部 RPC。
func TestDeleteChannelSkipsCleanupWithoutVoiceRooms(t *testing.T) {
	db := testutil.MustSetupTestDB()
	cfg := config.DefaultConfig()
	hub := realtime.NewHub(testutil.TestLogger())
	go hub.Run()
	time.Sleep(50 * time.Millisecond)

	space := createTestSpace(db)
	ch := &model.Channel{ID: idgen.NextString(), SpaceID: space.ID, Name: "text-1", Type: "text", Position: 0}
	if err := db.Create(ch).Error; err != nil {
		t.Fatalf("create channel: %v", err)
	}

	cleaner := &fakeVoiceCleaner{}
	handler := NewHandler(db, cfg, hub, cleaner)
	server := deleteRouter(t, handler, hub, "")
	defer server.Close()

	req, _ := http.NewRequest("DELETE", server.URL+"/channels/"+ch.ID, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete channel: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if cleaner.calls != 0 {
		t.Fatalf("text channel must not trigger livekit cleanup, calls = %d", cleaner.calls)
	}
}
