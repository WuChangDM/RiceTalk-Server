package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/model"
)

// ===== T-P3C-07：实时指标合并 voice 媒体统计快照 =====

// getRealtimeMetricsBody GET /api/admin/metrics/realtime 并解出 rooms 数组。
func getRealtimeMetricsBody(t *testing.T, router *gin.Engine, token string) []map[string]interface{} {
	t.Helper()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/admin/metrics/realtime", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET realtime metrics status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Rooms []map[string]interface{} `json:"rooms"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
	return resp.Data.Rooms
}

// TestRealtimeMetrics_MediaStatsMerged（验收 1）：SetMediaStatsProvider 注入
// [{r1, 5000, 3, 4.2}]，DB 预插 r1 活跃参与者 → 响应 r1 行三字段一一对应。
func TestRealtimeMetrics_MediaStatsMerged(t *testing.T) {
	handler, router, _, token, _ := setupAdminHandlerWithHub(t)

	roomR1 := &model.VoiceRoom{ID: "r1", SpaceID: "space-mt", LiveKitRoom: "lk-r1"}
	if err := handler.db.Create(roomR1).Error; err != nil {
		t.Fatalf("create voice room: %v", err)
	}
	now := time.Now()
	p := &model.VoiceParticipant{ID: idgen.NextString(), RoomID: "r1", UserID: "u-mt", JoinedAt: now, LastActiveAt: now}
	if err := handler.db.Create(p).Error; err != nil {
		t.Fatalf("create participant: %v", err)
	}

	handler.service.SetMediaStatsProvider(func() []MediaStatsRow {
		return []MediaStatsRow{{
			RoomID:                "r1",
			PublishVideoKbps:      5000,
			SubscribedVideoLayers: 3,
			PacketLossPct:         4.2,
		}}
	})

	rooms := getRealtimeMetricsBody(t, router, token)
	var row map[string]interface{}
	for _, r := range rooms {
		if r["roomId"] == "r1" {
			row = r
			break
		}
	}
	if row == nil {
		t.Fatalf("room r1 missing from response: %v", rooms)
	}
	if v, ok := row["publishVideoKbps"].(float64); !ok || int(v) != 5000 {
		t.Errorf("publishVideoKbps = %v (%T), want 5000", row["publishVideoKbps"], row["publishVideoKbps"])
	}
	if v, ok := row["subscribedVideoLayers"].(float64); !ok || int(v) != 3 {
		t.Errorf("subscribedVideoLayers = %v (%T), want 3", row["subscribedVideoLayers"], row["subscribedVideoLayers"])
	}
	if v, ok := row["packetLossPct"].(float64); !ok || v != 4.2 {
		t.Errorf("packetLossPct = %v (%T), want 4.2", row["packetLossPct"], row["packetLossPct"])
	}
}

// TestRealtimeMetrics_NilProviderZeroFields（验收 2）：未注入 provider 时
// 三字段为 0 且不 panic（既有用例断言不改全通过——回归）。
func TestRealtimeMetrics_NilProviderZeroFields(t *testing.T) {
	handler, router, _, token, _ := setupAdminHandlerWithHub(t)

	room := &model.VoiceRoom{ID: "r-nil", SpaceID: "space-mt", LiveKitRoom: "lk-nil"}
	if err := handler.db.Create(room).Error; err != nil {
		t.Fatalf("create voice room: %v", err)
	}
	now := time.Now()
	p := &model.VoiceParticipant{ID: idgen.NextString(), RoomID: "r-nil", UserID: "u-nil", JoinedAt: now, LastActiveAt: now}
	if err := handler.db.Create(p).Error; err != nil {
		t.Fatalf("create participant: %v", err)
	}
	// 不调 SetMediaStatsProvider——provider 恒 nil。

	rooms := getRealtimeMetricsBody(t, router, token)
	for _, r := range rooms {
		if r["roomId"] != "r-nil" {
			continue
		}
		if v, ok := r["publishVideoKbps"].(float64); !ok || v != 0 {
			t.Errorf("publishVideoKbps = %v, want 0 (nil provider)", r["publishVideoKbps"])
		}
		if v, ok := r["subscribedVideoLayers"].(float64); !ok || v != 0 {
			t.Errorf("subscribedVideoLayers = %v, want 0", r["subscribedVideoLayers"])
		}
		if v, ok := r["packetLossPct"].(float64); !ok || v != 0 {
			t.Errorf("packetLossPct = %v, want 0", r["packetLossPct"])
		}
		return
	}
	t.Fatalf("room r-nil missing: %v", rooms)
}

// TestRealtimeMetrics_UnknownRoomRowIgnored：provider 返回的房间不在 rooms 里
// （无活跃参与者）时忽略，不新增行——口径与「逐房人数」一致。
func TestRealtimeMetrics_UnknownRoomRowIgnored(t *testing.T) {
	handler, router, _, token, _ := setupAdminHandlerWithHub(t)
	handler.service.SetMediaStatsProvider(func() []MediaStatsRow {
		return []MediaStatsRow{{RoomID: "ghost-room", PublishVideoKbps: 9999, SubscribedVideoLayers: 9, PacketLossPct: 99}}
	})

	rooms := getRealtimeMetricsBody(t, router, token)
	for _, r := range rooms {
		if r["roomId"] == "ghost-room" {
			t.Errorf("ghost room leaked into rooms: %v", rooms)
		}
	}
}
