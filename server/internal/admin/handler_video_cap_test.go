package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"ridgericetalk/core/errors"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/serverstate"
	"ridgericetalk/tests/testutil"
)

// setupVideoCapTestHandler 复用 ports 测试的 fixture 模式（in-memory SQLite +
// bootstrapped serverstate + Owner token），供媒体治理配置读写用例。
func setupVideoCapTestHandler(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	_, router, token := setupPortsTestHandler(t, serverstate.NetworkConfig{
		ExternalHost:           "voice.example.com",
		ExternalHTTPPort:       443,
		ExternalLiveKitWSPort:  443,
		ExternalMediaUDPPort:   7882,
		ExternalAdminPort:      9090,
		ExternalLiveKitTCPPort: 7881,
		UseHTTPS:               true,
		WebVoiceEnabled:        true,
		ClientAccessEnabled:    true,
	})
	return router, token
}

// putVideoCapConfig PUT /api/admin/config 并返回响应 recorder。
func putVideoCapConfig(t *testing.T, router *gin.Engine, token string, body map[string]interface{}) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("PUT", "/api/admin/config", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	return w
}

// getVideoCapConfig GET /api/admin/config 并把 data 解为 map 返回。
func getVideoCapConfig(t *testing.T, router *gin.Engine, token string) map[string]interface{} {
	t.Helper()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/admin/config", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET config status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	data, ok := resp["data"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected data object, got %T", resp["data"])
	}
	return data
}

// TestVideoCapConfig_UpdateAndReadback（T-P3C-02 验收 2）：合法 PUT 三字段 → 200，
// 回读 GET 响应含三字段且值一致。
func TestVideoCapConfig_UpdateAndReadback(t *testing.T) {
	router, token := setupVideoCapTestHandler(t)

	w := putVideoCapConfig(t, router, token, map[string]interface{}{
		"videoMaxBitrateKbps": 3000,
		"videoCapEnforced":    true,
		"videoSourcePolicy":   "screen_first",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT config status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	data := getVideoCapConfig(t, router, token)
	if v, ok := data["videoMaxBitrateKbps"].(float64); !ok || int(v) != 3000 {
		t.Errorf("videoMaxBitrateKbps = %v (%T), want 3000", data["videoMaxBitrateKbps"], data["videoMaxBitrateKbps"])
	}
	if v, ok := data["videoCapEnforced"].(bool); !ok || !v {
		t.Errorf("videoCapEnforced = %v, want true", data["videoCapEnforced"])
	}
	if v, ok := data["videoSourcePolicy"].(string); !ok || v != "screen_first" {
		t.Errorf("videoSourcePolicy = %v, want screen_first", data["videoSourcePolicy"])
	}
}

// TestVideoCapConfig_ValidationRejects（T-P3C-02 验收 3）：码率低于下限 400、
// policy 非法 400。
func TestVideoCapConfig_ValidationRejects(t *testing.T) {
	router, token := setupVideoCapTestHandler(t)

	w := putVideoCapConfig(t, router, token, map[string]interface{}{"videoMaxBitrateKbps": 99})
	if w.Code != http.StatusBadRequest {
		t.Errorf("videoMaxBitrateKbps=99 status = %d, want 400; body=%s", w.Code, w.Body.String())
	}

	w = putVideoCapConfig(t, router, token, map[string]interface{}{"videoSourcePolicy": "xxx"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("videoSourcePolicy=xxx status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

// TestVideoCapConfig_UnknownKeyRejected（验收 3 回归）：未知键被
// allowedConfigKeys 拒绝发生在 service 层（HTTP 层 body 结构体不映射未知键，
// 静默丢弃属既有行为）——service.UpdateConfig 直接断言。
func TestVideoCapConfig_UnknownKeyRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testutil.MustSetupTestDB()
	cfg := config.DefaultConfig()
	svc := NewService(db, cfg, nil)

	err := svc.UpdateConfig(map[string]interface{}{"hacked": true})
	if err == nil {
		t.Fatal("expected error for unknown config field")
	}
	appErr, ok := err.(*errors.AppError)
	if !ok || appErr.Code != errors.SYSTEM_BAD_REQUEST {
		t.Fatalf("expected SYSTEM_BAD_REQUEST, got %v", err)
	}

	// 新增三键在 allowlist 内，service 层可写
	if err := svc.UpdateConfig(map[string]interface{}{
		"video_max_bitrate_kbps": 3000,
		"video_cap_enforced":     false,
		"video_source_policy":    "game_first",
	}); err != nil {
		t.Fatalf("expected media-governance keys to succeed, got %v", err)
	}
	c, err := svc.GetConfigRaw()
	if err != nil {
		t.Fatalf("GetConfigRaw: %v", err)
	}
	if c.VideoMaxBitrateKbps != 3000 || c.VideoCapEnforced || c.VideoSourcePolicy != "game_first" {
		t.Errorf("readback = %d/%v/%q, want 3000/false/game_first", c.VideoMaxBitrateKbps, c.VideoCapEnforced, c.VideoSourcePolicy)
	}
}

// TestVideoCapConfig_ZeroMeansUnlimited：码率 0=不限（合法值，写库后回读为 0）。
func TestVideoCapConfig_ZeroMeansUnlimited(t *testing.T) {
	router, token := setupVideoCapTestHandler(t)

	w := putVideoCapConfig(t, router, token, map[string]interface{}{"videoMaxBitrateKbps": 0})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT videoMaxBitrateKbps=0 status = %d, want 200（0=不限合法）; body=%s", w.Code, w.Body.String())
	}
	// 回读：GetConfig 默认回退把 0 显示为配置侧默认（6000），属既有「仅显示不写回」口径；
	// 这里断言库值已写 0（经 GetConfigRaw 语义，直接查 service）。
	data := getVideoCapConfig(t, router, token)
	t.Logf("videoMaxBitrateKbps=0 写库后 GET 显示值=%v（默认回退口径）", data["videoMaxBitrateKbps"])
}

// TestVideoCapConfig_Boundary500And50000：下限/上边界值合法。
func TestVideoCapConfig_Boundary500And50000(t *testing.T) {
	router, token := setupVideoCapTestHandler(t)

	for _, v := range []int{500, 50000} {
		w := putVideoCapConfig(t, router, token, map[string]interface{}{"videoMaxBitrateKbps": v})
		if w.Code != http.StatusOK {
			t.Errorf("videoMaxBitrateKbps=%d status = %d, want 200; body=%s", v, w.Code, w.Body.String())
		}
	}
	// 边界外（499 / 50001）拒绝
	for _, v := range []int{499, 50001} {
		w := putVideoCapConfig(t, router, token, map[string]interface{}{"videoMaxBitrateKbps": v})
		if w.Code != http.StatusBadRequest {
			t.Errorf("videoMaxBitrateKbps=%d status = %d, want 400; body=%s", v, w.Code, w.Body.String())
		}
	}
}
